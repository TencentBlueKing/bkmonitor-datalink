// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package metricmetadata

import (
	"testing"
	"time"
)

func TestApplyPlanToIDsAndCacheDelta(t *testing.T) {
	c := newGroupCache()
	c.putValue("cpu", "fp1", 1)
	c.putValue("mem", "fp2", 2)
	c.putValue("cpu", "fp3", 3)

	// Replace cpu(1 -> 3) and keep mem(2): delta should be {1: -1, 3: +1}.
	newIDs, delta := applyPlanToIDs(c, []uint32{1, 2}, map[string]uint32{"cpu": 3})
	if len(newIDs) != 2 || newIDs[0] != 2 || newIDs[1] != 3 {
		t.Fatalf("newIDs=%v", newIDs)
	}
	if delta[1] != -1 || delta[3] != 1 || len(delta) != 2 {
		t.Fatalf("delta=%v", delta)
	}
}

func TestGroupCacheLRUAndTTL(t *testing.T) {
	opts := DefaultOptions()
	opts.MaxCachedGroups = 2
	opts.CacheTTL = 10 * time.Minute
	svc := NewMetricMetaSvc(nil, opts)

	cur := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return cur }

	c1 := svc.cacheOf(1)
	cur = cur.Add(time.Minute)
	c2 := svc.cacheOf(2)
	cur = cur.Add(time.Minute)
	// Touch group 1 so group 2 is the least recently used.
	if svc.cacheOf(1) != c1 {
		t.Fatal("expected group 1 cache hit")
	}
	cur = cur.Add(time.Minute)
	c3 := svc.cacheOf(3)
	if !svc.isCacheCurrent(1, c1) || svc.isCacheCurrent(2, c2) || !svc.isCacheCurrent(3, c3) {
		t.Fatalf("expected group 2 evicted by LRU, caches=%d", len(svc.caches))
	}

	// Advance past TTL from c1.loadedAt (00:00 -> 00:11): group 1 must refresh.
	cur = cur.Add(8 * time.Minute)
	c1New := svc.cacheOf(1)
	if c1New == c1 {
		t.Fatal("expected group 1 cache to expire after TTL")
	}
}

func TestGroupCacheDeleteValue(t *testing.T) {
	c := newGroupCache()
	c.valueCountLoaded = true
	c.valueTotal = 2
	c.putValue("cpu", "fp1", 10)
	c.putValue("cpu", "fp2", 11)

	c.deleteValue(10)
	if _, ok := c.idToField[10]; ok {
		t.Fatal("expected id 10 removed from idToField")
	}
	if _, ok := c.valueIDs["cpu"]["fp1"]; ok {
		t.Fatal("expected fp1 removed from valueIDs")
	}
	if c.valueIDs["cpu"]["fp2"] != 11 || c.valueTotal != 1 {
		t.Fatalf("unexpected remaining cache state: %+v total=%d", c.valueIDs, c.valueTotal)
	}
}

func TestJitteredCacheTTLBounds(t *testing.T) {
	ttl := 30 * time.Minute
	lo := 27 * time.Minute
	for i := 0; i < 100; i++ {
		got := jitteredCacheTTL(ttl)
		if got < lo || got > ttl {
			t.Fatalf("jitteredCacheTTL(%s) = %s, want [%s, %s]", ttl, got, lo, ttl)
		}
	}
	if got := jitteredCacheTTL(0); got != 0 {
		t.Fatalf("jitteredCacheTTL(0) = %s, want 0", got)
	}
}
