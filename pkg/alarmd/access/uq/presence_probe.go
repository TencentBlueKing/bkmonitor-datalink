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
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// PresenceProbe asks whether any of a table's metrics has a point in
// [Start, End), in Unix seconds (for points at whole seconds, as
// buildPresenceWire asks it), under a tenant's scope: the question the
// realtime period source asks the aggregation link when its channel is not
// healthy (016 section 3.3). The metrics are a bk_monitor time series
// table's fields, as a REAL_TIME item reads them.
type PresenceProbe struct {
	TenantID       string
	SpaceScope     string
	GlobalBusiness bool
	Timezone       string
	TableID        string
	Metrics        []string
	Start, End     int64
}

// PresenceAnswer is what came back: whether a point was counted, or why the
// question went unanswered. Timeout is a failure that was the deadline's.
type PresenceAnswer struct {
	Present bool
	Err     error
	Timeout bool
}

// ProbePresence sends probe as one structured query and says whether any of
// its metrics had a point. The caller bounds it by ctx.
func (client *Client) ProbePresence(ctx context.Context, probe PresenceProbe) PresenceAnswer {
	path, encoded, headers, err := buildPresenceWire(probe)
	if err != nil {
		return PresenceAnswer{Err: err}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.endpoint+path, bytes.NewReader(encoded))
	if err != nil {
		return PresenceAnswer{Err: err}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(headerQuerySource, client.querySource)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	markReplayable(request)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return PresenceAnswer{Err: err, Timeout: errors.Is(err, context.DeadlineExceeded)}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxProbeAnswerBytes))
		return PresenceAnswer{Err: fmt.Errorf("alarmd access uq: presence probe answered HTTP %d", response.StatusCode)}
	}
	var decoded probeAnswer
	if err := json.NewDecoder(io.LimitReader(response.Body, maxProbeAnswerBytes)).Decode(&decoded); err != nil {
		return PresenceAnswer{Err: fmt.Errorf("alarmd access uq: decode presence probe: %w", err), Timeout: errors.Is(err, context.DeadlineExceeded)}
	}
	points := 0
	for _, series := range decoded.Series {
		points += pointsAboveZero(series)
	}
	switch {
	case points > 0:
		// A point counted is a point that exists, whole answer or not.
		return PresenceAnswer{Present: true}
	case decoded.IsPartial == nil:
		return PresenceAnswer{Err: errors.New("alarmd access uq: presence probe answer without is_partial")}
	case *decoded.IsPartial:
		return PresenceAnswer{Err: errors.New("alarmd access uq: presence probe answer partial, no point counted")}
	case decoded.Status != nil && decoded.Status.Code != "":
		// The service named a condition instead of answering, the table or a
		// field not known to it among them: not an answer that there is no
		// data.
		return PresenceAnswer{Err: fmt.Errorf("alarmd access uq: presence probe answered status %s", decoded.Status.Code)}
	}
	return PresenceAnswer{}
}

// Every clause of a presence probe is a bk_monitor time series table's field,
// compiled as the legacy compiler compiles one (compileLegacyQueryConfig).
const (
	presenceDriver    = "influxdb"
	presenceTimeField = "time"
)

// buildPresenceWire is a presence probe as the provider takes it: the
// structured endpoint, a clause per metric counting its points over the
// window at one grid point, no condition and no grouping, the clauses joined
// by or so that the answer is empty only when none had a point. The scope is
// the probe's, as scopeHeaders and bodySpace put a query's.
//
// The provider evaluates a range query at its start's grid points up to and
// including its end, each over its own look-back (t - window, t] (see
// requestEnd), so asked from Start to End the probe would be two grid points
// reading (Start - window, End]: the period before it and the next period's
// first second. Asked at End - 1 alone - start and end both, one grid point
// whatever the window - it reads (Start - 1, End - 1], which for points at
// whole seconds is [Start, End). A point below a second is read a second
// early: one in the second before Start counts, one in the last second
// before End does not.
func buildPresenceWire(probe PresenceProbe) (string, []byte, map[string]string, error) {
	if probe.TableID == "" || len(probe.Metrics) == 0 || probe.End <= probe.Start {
		return "", nil, nil, errors.New("alarmd access uq: a presence probe needs a table, a metric and a window")
	}
	window := strconv.FormatInt(probe.End-probe.Start, 10) + "s"
	clauses := make([]queryClause, 0, len(probe.Metrics))
	references := make([]string, 0, len(probe.Metrics))
	for index, metric := range probe.Metrics {
		reference := "m" + strconv.Itoa(index)
		references = append(references, reference)
		clauses = append(clauses, queryClause{TableID: probe.TableID, FieldName: metric, Driver: presenceDriver,
			TimeField: presenceTimeField, ReferenceName: reference, Functions: []queryFunction{{Method: "sum"}},
			TimeAggregation: timeAggregation{Function: "count_over_time", Window: window}})
	}
	scope := execution.QueryPlanFacts{TenantID: probe.TenantID, SpaceScope: probe.SpaceScope, GlobalBusiness: probe.GlobalBusiness}
	body := request{QueryList: clauses, MetricMerge: strings.Join(references, " or "),
		StartTime: strconv.FormatInt(probe.End-1, 10), EndTime: strconv.FormatInt(probe.End-1, 10), Step: window,
		SpaceUID: bodySpace(scope), Timezone: probe.Timezone, NotTimeAlign: true}
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", nil, nil, fmt.Errorf("alarmd access uq: encode presence probe: %w", err)
	}
	return "/query/ts", encoded, scopeHeaders(scope), nil
}
