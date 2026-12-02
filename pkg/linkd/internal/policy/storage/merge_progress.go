// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"linkd/internal/policy"
)

// CompareAndSetMergeProgress 只提交执行进度；成员位置来自同版本的固定成员列表。
// 返回提交后的版本，调用方复用已经验证的不可变快照，不再读回整组。
func (s *Store) CompareAndSetMergeProgress(ctx context.Context, kind, id, expected string, fields map[string]any, members map[int]string, work bool) (string, error) {
	if !isMergeWork(kind) || expected == "" {
		return "", policy.ErrInvalid
	}
	if err := valid(kind, id); err != nil {
		return "", err
	}
	var seq, term int64
	if _, err := fmt.Sscanf(expected, "%d:%d", &seq, &term); err != nil {
		return "", err
	}
	states := make([]map[string]any, 0, len(members))
	for index, state := range members {
		states = append(states, map[string]any{"index": index, "state": state})
	}
	// 3. 脚本仅替换可变字段与本批成员状态；不把整个 members 数组发回 ES。
	raw, err := json.Marshal(map[string]any{"script": map[string]any{
		"lang":   "painless",
		"source": "for (def e : params.fields.entrySet()) { ctx._source.payload[e.getKey()] = e.getValue(); } for (def m : params.members) { ctx._source.payload.members[m.index].state = m.state; } ctx._source.work = params.work;",
		"params": map[string]any{"fields": fields, "members": states, "work": work},
	}})
	if err != nil {
		return "", err
	}
	q := url.Values{"refresh": {"false"}, "if_seq_no": {strconv.FormatInt(seq, 10)}, "if_primary_term": {strconv.FormatInt(term, 10)}}
	status, raw, err := s.request(ctx, http.MethodPost, "/"+s.table(kind)+"/_update/"+url.PathEscape(id)+"?"+q.Encode(), raw)
	if err != nil {
		return "", err
	}
	if status == http.StatusConflict || status == http.StatusNotFound {
		return "", policy.ErrConflict
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("update merge progress: HTTP %d", status)
	}
	var response struct {
		Seq  int64 `json:"_seq_no"`
		Term int64 `json:"_primary_term"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d:%d", response.Seq, response.Term), nil
}
