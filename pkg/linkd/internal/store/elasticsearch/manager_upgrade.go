// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package elasticsearchstore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const activeUpgradeBatchSize = 500

type inspectedMapping struct {
	exists     bool
	metadata   schemaMetadata
	properties map[string]map[string]any
}

type bulkUpgradeResponse struct {
	Items []map[string]struct {
		Index  string `json:"_index"`
		ID     string `json:"_id"`
		Status int    `json:"status"`
		Error  *struct {
			Type   string `json:"type"`
			Reason string `json:"reason"`
		} `json:"error"`
	} `json:"items"`
}

func isLegacyCompatibleMetadata(actual, expected schemaMetadata) bool {
	if expected.SchemaVersion != currentSchemaVersion {
		return false
	}
	legacyExpected := expected
	legacyExpected.SchemaVersion = legacyCompatibleSchemaVersion
	return actual == legacyExpected
}

func parseBucketIndex(family bucketFamily, index string) (time.Time, bool, bool) {
	_, suffix, found := strings.Cut(index, family.readAlias+"-")
	if !found || suffix == "" {
		return time.Time{}, false, false
	}
	upgraded := false
	date := suffix
	if family.upgradeIndex != nil && strings.HasSuffix(suffix, upgradeIndexSuffix) {
		upgraded = true
		date = strings.TrimSuffix(suffix, upgradeIndexSuffix)
	}
	start, err := time.Parse(bucketDateLayout, date)
	if err != nil {
		return time.Time{}, false, false
	}
	if upgraded {
		if family.upgradeIndex(start) != index {
			return time.Time{}, false, false
		}
		return start, true, true
	}
	if family.index(start) != index {
		return time.Time{}, false, false
	}
	return start, false, true
}

func (m *Manager) inspectIndexMapping(ctx context.Context, index string) (inspectedMapping, error) {
	var response map[string]struct {
		Mappings struct {
			Metadata   schemaMetadata            `json:"_meta"`
			Properties map[string]map[string]any `json:"properties"`
		} `json:"mappings"`
	}
	err := m.repository.performJSON(ctx, http.MethodGet, "/"+index+"/_mapping", nil, nil, &response)
	if isResponseStatus(err, http.StatusNotFound) {
		return inspectedMapping{}, nil
	}
	if err != nil {
		return inspectedMapping{}, err
	}
	item, ok := response[index]
	if !ok || len(response) != 1 {
		return inspectedMapping{}, fmt.Errorf("elasticsearch index %q mapping response is invalid", index)
	}
	return inspectedMapping{
		exists:     true,
		metadata:   item.Mappings.Metadata,
		properties: item.Mappings.Properties,
	}, nil
}

// preflightActiveAlert 在写任何 v4 模板之前校验已有 Active 索引归属与版本，
// 避免遇到异主或非 v3/v4 索引时先改写模板再失败留下半更新状态。
func (m *Manager) preflightActiveAlert(ctx context.Context) error {
	expected := schemaMetadata{
		ManagedBy: managedByLinkd, Entity: entityAlert, Role: "active", SchemaVersion: currentSchemaVersion,
	}
	standard := m.router.activeAlertIndex()
	upgraded := m.router.activeAlertUpgradeIndex()
	standardState, err := m.inspectIndexMapping(ctx, standard)
	if err != nil {
		return fmt.Errorf("preflight active alert index %q: %w", standard, err)
	}
	if standardState.exists && standardState.metadata != expected && !isLegacyCompatibleMetadata(standardState.metadata, expected) {
		return fmt.Errorf("elasticsearch index %q has incompatible managed metadata; stop Linkd, delete managed indices and aliases, then restart linkd run control-plane or linkd run all-in-one", standard)
	}
	upgradedState, err := m.inspectIndexMapping(ctx, upgraded)
	if err != nil {
		return fmt.Errorf("preflight upgraded active alert index %q: %w", upgraded, err)
	}
	if upgradedState.exists && upgradedState.metadata != expected {
		return fmt.Errorf("elasticsearch index %q has incompatible managed metadata; stop Linkd, delete managed indices and aliases, then restart linkd run control-plane or linkd run all-in-one", upgraded)
	}
	members, err := m.aliasMembers(ctx, m.router.activeAlertWriteAlias())
	if err != nil {
		return fmt.Errorf("preflight active alert write alias %q: %w", m.router.activeAlertWriteAlias(), err)
	}
	for member := range members {
		if member != standard && member != upgraded {
			return fmt.Errorf("elasticsearch write alias %q points to incompatible active index %q", m.router.activeAlertWriteAlias(), member)
		}
	}
	return nil
}

