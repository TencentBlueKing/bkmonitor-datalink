// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	es "linkd/internal/store/elasticsearch"
)

const (
	maxESDocBytes      = 8 << 20
	maxESResponseBytes = 64 << 20
)

// ESStoreConfig 描述 Elasticsearch 8.x 策略 v2 存储的连接与索引配置。
type ESStoreConfig struct {
	Addresses        []string
	IndexPrefix      string
	APIKey           string
	BasicUsername    string
	BasicPassword    string
	Timeout          time.Duration
	NumberOfShards   int
	NumberOfReplicas int
}

// ESTransport 抽象 Elasticsearch HTTP 请求执行器，默认由 internal/store/elasticsearch.HTTPTransport 实现。
type ESTransport interface {
	Perform(*http.Request) (*http.Response, error)
	Close()
}

// ESStore 将 policyv2 三个集合持久化到独立 ES 8.x 索引：
// <prefix>-policies-v2-records、<prefix>-policies-v2-releases、<prefix>-policies-v2-ops。
type ESStore struct {
	transport        ESTransport
	indexPrefix      string
	numberOfShards   int
	numberOfReplicas int
}

// OpenESStore 创建 Elasticsearch 8.x 连接并幂等初始化索引模板与三个集合索引。
func OpenESStore(ctx context.Context, cfg ESStoreConfig) (*ESStore, error) {
	store, err := NewESStore(cfg)
	if err != nil {
		return nil, err
	}
	if err := store.EnsureSchema(ctx); err != nil {
		_ = store.Close()
		return nil, err
	}
	return store, nil
}

// NewESStore 仅初始化连接，不自动建索引；调用方可单独执行 EnsureSchema。
func NewESStore(cfg ESStoreConfig) (*ESStore, error) {
	transport, err := es.NewHTTPTransport(es.HTTPTransportConfig{
		Addresses:             cfg.Addresses,
		APIKey:                cfg.APIKey,
		BasicUsername:         cfg.BasicUsername,
		BasicPassword:         cfg.BasicPassword,
		Timeout:               cfg.Timeout,
		MaxConnectionsPerHost: 8,
	})
	if err != nil {
		return nil, fmt.Errorf("open policyv2 elasticsearch store: %w", err)
	}
	return NewESStoreWithTransport(transport, cfg.IndexPrefix, cfg.NumberOfShards, cfg.NumberOfReplicas), nil
}

// NewESStoreWithTransport 使用调用方提供的 ESTransport 构造 ESStore，便于复用连接池或离线单测。
func NewESStoreWithTransport(transport ESTransport, indexPrefix string, shards, replicas int) *ESStore {
	prefix := strings.TrimSpace(indexPrefix)
	if prefix == "" {
		prefix = "linkd"
	}
	if shards <= 0 {
		shards = 1
	}
	if replicas < 0 {
		replicas = 0
	}
	return &ESStore{
		transport:        transport,
		indexPrefix:      prefix,
		numberOfShards:   shards,
		numberOfReplicas: replicas,
	}
}

// IndexName 返回集合对应的 Elasticsearch 索引名。
func (s *ESStore) IndexName(collection string) string {
	return s.indexPrefix + "-policies-v2-" + collection
}

