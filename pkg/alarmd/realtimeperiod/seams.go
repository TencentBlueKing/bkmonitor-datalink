// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package realtimeperiod is a realtime Query Group's periods (016 section
// 3): the buckets its points are filed in as they are read, the watermark a
// period closes by, and the source its Slot reads a closed period's records
// from. This file holds the seams other parts are written against - the
// point stream files points here (Buckets), and this reads the reader's
// partitions (TopicProgress) and the channel records (ChannelStates) - so
// each side can be built and tested apart.
package realtimeperiod

import (
	"context"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// Buckets is where the point stream files the points of the realtime Query
// Groups this worker holds.
type Buckets interface {
	// Add files point, a point the stream read for queryGroup that its
	// owner holds, whose metric the group references and whose series
	// passed the conditions of each of plans (none: not called), in its
	// series' bucket of the period its event time falls in. The goroutine
	// of every partition the stream reads calls it at once: it is safe for
	// that, and it does no blocking I/O - a slow write in it would hold that
	// partition's reads and with them every period's watermark. A point that
	// is the first of its series in its period to cross a Level (016 section
	// 3.4) is handed to a bounded queue whose writer judges it and writes its
	// event outside Add; a point that finds the queue full is still filed,
	// and Add still says accepted - its period's close judges it and writes
	// its event as it would have - and the early event not made is counted
	// by the buckets by name.
	Add(queryGroup execution.QueryGroupIdentity, plans []execution.PlanIdentity, point realtimeinput.Point) AddResult
}

// AddResult is what Add did with a point.
type AddResult string

// AddResult's values, closed.
const (
	// AddAccepted: filed in its series' bucket of an open period.
	AddAccepted AddResult = "accepted"
	// AddLateAfterClose: its period was closed and committed; dropped, the
	// committed period left as it was (016 section 3.5).
	AddLateAfterClose AddResult = "late_after_close"
	// AddReplaySkipped: of a period committed before the group was taken
	// over, read again by the replay that placed the reader; dropped (016
	// section 4).
	AddReplaySkipped AddResult = "replay_skipped"
	// AddOverQuota: a series with no bucket yet in a group whose share the
	// buckets have taken; dropped, and the group's period read PARTIAL (016
	// section 3.2).
	AddOverQuota AddResult = "over_quota"
	// AddNotHeld: of a group, or for a Plan, the buckets do not hold - the
	// group let go of while its partitions were still read; dropped.
	AddNotHeld AddResult = "not_held"
	// AddPlanRevised: judged by the levels its only Plans had before they
	// were held with another revision, as it was filed; dropped, the Plans
	// reading its period PARTIAL.
	AddPlanRevised AddResult = "plan_revised"
)

// AddResults is the closed set of AddResult.
func AddResults() []AddResult {
	return []AddResult{AddAccepted, AddLateAfterClose, AddReplaySkipped, AddOverQuota, AddNotHeld, AddPlanRevised}
}

// TopicProgress is how far a topic's partitions have been read for a group:
// what a period's watermark is taken over (016 section 3.3). It is the
// group's own: a group taken over while the topic's reader reads ahead of it
// is not caught up until its catch-up has read up to where it registered, and
// a period of it closing by another group's watermark would be handed over
// short (016 B6).
// Holdings is the runtime that holds the groups' buckets (realtimeruntime.Runtime), as the period source tells and asks
// it of each realtime Slot.
type Holdings interface {
	// SlotFrozen shows it a realtime Slot's frozen Plan as the Slot reads its period, under the Slot's ctx - the
	// lifecycle of the Runner it runs under rides on it: a group held for other Plans, or whose holding was refused
	// for Plans the Slot no longer freezes, is held again for these. It reads no store.
	SlotFrozen(ctx context.Context, queryGroup execution.QueryGroupIdentity, contractRef execution.FrozenExecutionContractRef,
		frozen access.FrozenPlan)
	// Refusal is why the group's holding was refused, one of RefusalDetails; false while it was not.
	Refusal(queryGroup execution.QueryGroupIdentity) (detail string, refused bool)
}

// InputUnconfigured is the holdings of a worker configured to read no realtime input: every group's holding refused,
// as RealtimeInputUnconfiguredDetail, and nothing held.
type InputUnconfigured struct{}

// SlotFrozen holds nothing.
func (InputUnconfigured) SlotFrozen(context.Context, execution.QueryGroupIdentity, execution.FrozenExecutionContractRef,
	access.FrozenPlan) {
}

// Refusal refuses every group.
func (InputUnconfigured) Refusal(execution.QueryGroupIdentity) (string, bool) {
	return RealtimeInputUnconfiguredDetail, true
}

type TopicProgress interface {
	// Progress is every partition of cluster's topic as Kafka's metadata
	// last listed it, by partition, as read now for queryGroup: one listed
	// and not yet placed, or placed and failed or closed, is there and not
	// Ready. known is false while the metadata has not been read: no
	// partition, and no watermark.
	Progress(queryGroup execution.QueryGroupIdentity, cluster, topic string) (partitions map[int32]realtimeinput.PartitionProgress, known bool)
}

// The PARTIAL reasons a Plan reads a period by the crosscheck of its
// channel against the aggregate path (016 B4, ChannelCrosscheck): the
// channel's phase not Ok, or its topic silent, while the aggregate path
// holds points of the Plan's metric; or the crosscheck not answering.
const (
	PeriodPartialPhaseNotOKVMPresent  = "phase_not_ok_vm_present"
	PeriodPartialTopicSilentVMPresent = "topic_silent_vm_present"
	PeriodPartialCrosscheckFailed     = "crosscheck_failed"
)

// RealtimeGroupRef is a realtime Query Group as the crosscheck asks of it:
// its identity, the tenant and business of its facts, its table, its
// input's cluster and topic, and what its query header carries besides -
// its space, whether it reads every business of its tenant, its timezone -
// all from the group's own facts.
type RealtimeGroupRef struct {
	QueryGroup     execution.QueryGroupIdentity
	TenantID       string
	BusinessID     string
	ResultTableID  string
	Cluster        string
	Topic          string
	SpaceScope     string
	GlobalBusiness bool
	Timezone       string
}

// ChannelCrosscheck asks the aggregate path whether the points of a
// period's metrics that did not arrive were there to arrive (016 B4). It
// is asked of a period the group reads whole, at most once concluded a
// period; partitions and known are what the period was closed by.
type ChannelCrosscheck interface {
	// PeriodPartial is, by metric, why the Plans reading it read the period
	// PARTIAL, none for a metric read as usual. A retryAt not zero asks to
	// be asked again then - after now, no later than the period's start and
	// 150 s - and is honoured once a period: asked again and deferring
	// again, every metric reads PeriodPartialCrosscheckFailed.
	PeriodPartial(ctx context.Context, group RealtimeGroupRef, metrics []string, periodStart int64,
		partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) (reasons map[string]string, retryAt time.Time)
}

// ChannelStates is what the channel records say of a realtime item as a
// period closes: whether its channel has taken effect, so its absence is
// judged (016 section 5.4, REALTIME_CHANNEL_PENDING).
type ChannelStates interface {
	// NoDataFrom is when, in Unix milliseconds, each of items of the tenant's
	// result table is judged for no data from: its channel's applied_at and
	// 90 s. An item not in from has not taken effect - no record for the
	// table, the item not among its applied items, its source not resolved -
	// and err is not nil when the record could not be read; either way no
	// data is judged, and the two are counted apart. A table's items are
	// asked together, the table's record read once from the store: ctx is
	// the closing period's deadline, and the read is the control plane's
	// (redisfailure.CallerControlPlane). Each item is a Plan's own
	// (contract.RealtimeItemV2.Item).
	NoDataFrom(ctx context.Context, tenant, resultTableID string, items []contract.RealtimeItemKey) (from map[contract.RealtimeItemKey]int64, err error)
}