// upgradeActiveAlert 将存量 v3 Active 索引平滑切换到新建的 v4 Active 索引：
// 1. 幂等创建并校验 v4 Active 索引与 refresh_interval；
// 2. 若写 alias 尚未切到 v4，有界分批全量复制旧索引文档至 v4 索引；
// 3. 单次原子 _aliases 请求切换 alerts-write / alerts-active / alerts 并摘除旧 Active；
// 4. 补差一次 create-only 复制吸收切换窗口内旧索引新增文档（不覆盖新索引更新）。
func (m *Manager) upgradeActiveAlert(ctx context.Context, legacyIndex string, metadata schemaMetadata) error {
	target := m.router.activeAlertUpgradeIndex()

	// 1. 确保目标 v4 Active 索引及其 refresh_interval 就绪。
	if err := m.ensureManagedIndex(ctx, target, metadata); err != nil {
		return fmt.Errorf("ensure upgraded active alert index %q: %w", target, err)
	}
	if err := m.ensureActiveAlertRefreshInterval(ctx, target); err != nil {
		return err
	}

	// 2. 已切至 v4 写 alias 时跳过文档搬运，仅幂等收敛全部 Active alias。
	writeMembers, err := m.aliasMembers(ctx, m.router.activeAlertWriteAlias())
	if err != nil {
		return fmt.Errorf("inspect active alert write alias %q: %w", m.router.activeAlertWriteAlias(), err)
	}
	alreadySwitched := len(writeMembers) == 1 && writeMembers[target]
	if !alreadySwitched {
		if err := m.refreshIndex(ctx, legacyIndex); err != nil {
			return fmt.Errorf("refresh legacy active alert index %q: %w", legacyIndex, err)
		}
		if err := m.copyActiveAlertDocuments(ctx, legacyIndex, target, false); err != nil {
			return fmt.Errorf("copy active alerts from %q to %q: %w", legacyIndex, target, err)
		}
		if err := m.refreshIndex(ctx, target); err != nil {
			return fmt.Errorf("refresh upgraded active alert index %q: %w", target, err)
		}
	}

	// 3. 单次原子切换 alerts-write / alerts-active / alerts，避免活跃告警读空或双份重复。
	if err := m.switchActiveAlertAliasesAtomically(ctx, legacyIndex, target); err != nil {
		return err
	}

	// 4. 首次切换完成后再执行一次 create-only 补差，吸收滚动升级窗口内旧索引新增的活跃告警。
	if !alreadySwitched {
		if err := m.refreshIndex(ctx, legacyIndex); err != nil {
			return fmt.Errorf("refresh legacy active alert index %q for delta sync: %w", legacyIndex, err)
		}
		if err := m.copyActiveAlertDocuments(ctx, legacyIndex, target, true); err != nil {
			return fmt.Errorf("sync delta active alerts from %q to %q: %w", legacyIndex, target, err)
		}
		if err := m.refreshIndex(ctx, target); err != nil {
			return fmt.Errorf("refresh upgraded active alert index %q after delta sync: %w", target, err)
		}
	}
	return nil
}

