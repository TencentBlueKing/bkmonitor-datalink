// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build !aix
// +build !aix

package storage

import (
	"path/filepath"
	"testing"
)

// T20: Failed Flush retains dirty cache entries, returns errors, and Close joins background flusher cleanly.
func TestLocalStorageFlushErrorRetainsDirtyAndCloseReturnsError(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	ls, err := NewLocalStorage(dbPath)
	if err != nil {
		t.Fatalf("NewLocalStorage failed: %v", err)
	}

	if err := ls.Set("k1", "v1", 0); err != nil {
		t.Fatalf("Set k1 failed: %v", err)
	}
	if err := ls.Flush(); err != nil {
		t.Fatalf("initial Flush failed: %v", err)
	}

	// Simulate newer dirty write and then force underlying BoltDB failure on next flush.
	if err := ls.Set("k2", "v2", 0); err != nil {
		t.Fatalf("Set k2 failed: %v", err)
	}
	_ = ls.store.Close()

	beforeFailMetric := metricStorageFlushFailedTotal.Get()
	if err := ls.Flush(); err == nil {
		t.Fatal("expected Flush error when BoltDB is closed")
	}
	if got := metricStorageFlushFailedTotal.Get(); got != beforeFailMetric+1 {
		t.Fatalf("storage_flush_failed_total = %d, want %d", got, beforeFailMetric+1)
	}

	// Dirty key k2 MUST still remain in cache instead of being dropped.
	val, err := ls.Get("k2")
	if err != nil || val != "v2" {
		t.Fatalf("expected k2=\"v2\" retained in dirty cache after failed Flush, got (%q, %v)", val, err)
	}

	// Close stops background flusher cleanly and propagates Flush/Close error instead of swallowing.
	if err := ls.Close(); err == nil {
		t.Fatal("expected Close error to propagate when final Flush fails")
	}

	// Reopening database reads previously committed k1 intact without corruption.
	reopened, err := NewLocalStorage(dbPath)
	if err != nil {
		t.Fatalf("reopen NewLocalStorage failed: %v", err)
	}
	defer reopened.Close()

	v1, err := reopened.Get("k1")
	if err != nil || v1 != "v1" {
		t.Fatalf("reopened Get(k1) = (%q, %v), want (v1, nil)", v1, err)
	}
}
