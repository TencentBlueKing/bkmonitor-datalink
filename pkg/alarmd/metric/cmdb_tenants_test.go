// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package metric

import (
	"fmt"
	"testing"
)

// The default tenant and those that cannot be decided on have a series of their
// own before the rest.
func TestCMDBTenantsReadTheirIndexesAtScrape(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	readings := []CMDBTenantReading{{Tenant: "default"}}
	for index := 0; index < MaxCMDBTenantSeries; index++ {
		readings = append(readings, CMDBTenantReading{Tenant: fmt.Sprintf("t%d", index)})
	}
	readings = append(readings, CMDBTenantReading{Tenant: "down", Degraded: true})
	recorder.SetCMDBTenantSource(func() []CMDBTenantReading { return readings })
	read := func(family string) map[string]float64 {
		values := map[string]float64{}
		for _, sample := range gatherFamily(t, recorder, family) {
			values[sample.GetLabel()[0].GetValue()] = sample.GetGauge().GetValue()
		}
		return values
	}
	degraded := read("alarmd_cmdb_tenant_index_degraded")
	if zero, listed := degraded["default"]; len(degraded) != MaxCMDBTenantSeries || !listed || zero != 0 || degraded["down"] != 1 {
		t.Fatalf("degraded = %v, want 100 with the default at 0 and down at 1", degraded)
	}
}