func (m *Manager) switchActiveAlertAliasesAtomically(ctx context.Context, legacyIndex, target string) error {
	actions := make([]any, 0, 8)
	for _, spec := range []struct {
		alias     string
		write     bool
		exclusive bool
	}{
		{alias: m.router.alertReadAlias(), write: false, exclusive: false},
		{alias: m.router.activeAlertAlias(), write: false, exclusive: true},
		{alias: m.router.activeAlertWriteAlias(), write: true, exclusive: true},
	} {
		indices, err := m.aliasIndices(ctx, spec.alias)
		if err != nil {
			return fmt.Errorf("inspect alias %q: %w", spec.alias, err)
		}
		for _, existing := range indices {
			if existing == target {
				continue
			}
			if spec.exclusive || existing == legacyIndex {
				actions = append(actions, map[string]any{"remove": map[string]any{"index": existing, "alias": spec.alias}})
			}
		}
		add := map[string]any{"index": target, "alias": spec.alias}
		if spec.write {
			add["is_write_index"] = true
		}
		actions = append(actions, map[string]any{"add": add})
	}
	body, err := marshalRequest(map[string]any{"actions": actions})
	if err != nil {
		return err
	}
	if err := m.repository.performJSON(ctx, http.MethodPost, "/_aliases", nil, body, nil); err != nil {
		return fmt.Errorf("switch active alert aliases to %q: %w", target, err)
	}
	return nil
}

func (m *Manager) refreshIndex(ctx context.Context, index string) error {
	return m.repository.performJSON(ctx, http.MethodPost, "/"+index+"/_refresh", nil, nil, nil)
}

// copyActiveAlertDocuments 按 alert_id 升序有界分页扫描旧 Active 索引并按请求字节上限分块写入新 v4 Active 索引。
// 不依赖单次长阻塞的 _reindex，避免触发默认 15s HTTP 超时。
func (m *Manager) copyActiveAlertDocuments(ctx context.Context, source, dest string, createOnly bool) error {
	var searchAfter []json.RawMessage
	for {
		searchBody := map[string]any{
			"size":             activeUpgradeBatchSize,
			"track_total_hits": false,
			"query":            map[string]any{"match_all": map[string]any{}},
			"sort":             []any{map[string]any{"alert_id": map[string]any{"order": "asc"}}},
		}
		if len(searchAfter) > 0 {
			searchBody["search_after"] = searchAfter
		}
		encoded, err := marshalRequest(searchBody)
		if err != nil {
			return err
		}
		var response searchResponse
		if err := m.repository.performJSON(ctx, http.MethodPost, "/"+source+"/_search", nil, encoded, &response); err != nil {
			return fmt.Errorf("scan legacy active alerts in %q: %w", source, err)
		}
		hits := response.Hits.Hits
		if len(hits) == 0 {
			return nil
		}
		if err := m.writeUpgradeAlertBatch(ctx, dest, hits, createOnly); err != nil {
			return err
		}
		if len(hits) < activeUpgradeBatchSize {
			return nil
		}
		last := hits[len(hits)-1]
		if len(last.Sort) == 0 {
			return fmt.Errorf("legacy active alert scan in %q returned empty sort values", source)
		}
		searchAfter = last.Sort
	}
}

