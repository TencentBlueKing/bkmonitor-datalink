// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/cmdbcache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
)

// Every result and reason a refresh of the CMDB index gives is counted under
// its own name: none falls to failed or other.
func TestEveryCMDBIndexReadIsCountedUnderItsOwnName(t *testing.T) {
	recorder := metric.NewRecorder(metric.BuildInfo{})
	const reads, reasons = "alarmd_cmdb_host_index_reads_total", "alarmd_cmdb_host_index_read_reasons_total"
	for _, result := range cmdbcache.ReadResults {
		recorder.RecordCMDBIndexRead(result, cmdbcache.ReasonNone)
		if got := counterValue(t, recorder, reads, map[string]string{"result": result}); got != 1 {
			t.Errorf("result %s counted %v times under its name, want 1", result, got)
		}
	}
	for _, reason := range cmdbcache.ReadReasons {
		before := counterValue(t, recorder, reasons, map[string]string{"reason": reason})
		recorder.RecordCMDBIndexRead(cmdbcache.ReadUnchanged, reason)
		if got := counterValue(t, recorder, reasons, map[string]string{"reason": reason}); got != before+1 {
			t.Errorf("reason %s counted %v times under its name, want %v", reason, got, before+1)
		}
	}
}
