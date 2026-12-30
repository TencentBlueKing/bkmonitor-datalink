// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package java

import (
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
)

// ledger 记录本进程里各处资源（目标 /tmp 的空间、目标 JVM 的内存）已经预留给在途录制的数量，同时运行
// 的多个执行共用一份。已经用掉的部分同时体现在剩余量与预留里，判断偏保守。轻量 CLI 是独立进程，
// 不与常驻 Beat 共用账本。
type ledger[K comparable] struct {
	mu       sync.Mutex
	reserved map[K]uint64
}

func newLedger[K comparable]() *ledger[K] {
	return &ledger[K]{reserved: make(map[K]uint64)}
}

// reserve 把 key 上已有的预留交给 check 判断能否再放下一次录制，放得下就预留 bytes 并返回
// 释放函数（可重复调用）。判断与登记在同一把锁里，并发的预检不会同时看到同一份余量。
func (l *ledger[K]) reserve(key K, bytes uint64, check func(reserved uint64) error) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := check(l.reserved[key]); err != nil {
		return nil, err
	}
	l.reserved[key] = executor.SaturatingAdd(l.reserved[key], bytes)
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.reserved[key] <= bytes {
				delete(l.reserved, key)
				return
			}
			l.reserved[key] -= bytes
		})
	}, nil
}