// EnsureSchema 幂等创建 ES 8.x 索引模板并初始化 records/releases/ops 三个独立索引。
func (s *ESStore) EnsureSchema(ctx context.Context) error {
	templateName := s.indexPrefix + "-policies-v2-template"
	templateBody, err := json.Marshal(map[string]any{
		"index_patterns": []string{s.indexPrefix + "-policies-v2-*"},
		"template": map[string]any{
			"settings": map[string]any{
				"number_of_shards":   s.numberOfShards,
				"number_of_replicas": s.numberOfReplicas,
			},
			"mappings": map[string]any{
				"dynamic": "strict",
				"properties": map[string]any{
					"id":      map[string]any{"type": "keyword"},
					"payload": map[string]any{"type": "object", "enabled": false},
				},
			},
		},
	})
	if err != nil {
		return err
	}
	code, respBody, err := s.doRequest(ctx, http.MethodPut, "/_index_template/"+url.PathEscape(templateName), templateBody)
	if err != nil {
		return fmt.Errorf("%w: put index template: %w", ErrUnavailable, err)
	}
	if code != http.StatusOK && code != http.StatusCreated {
		return fmt.Errorf("%w: put index template HTTP %d: %s", ErrUnavailable, code, truncateESErr(respBody))
	}

	indexSettings, err := json.Marshal(map[string]any{
		"settings": map[string]any{
			"number_of_shards":   s.numberOfShards,
			"number_of_replicas": s.numberOfReplicas,
		},
		"mappings": map[string]any{
			"dynamic": "strict",
			"properties": map[string]any{
				"id":      map[string]any{"type": "keyword"},
				"payload": map[string]any{"type": "object", "enabled": false},
			},
		},
	})
	if err != nil {
		return err
	}

	for _, col := range []string{CollectionRecords, CollectionReleases, CollectionOps} {
		code, body, err := s.doRequest(ctx, http.MethodPut, "/"+url.PathEscape(s.IndexName(col)), indexSettings)
		if err != nil {
			return fmt.Errorf("%w: create index %s: %w", ErrUnavailable, col, err)
		}
		if code == http.StatusOK || code == http.StatusCreated {
			continue
		}
		if code == http.StatusBadRequest && isESResourceAlreadyExists(body) {
			continue
		}
		return fmt.Errorf("%w: create index %s HTTP %d: %s", ErrUnavailable, col, code, truncateESErr(body))
	}
	return nil
}

// Close 释放底层 HTTP 空闲连接。
func (s *ESStore) Close() error {
	if s.transport != nil {
		s.transport.Close()
	}
	return nil
}