func (m *Manager) writeUpgradeAlertBatch(ctx context.Context, dest string, hits []searchHit, createOnly bool) error {
	actionName := "index"
	if createOnly {
		actionName = "create"
	}
	maxBytes := m.repository.config.MaxRequestBytes
	var chunk bytes.Buffer
	chunkCount := 0
	flush := func() error {
		if chunkCount == 0 {
			return nil
		}
		var resp bulkUpgradeResponse
		query := url.Values{"refresh": []string{"false"}}
		if err := m.repository.performNDJSON(ctx, http.MethodPost, "/_bulk", query, chunk.Bytes(), &resp); err != nil {
			return fmt.Errorf("bulk %s upgraded active alerts into %q: %w", actionName, dest, err)
		}
		if len(resp.Items) != chunkCount {
			return fmt.Errorf("bulk %s upgraded active alerts into %q returned %d items for %d docs", actionName, dest, len(resp.Items), chunkCount)
		}
		for _, item := range resp.Items {
			entry, ok := item[actionName]
			if !ok {
				return fmt.Errorf("bulk %s upgraded active alerts into %q returned unexpected item shape", actionName, dest)
			}
			if entry.Status == http.StatusOK || entry.Status == http.StatusCreated {
				continue
			}
			if createOnly && entry.Status == http.StatusConflict {
				continue
			}
			if entry.Error != nil {
				return fmt.Errorf("bulk %s upgraded active alert %q into %q failed (status=%d %s): %s", actionName, entry.ID, dest, entry.Status, entry.Error.Type, entry.Error.Reason)
			}
			return fmt.Errorf("bulk %s upgraded active alert %q into %q failed with status %d", actionName, entry.ID, dest, entry.Status)
		}
		chunk.Reset()
		chunkCount = 0
		return nil
	}

	for _, hit := range hits {
		if hit.ID == "" || len(hit.Source) == 0 {
			return fmt.Errorf("legacy active alert document in %q is missing _id or _source", hit.Index)
		}
		metaLine, err := json.Marshal(map[string]any{actionName: map[string]string{"_index": dest, "_id": hit.ID}})
		if err != nil {
			return err
		}
		var compactSource bytes.Buffer
		if err := json.Compact(&compactSource, hit.Source); err != nil {
			return fmt.Errorf("compact legacy active alert %q source: %w", hit.ID, err)
		}
		entryLen := len(metaLine) + compactSource.Len() + 2
		if chunkCount > 0 && chunk.Len()+entryLen > maxBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		chunk.Write(metaLine)
		chunk.WriteByte('\n')
		chunk.Write(compactSource.Bytes())
		chunk.WriteByte('\n')
		chunkCount++
	}
	return flush()
}

// ensureUpgradedWriteBucket 为已有 v3 时间桶配对新建同周期 v4 写入桶，保留旧 v3 桶在读 alias，
// 并将该周期的写 alias 原子切至新建的 v4 物理桶。
func (m *Manager) ensureUpgradedWriteBucket(ctx context.Context, family bucketFamily, start time.Time) error {
	start = bucketStart(start, family.days)
	upgraded := family.upgradeIndex(start)
	metadata := schemaMetadata{
		ManagedBy: managedByLinkd, Entity: family.entity, Role: family.role,
		SchemaVersion: currentSchemaVersion, BucketDays: family.days,
		BucketStart: start.Format(time.RFC3339), BucketEnd: start.AddDate(0, 0, family.days).Format(time.RFC3339),
	}
	if err := m.ensureManagedIndex(ctx, upgraded, metadata); err != nil {
		return fmt.Errorf("ensure upgraded %s bucket %q: %w", family.entity, upgraded, err)
	}
	indices, err := m.aliasIndices(ctx, family.readAlias)
	if err != nil {
		return err
	}
	if !containsString(indices, upgraded) && len(indices) >= m.config.MaxBucketsPerEntity {
		return fmt.Errorf("elasticsearch alias %q reached max bucket count %d", family.readAlias, m.config.MaxBucketsPerEntity)
	}
	if err := m.ensureAlias(ctx, family.readAlias, upgraded, false, false); err != nil {
		return err
	}
	if family.entity == entityAlertHistory {
		if err := m.ensureAlias(ctx, m.router.alertReadAlias(), upgraded, false, false); err != nil {
			return err
		}
	}
	return m.ensureAlias(ctx, family.writeAlias(start), upgraded, true, true)
}

func (m *Manager) verifyWriteAliasTarget(ctx context.Context, alias string, allowed ...string) (string, error) {
	members, err := m.aliasMembers(ctx, alias)
	if err != nil {
		return "", fmt.Errorf("verify elasticsearch write alias %q: %w", alias, err)
	}
	if len(members) == 1 {
		for _, candidate := range allowed {
			if candidate != "" && members[candidate] {
				return candidate, nil
			}
		}
	}
	return "", fmt.Errorf("elasticsearch write alias %q must point to %q with is_write_index=true", alias, allowed[0])
}
