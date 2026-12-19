// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

// Package executortest 提供 executor 及其各采集方式子包的测试共用的辅助。它不导入
// executor，否则 executor 自己的测试会形成循环导入。
package executortest

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
)

// FakeResourceProbe 是资源探针的假实现，按设定值返回并记录读取次数。
type FakeResourceProbe struct {
	// Mu 保护下面的字段，测试并发读取计数时先加锁。
	Mu              sync.Mutex
	MemoryAvailable uint64
	MemoryLimit     uint64
	DiskUsage       uint64
	MemoryErr       error
	DiskErr         error
	MemoryCalls     int
	DiskCalls       int
}

func (p *FakeResourceProbe) MemoryAvailableBytes() (uint64, error) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	p.MemoryCalls++
	return p.MemoryAvailable, p.MemoryErr
}

func (p *FakeResourceProbe) MemoryLimitBytes() uint64 {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	return p.MemoryLimit
}

func (p *FakeResourceProbe) DirectoryUsageBytes(string) (uint64, error) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	p.DiskCalls++
	return p.DiskUsage, p.DiskErr
}

func (p *FakeResourceProbe) Set(memoryAvailable, diskUsage uint64) {
	p.Mu.Lock()
	p.MemoryAvailable = memoryAvailable
	p.DiskUsage = diskUsage
	p.Mu.Unlock()
}

// NewTaskConfig 构造一个已通过校验的单机执行配置，供 RunCPU 级别的测试使用。
func NewTaskConfig(t *testing.T, pids ...int32) *configs.ActiveProfileTaskConfig {
	t.Helper()
	conf := configs.NewActiveProfileTaskConfig()
	conf.BKTenantID = "system"
	conf.BizID = 11
	conf.TaskID = 1001
	conf.BKHostID = 456
	conf.Name = "native-cpu-demo"
	conf.Creator = "admin"
	conf.OutputDir = t.TempDir()
	conf.Schedule = configs.ActiveProfileScheduleConfig{
		Type:      configs.ActiveProfileScheduleOnceAt,
		ExecuteAt: time.Now().Add(time.Hour).UnixMilli(),
		Timezone:  "UTC",
	}
	conf.ProcessSelector = configs.ActiveProfileProcessSelector{
		Type: configs.ActiveProfileSelectorPID,
		PIDs: SelectorPIDs(pids),
	}
	conf.EventDataID = 110001
	conf.ProfileDataID = 110002
	conf.ProfileAppName = "builtin_profile_app"
	conf.ProfileServiceName = "builtin_profile_app"
	if err := conf.Clean(); err != nil {
		t.Fatal(err)
	}
	return conf
}

func SelectorPIDs(pids []int32) string {
	items := make([]string, len(pids))
	for i, pid := range pids {
		items[i] = strconv.Itoa(int(pid))
	}
	return strings.Join(items, configs.ActiveProfileSelectorSeparator)
}
