// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package metric

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// The refusals by class add up to the queries counted refused: a word
// outside the closed list is one nobody knows, and a query with another
// outcome is none, whatever it carries.
func TestTheRefusalsByClassAreEveryRefusedQuery(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	for _, answer := range []observability.PhysicalQueryAnswer{
		{Outcome: observability.PhysicalQueryRejected, Refusal: execution.RejectionClassVMSampleLimit},
		{Outcome: observability.PhysicalQueryRejected, Refusal: execution.RejectionClassVMSampleLimit},
		{Outcome: observability.PhysicalQueryRejected, Refusal: "HTTP_400"},
		{Outcome: observability.PhysicalQueryRejected},
		{Outcome: observability.PhysicalQueryOK, Refusal: execution.RejectionClassVMSampleLimit},
	} {
		recorder.RecordPhysicalQueryAnswer(answer)
	}
	refusals := recorder.phaseTwo.flow.queryRefusals
	for _, class := range execution.QueryRefusals {
		want := map[string]float64{execution.RejectionClassVMSampleLimit: 2, execution.RefusalUnrecognized: 2}[class]
		if got := testutil.ToFloat64(refusals.WithLabelValues(class)); got != want {
			t.Errorf("%s = %v, want %v", class, got, want)
		}
	}
	if got := testutil.CollectAndCount(refusals); got != len(execution.QueryRefusals) {
		t.Errorf("%d cells, want the closed list's %d", got, len(execution.QueryRefusals))
	}
}