// Get 实时读取指定文档，返回原始载荷与 "<_seq_no>:<_primary_term>" CAS 令牌。
func (s *ESStore) Get(ctx context.Context, collection, id string) (json.RawMessage, string, error) {
	if err := validateCollectionName(collection); err != nil {
		return nil, "", err
	}
	if id == "" || len(id) > 512 {
		return nil, "", fmt.Errorf("%w: invalid document id length", ErrInvalid)
	}
	path := "/" + url.PathEscape(s.IndexName(collection)) + "/_doc/" + url.PathEscape(id)
	code, body, err := s.doRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if code == http.StatusNotFound {
		return nil, "", ErrNotFound
	}
	if code != http.StatusOK {
		return nil, "", fmt.Errorf("%w: read policyv2 doc HTTP %d", ErrUnavailable, code)
	}
	var resp struct {
		Seq    int64 `json:"_seq_no"`
		Term   int64 `json:"_primary_term"`
		Source struct {
			Payload json.RawMessage `json:"payload"`
		} `json:"_source"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, "", fmt.Errorf("decode policyv2 ES document: %w", err)
	}
	return resp.Source.Payload, fmt.Sprintf("%d:%d", resp.Seq, resp.Term), nil
}

// Put 执行 create-only 或基于 _seq_no/_primary_term 的单对象乐观锁 CAS 写入，并等待搜索可见。
func (s *ESStore) Put(ctx context.Context, collection, id, expectedCASToken string, payload json.RawMessage) error {
	if err := validateCollectionName(collection); err != nil {
		return err
	}
	if id == "" || len(id) > 512 {
		return fmt.Errorf("%w: invalid document id length", ErrInvalid)
	}
	if len(payload) > maxESDocBytes {
		return fmt.Errorf("%w: policy document exceeds 8 MiB", ErrInvalid)
	}
	q := url.Values{"refresh": {"wait_for"}}
	if expectedCASToken == "" {
		q.Set("op_type", "create")
	} else {
		var seq, term int64
		if _, err := fmt.Sscanf(expectedCASToken, "%d:%d", &seq, &term); err != nil {
			return fmt.Errorf("%w: invalid CAS token", ErrInvalid)
		}
		q.Set("if_seq_no", strconv.FormatInt(seq, 10))
		q.Set("if_primary_term", strconv.FormatInt(term, 10))
	}
	doc, err := json.Marshal(map[string]any{
		"id":      id,
		"payload": payload,
	})
	if err != nil {
		return err
	}
	path := "/" + url.PathEscape(s.IndexName(collection)) + "/_doc/" + url.PathEscape(id) + "?" + q.Encode()
	code, _, err := s.doRequest(ctx, http.MethodPut, path, doc)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if code == http.StatusConflict {
		return ErrConflict
	}
	if code != http.StatusOK && code != http.StatusCreated {
		return fmt.Errorf("%w: write policyv2 doc HTTP %d", ErrUnavailable, code)
	}
	return nil
}

// List 按 keyword id 升序执行前缀游标分页；若发生分片失败或超时则整体失败，不返回部分结果。
func (s *ESStore) List(ctx context.Context, collection, prefix, after string, limit int) ([]json.RawMessage, error) {
	if err := validateCollectionName(collection); err != nil {
		return nil, err
	}
	if limit < 1 || limit > MaxPageSize {
		return nil, fmt.Errorf("%w: limit must be 1..%d", ErrInvalid, MaxPageSize)
	}
	filters := make([]any, 0, 2)
	if prefix != "" {
		filters = append(filters, map[string]any{"prefix": map[string]any{"id": prefix}})
	}
	if after != "" {
		filters = append(filters, map[string]any{"range": map[string]any{"id": map[string]any{"gt": after}}})
	}
	searchReq := map[string]any{
		"size": limit,
		"sort": []any{map[string]any{"id": map[string]any{"order": "asc"}}},
		"query": map[string]any{
			"bool": map[string]any{"filter": filters},
		},
	}
	reqBytes, err := json.Marshal(searchReq)
	if err != nil {
		return nil, err
	}
	path := "/" + url.PathEscape(s.IndexName(collection)) + "/_search"
	code, body, err := s.doRequest(ctx, http.MethodPost, path, reqBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("%w: list policyv2 HTTP %d", ErrUnavailable, code)
	}
	var resp struct {
		TimedOut bool `json:"timed_out"`
		Shards   struct {
			Failed int `json:"failed"`
		} `json:"_shards"`
		Hits struct {
			Hits []struct {
				Source struct {
					Payload json.RawMessage `json:"payload"`
				} `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decode policyv2 list response: %w", err)
	}
	// 部分分片失败的结果不能用于策略对账或热目录加载，否则会误判策略消失。
	if resp.TimedOut || resp.Shards.Failed > 0 || len(resp.Hits.Hits) > limit {
		return nil, fmt.Errorf("%w: incomplete ES search timed_out=%t failed_shards=%d", ErrUnavailable, resp.TimedOut, resp.Shards.Failed)
	}
	out := make([]json.RawMessage, 0, len(resp.Hits.Hits))
	for _, h := range resp.Hits.Hits {
		out = append(out, h.Source.Payload)
	}
	return out, nil
}

func (s *ESStore) doRequest(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	parsedPath, err := url.Parse(path)
	if err != nil {
		return 0, nil, err
	}
	// 仅传递相对路径给已固定 origin 的 ESTransport，杜绝 SSRF 跨站跳转。
	req, err := http.NewRequestWithContext(ctx, method, "/", bodyReader)
	if err != nil {
		return 0, nil, err
	}
	req.URL = &url.URL{
		Path:     parsedPath.Path,
		RawPath:  parsedPath.RawPath,
		RawQuery: parsedPath.RawQuery,
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.transport.Perform(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxESResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	if len(data) > maxESResponseBytes {
		return resp.StatusCode, nil, fmt.Errorf("elasticsearch response exceeds %d bytes", maxESResponseBytes)
	}
	return resp.StatusCode, data, nil
}

func isESResourceAlreadyExists(body []byte) bool {
	var detail struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &detail) == nil && detail.Error.Type == "resource_already_exists_exception"
}

func truncateESErr(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > 256 {
		return s[:256] + "..."
	}
	return s
}
