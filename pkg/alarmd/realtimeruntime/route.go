// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime

import (
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
)

// handle files each point of message into the buckets of each group its topic hands it to (016 B6 section 4). A
// message that did not decode was counted by its reader; a row that projects to no point is counted here. A row of a
// metric no group reads is counted not_referenced once a group and goes no further: its metric is the row's, every
// point it projects to carries it, and projecting it is what a point costs most - most of a topic's values are of
// metrics no Plan reads. A row naming no metric is projected, and refused there by name.
func (runtime *Runtime) handle(read *topic, message realtimeinput.Message) {
	on := read.groups.Load()
	// The rows of a metric a group reads, with a salt and without: another table's rows on the topic, or rows of a
	// metric nothing reads, say nothing of the groups' salt.
	var salted, unsalted uint64
	for _, row := range message.Rows {
		if row.Metric == nil {
			continue
		}
		if _, referenced := on.metrics[*row.Metric]; !referenced {
			continue
		}
		if row.Salt != nil {
			salted++
		} else {
			unsalted++
		}
	}
	read.salted.Add(salted)
	read.unsalted.Add(unsalted)
	runtime.handleOn(read.kind, on, message)
}

// handleOn is handle for the groups of on, its rows projected as kind writes them: the topic's groups for its shared
// reader, the one group of a catch-up for its.
func (runtime *Runtime) handleOn(kind string, on *readers, message realtimeinput.Message) {
	if message.Err != nil {
		return
	}
	created := int64(0)
	if !message.CreateTime.IsZero() {
		created = message.CreateTime.UnixMilli()
	}
	for _, row := range message.Rows {
		if row.Metric != nil {
			if _, referenced := on.metrics[*row.Metric]; !referenced {
				for range on.dispatch {
					runtime.observePoint(PointNotReferenced)
				}
				continue
			}
		}
		points, err := realtimeinput.Project(kind, row)
		if err != nil {
			runtime.config.Counts.ObserveProjection(err)
			continue
		}
		for _, point := range points {
			point.CreateTimeMs = created
			for _, entry := range on.dispatch {
				group := entry.group
				if entry.pieces != nil {
					var why string
					if group, why = runtime.pieceOf(entry, point); group == nil {
						runtime.observePoint(why)
						continue
					}
				}
				runtime.observePoint(runtime.routeCounted(group, point))
			}
		}
	}
}

// pieceOf is the piece of a split group held here that point's series falls in, found once for the split group: of
// one split by series hash (016 B9 sections 4 and 5), by the series identity digest its record and State key carry; of
// one split by salt (016 section 4), by the salt of the row it was read from. nil and why where no Plan of it reads the
// point's metric (not_referenced), two of its labels are one dimension, the point has no salt or one no piece holds
// (salt_invalid), or its piece is held elsewhere (not_owned) - each counted once the split group, before its
// conditions are judged.
func (runtime *Runtime) pieceOf(entry dispatched, point realtimeinput.Point) (*heldGroup, string) {
	var any *heldGroup
	for _, piece := range entry.pieces {
		any = piece
		break
	}
	if len(any.byMetric[point.Metric]) == 0 {
		return nil, PointNotReferenced
	}
	var index int
	if entry.dimension == execution.SaltDimension {
		if !point.Salted || point.Salt < 0 || point.Salt >= execution.SaltValues {
			return nil, PointSaltInvalid
		}
		index = execution.SaltPiece(int(point.Salt), entry.count)
	} else {
		digest, err := realtimeperiod.PointSeriesDigest(any.facts, point)
		if err != nil {
			return nil, PointDimensionsConflict
		}
		index = execution.SeriesHashPiece(digest, entry.count)
	}
	piece, held := entry.pieces[index]
	if !held {
		return nil, PointNotOwned
	}
	return piece, ""
}

// routeCounted is route, a point its space filter turned away counted by the group (noteScopeRejected), those
// carrying the labels of no group of the filter whole apart, and reported scope_rejected either way.
func (runtime *Runtime) routeCounted(group *heldGroup, point realtimeinput.Point) string {
	outcome := runtime.route(group, point)
	if outcome == PointScopeRejected || outcome == pointScopeLabelMissing {
		runtime.noteScopeRejected(group.queryGroup, outcome == pointScopeLabelMissing)
		outcome = PointScopeRejected
	}
	return outcome
}

// route is what became of point for group: filed for the Plans of it that read the point's metric and admit its
// series, otherwise why the first of them did not.
func (runtime *Runtime) route(group *heldGroup, point realtimeinput.Point) string {
	plans := group.byMetric[point.Metric]
	if len(plans) == 0 {
		return PointNotReferenced
	}
	admitted := make([]execution.PlanIdentity, 0, len(plans))
	refused := ""
	for _, plan := range plans {
		if why := runtime.admit(plan, point); why != "" {
			if refused == "" {
				refused = why
			}
			continue
		}
		admitted = append(admitted, plan.identity)
	}
	if len(admitted) == 0 {
		return refused
	}
	return string(runtime.config.Buckets.Add(group.queryGroup, admitted, point))
}

// admit is why plan turns point's series away, empty when it does not. The point stream turns away only what the
// Slot would turn away too, for the point never reaches the Slot otherwise (016 B6 section 4): the item's conditions,
// judged here and nowhere else, on the point's labels as they are; and its monitoring target, judged by the
// admission chain on facts the point has - when it names no host, or the host it names is in the CMDB cache. A host
// the cache does not know yet may be known as the period closes, and its series is left to the Slot.
func (runtime *Runtime) admit(plan *heldPlan, point realtimeinput.Point) string {
	label := func(key string) string { return labelValue(point, key) }
	if plan.scope != nil {
		in, decided := plan.scope.Decides(func(key string) (string, bool) { return labelOf(point, key) })
		switch {
		case !decided:
			return pointScopeLabelMissing
		case !in:
			return PointScopeRejected
		}
	}
	if !plan.conditions.Pass(label) {
		return PointConditionRejected
	}
	dimensions, err := realtimeperiod.PointDimensions(plan.facts, point)
	if err != nil {
		// A label's value is text, which always encodes: two labels named one dimension is the one way it fails.
		return PointDimensionsConflict
	}
	facts := runtime.config.Admission.EnrichFor(plan.target.TenantID, dimensions)
	if (facts.HostNaming.NamedID || facts.HostNaming.NamedAddress) && !facts.HostResolved {
		return ""
	}
	if admitted, _, _ := runtime.config.Admission.Admit(plan.target, &facts); !admitted {
		return PointTargetRejected
	}
	return ""
}

// labelOf is the value of point's label key, and whether the point has it.
func labelOf(point realtimeinput.Point, key string) (string, bool) {
	for _, label := range point.Labels {
		if label.Name == key {
			return label.Value, true
		}
	}
	return "", false
}

// labelValue is the value of point's label key, empty for a label it does not have - as the provider's label
// matchers read a missing label.
func labelValue(point realtimeinput.Point, key string) string {
	for _, label := range point.Labels {
		if label.Name == key {
			return label.Value
		}
	}
	return ""
}

func (runtime *Runtime) observePoint(outcome string) {
	if runtime.config.ObservePoint != nil {
		runtime.config.ObservePoint(outcome)
	}
}
