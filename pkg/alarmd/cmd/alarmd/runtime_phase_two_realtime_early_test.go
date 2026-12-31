// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/admission"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/detect"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
)

// The ports of a realtime input built to read nothing: no query, no channel record, no presence, no admission.
type noQueryPermits struct{}

func (noQueryPermits) AcquireQueryPermit(context.Context, execution.SlotIdentity, execution.Operation, time.Time) (access.QueryPermit, error) {
	return nil, errors.New("fixture: no query")
}

func (noQueryPermits) AcquireRecoveryChannels(context.Context, execution.SlotIdentity, execution.Operation, time.Time, int, func()) (
	access.RecoveryChannels, error) {
	return nil, errors.New("fixture: no recovery")
}

type noQueryProvider struct{}

func (noQueryProvider) Execute(context.Context, execution.QueryAttempt, execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	return execution.ProviderCompletion{}, errors.New("fixture: no read")
}

type noChannelRecords struct{}

func (noChannelRecords) HMGet(context.Context, string, ...string) *redis.SliceCmd {
	return redis.NewSliceResult(nil, errors.New("fixture: no channel record"))
}

type noPresence struct{}

func (noPresence) ProbePresence(context.Context, accessuq.PresenceProbe) accessuq.PresenceAnswer {
	return accessuq.PresenceAnswer{}
}

type noPeriods struct{}

func (noPeriods) ReadPeriod(context.Context, accessuq.PeriodRead, func(context.Context, accessuq.PeriodSeries) error) accessuq.PeriodAnswer {
	return accessuq.PeriodAnswer{Complete: true}
}

type noAdmission struct{}

func (noAdmission) PrimeFor(context.Context, string) {}

func (noAdmission) EnrichFor(string, map[string]json.RawMessage) admission.Facts {
	return admission.Facts{}
}

func (noAdmission) Admit(admission.PlanContext, *admission.Facts) (bool, string, string) {
	return false, "", ""
}

// A realtime input as the worker builds it shows the early judge bound to it each realtime Slot its query port reads
// under its group's current lifecycle, a polled Slot's not: its router is built to (016 B6 section 7b).
func TestTheRealtimeInputShowsItsEarlyJudgeEachRealtimeSlotItReads(t *testing.T) {
	plans := &providerPlans{realtime: map[execution.QueryRevision]bool{"q-realtime": true}}
	polled, err := access.NewSource(plans, noQueryProvider{}, noQueryPermits{}, access.Config{MinReadyDelay: time.Second, Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	detector, err := detect.NewEvaluator(detect.NewDefaultRegistry())
	if err != nil {
		t.Fatal(err)
	}
	realtime, err := newPhaseTwoRealtime(phaseTwoRealtimeInputs{Polled: polled, Access: access.Config{MinReadyDelay: time.Second},
		Plans: plans, Channels: noChannelRecords{}, Presence: noPresence{}, Periods: noPeriods{}, Permits: noQueryPermits{}, Detect: detector, Admission: noAdmission{},
		Recorder: metric.NewRecorder(metric.BuildInfo{}), Now: time.Now})
	if err != nil {
		t.Fatal(err)
	}
	judge := &shownContracts{}
	realtimeBound(realtime, "realtime-group", 7, judge)
	read := func(queryGroup execution.QueryGroupIdentity, revision execution.QueryRevision, lifecycle realtimeruntime.Lifecycle) execution.FrozenExecutionContractRef {
		contract := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: queryGroup,
			EvaluationTime: 1_788_000_060}, QueryRevision: revision}
		// Read by sources that read nothing here: what they answer is not this case's.
		_, _ = realtime.router.Execute(realtimeruntime.WithLifecycle(context.Background(), lifecycle),
			execution.QueryExecutionRequest{Operation: execution.OperationNormal, Contract: contract, AttemptNo: 1}, nil)
		return contract
	}
	shown := read("realtime-group", "q-realtime", 7)
	read("realtime-group", "q-realtime", 6)
	read("polled-group", "q-polled", 7)
	if !reflect.DeepEqual(judge.contracts, []execution.FrozenExecutionContractRef{shown}) {
		t.Fatalf("the early judge shown %+v, want the realtime Slot's contract alone", judge.contracts)
	}
}
