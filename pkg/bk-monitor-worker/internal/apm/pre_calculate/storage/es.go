// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	elasticsearch "github.com/elastic/go-elasticsearch/v7"
	"github.com/elastic/go-elasticsearch/v7/esapi"
	"go.uber.org/zap"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
	monitorLogger "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

type Converter func(io.ReadCloser) (any, error)

var AggsCountConvert Converter = func(body io.ReadCloser) (any, error) {
	var resInstance EsQueryResult
	if err := jsonx.Decode(body, &resInstance); err != nil {
		return nil, err
	}

	res := make(map[string]int)
	for k, item := range resInstance.Aggregations {
		v, vE := item["value"]
		if vE {
			res[k] = v
		}
	}
	return res, nil
}

// VisitESSearchHits streams one hit at a time. The caller owns the body and
// publishes results after the full response has been parsed successfully.
func VisitESSearchHits(body io.Reader, visit func(map[string]any) error) error {
	decoder := json.NewDecoder(body)
	return visitESObject(decoder, func(field string) error {
		switch strings.ToLower(field) {
		case "hits":
			return visitESObject(decoder, func(field string) error {
				switch strings.ToLower(field) {
				case "total":
					var total EsQueryHitTotal
					return decoder.Decode(&total)
				case "hits":
					return visitESHitArray(decoder, visit)
				default:
					return skipESValue(decoder)
				}
			})
		case "aggregations":
			var aggregations map[string]map[string]int
			return decoder.Decode(&aggregations)
		default:
			return skipESValue(decoder)
		}
	})
}

func visitESObject(decoder *json.Decoder, visit func(string) error) error {
	start, err := decoder.Token()
	if err != nil || start == nil {
		return err
	}
	if start != json.Delim('{') {
		return errors.New("expected an object in ES search response")
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		if err := visit(key.(string)); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func visitESHitArray(decoder *json.Decoder, visit func(map[string]any) error) error {
	start, err := decoder.Token()
	if err != nil || start == nil {
		return err
	}
	if start != json.Delim('[') {
		return errors.New("expected an array of ES search hits")
	}
	for decoder.More() {
		var hit EsQueryHitItem
		if err := decoder.Decode(&hit); err != nil {
			return err
		}
		if err := visit(hit.Source); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

func skipESValue(decoder *json.Decoder) error {
	for depth := 0; ; {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch token {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
	}
}

type EsStorageData struct {
	DataId     string
	DocumentId string
	Value      []byte
}

type EsQueryData struct {
	IndexName string
	Body      map[string]any
	Converter Converter
}

type EsQueryResult struct {
	Hits         EsQueryHit                `json:"hits"`
	Aggregations map[string]map[string]int `json:"aggregations"`
}

type EsQueryHit struct {
	Total EsQueryHitTotal  `json:"total"`
	Hits  []EsQueryHitItem `json:"hits"`
}

type EsQueryHitItem struct {
	Source map[string]any `json:"_source"`
}

type EsQueryHitTotal struct {
	Value    int    `json:"value"`
	Relation string `json:"relation"`
}

type EsOption func(options *EsOptions)

type EsOptions struct {
	indexName string
	host      string
	username  string
	password  string
}

func EsIndexName(n string) EsOption {
	return func(options *EsOptions) {
		options.indexName = n
	}
}

func EsHost(h string) EsOption {
	return func(options *EsOptions) {
		options.host = h
	}
}

func EsUsername(u string) EsOption {
	return func(options *EsOptions) {
		options.username = u
	}
}

func EsPassword(p string) EsOption {
	return func(options *EsOptions) {
		options.password = p
	}
}

type esStorage struct {
	ctx context.Context

	indexName string
	client    *elasticsearch.Client
	logger    monitorLogger.Logger
}

func (e *esStorage) Save(data EsStorageData) error {
	buf := bytes.NewBuffer(data.Value)
	req := esapi.IndexRequest{Index: e.getSaveIndexName(e.indexName), DocumentID: data.DocumentId, Body: buf}
	res, err := req.Do(e.ctx, e.client)
	defer func() {
		if res != nil {
			err = res.Body.Close()
			if err != nil {
				e.logger.Warnf("[Save] failed to close the body")
			}
		}
	}()

	buf.Reset()
	return err
}

func (e *esStorage) SaveBatch(items []EsStorageData) error {
	var buf bytes.Buffer
	for _, item := range items {
		meta := []byte(fmt.Sprintf(`{ "index" : { "_id" : "%s" } }%s`, item.DocumentId, "\n"))
		data := item.Value
		data = append(data, "\n"...)

		buf.Grow(len(meta) + len(data))
		buf.Write(meta)
		buf.Write(data)
	}

	req := esapi.BulkRequest{Index: e.getSaveIndexName(e.indexName), Body: &buf}
	response, err := req.Do(e.ctx, e.client)
	buf.Reset()
	if err != nil {
		return err
	}

	defer response.Body.Close()
	if response.IsError() {
		return fmt.Errorf("bulk insert returned an abnormal status code： %d", response.StatusCode)
	}

	return nil
}

func (e *esStorage) Query(data any) (any, error) {
	body := data.(EsQueryData)
	var buf bytes.Buffer

	if err := jsonx.Encode(&buf, body.Body); err != nil {
		return nil, err
	}

	res, err := e.client.Search(
		e.client.Search.WithContext(e.ctx),
		e.client.Search.WithIndex(body.IndexName),
		e.client.Search.WithBody(&buf),
		e.client.Search.WithTrackTotalHits(false),
	)
	if err != nil {
		return nil, err
	}

	if res.IsError() {
		return nil, errors.New(res.String())
	}

	defer res.Body.Close()
	buf.Reset()
	return body.Converter(res.Body)
}

func (e *esStorage) getSaveIndexName(indexName string) string {
	return fmt.Sprintf("write_%s_%s", time.Now().Format("20060102"), indexName)
}

func newEsStorage(ctx context.Context, options EsOptions) (*esStorage, error) {
	c, err := elasticsearch.NewClient(elasticsearch.Config{
		Addresses: []string{options.host},
		Username:  options.username,
		Password:  options.password,
	})
	if err != nil {
		return nil, err
	}
	monitorLogger.Infof("create ES Client successfully")
	return &esStorage{
		ctx:       ctx,
		client:    c,
		indexName: options.indexName,
		logger:    monitorLogger.With(zap.String("name", "es")),
	}, nil
}
