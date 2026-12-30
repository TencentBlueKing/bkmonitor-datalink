// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package executor

import (
	"testing"
)

func TestResourceLimitPathV2(t *testing.T) {
	path, ok := resourceLimitPathV2("0::/system.slice/gse.service/collector-bkmonitorbeat\n")
	if !ok || path != "/system.slice/gse.service/collector-bkmonitorbeat" {
		t.Fatalf("path = %q, %t", path, ok)
	}
	if _, ok := resourceLimitPathV2("0::/system.slice/gse.service\n"); ok {
		t.Fatal("a cgroup that is not a resource_limit cgroup must not match")
	}
}

func TestParseCPUStatV2(t *testing.T) {
	got, ok := parseCPUStatV2("usage_usec 100\nnr_periods 120\nnr_throttled 118\nthrottled_usec 128337678\n")
	if !ok || got != (CPUThrottling{Periods: 120, ThrottledPeriods: 118}) {
		t.Fatalf("throttling = %+v, %t", got, ok)
	}
	if _, ok := parseCPUStatV2("usage_usec 100\nuser_usec 60\n"); ok {
		t.Fatal("cpu.stat without a CPU limit has no nr_periods")
	}
}

func TestCPUThrottlingSince(t *testing.T) {
	after := CPUThrottling{Periods: 150, ThrottledPeriods: 30}
	if got := after.Since(CPUThrottling{Periods: 30, ThrottledPeriods: 12}); got != (CPUThrottling{Periods: 120, ThrottledPeriods: 18}) {
		t.Fatalf("Since() = %+v", got)
	}
	if got := after.Since(CPUThrottling{Periods: 200}); got != (CPUThrottling{}) {
		t.Fatalf("Since() over a recreated cgroup = %+v, want zero", got)
	}
}
