// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const (
	// tagValuesPath is the provider's listing of a query's dimension values
	// (unify-query HandlerTagValues).
	tagValuesPath = "/query/ts/info/tag_values"
	// tagValuesWindowSeconds is the window a listing is asked over: a day.
	// On VictoriaMetrics a shorter one is answered by a count over the data
	// (QueryLabelValues), as slow as the read it stands in for; a day or more
	// by the store's own listing (DirectLabelValues), whose window is coarse
	// anyway (015 C2 section 4.9, (d)).
	tagValuesWindowSeconds = 24 * 60 * 60
	// tagValuesMaxBytes bounds an answer: ten thousand values of each of a
	// few dimensions, far past any a listing within its limit holds.
	tagValuesMaxBytes = 32 << 20
)

// tagValuesParams is the provider's listing request: one query clause's
// table, metric and conditions as the query sends them, the dimensions
// asked, the limit of each, and the window in Unix seconds.
type tagValuesParams struct {
	TSDBMap    map[string][]execution.QueryStorage `json:"tsdb_map,omitempty"`
	DataSource string                              `json:"data_source,omitempty"`
	TableID    string                              `json:"table_id,omitempty"`
	Metric     string                              `json:"metric_name"`
	IsRegexp   bool                                `json:"is_regexp"`
	Conditions conditions                          `json:"conditions"`
	Keys       []string                            `json:"keys"`
	Limit      int                                 `json:"limit"`
	Start      string                              `json:"start_time"`
	End        string                              `json:"end_time"`
}

type tagValuesAnswer struct {
	Values map[string][]string `json:"values"`
}

// DimensionValues lists the values the dimensions of spec's series hold, at
// most limit of each, as the provider's tag_values answers them over the day
// before the query's end (execution.DimensionValuesProvider). It asks with
// the first query clause's table, metric and conditions as the query sends
// them, an "or" between conditions kept: every dimension asked is a group-by
// of every clause of a sliced query. A query the provider reads as PromQL
// carries no conditions to ask by, and is refused.
//
// budget, when positive, bounds the listing from now on the client's clock
// (WithNow), the clock its queries are timed on.
//
// The answer says nothing of being cut short - the provider stops each list
// at its limit, its own or the one asked, whichever is less - nor of a route
// it dropped: a caller takes the lists for a shape only.
func (client *Client) DimensionValues(ctx context.Context, spec execution.PhysicalQuerySpec, dimensions []string, limit int,
	budget time.Duration) (map[string][]string, error) {
	if client == nil || len(dimensions) == 0 || limit <= 0 {
		return nil, errors.New("alarmd access uq: dimension values need a client, dimensions and a limit")
	}
	if budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, client.now().Add(budget))
		defer cancel()
	}
	if spec.PlanFacts.PromQL != nil {
		return nil, errors.New("alarmd access uq: a PromQL query lists no dimension values")
	}
	body, err := buildRequestCarrying(spec, carriesAPMApp(spec))
	if err != nil {
		return nil, err
	}
	if len(body.QueryList) == 0 {
		return nil, errors.New("alarmd access uq: dimension values of a query of no clause")
	}
	clause := body.QueryList[0]
	end := requestEndOf(spec)
	encoded, err := json.Marshal(tagValuesParams{
		TSDBMap: body.TSDBMap, DataSource: clause.DataSource, TableID: clause.TableID, Metric: clause.FieldName,
		IsRegexp: clause.IsRegexp, Conditions: clause.Conditions, Keys: append([]string(nil), dimensions...), Limit: limit,
		Start: strconv.FormatInt(end-tagValuesWindowSeconds, 10), End: strconv.FormatInt(end, 10),
	})
	if err != nil {
		return nil, fmt.Errorf("alarmd access uq: encode dimension values request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.endpoint+tagValuesPath, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("alarmd access uq: build dimension values request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(headerQuerySource, client.querySource)
	for name, value := range scopeHeaders(spec.PlanFacts) {
		request.Header.Set(name, value)
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("alarmd access uq: dimension values: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
		return nil, fmt.Errorf("alarmd access uq: dimension values answered HTTP %d", response.StatusCode)
	}
	var answer tagValuesAnswer
	decoder := json.NewDecoder(io.LimitReader(response.Body, tagValuesMaxBytes+1))
	if err := decoder.Decode(&answer); err != nil {
		return nil, fmt.Errorf("alarmd access uq: decode dimension values: %w", err)
	}
	values := make(map[string][]string, len(dimensions))
	for _, dimension := range dimensions {
		if listed, ok := answer.Values[dimension]; ok {
			values[dimension] = listed
		}
	}
	return values, nil
}
