// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Storage configuration reads from Redis, by how the key set was found.
const (
	// StorageReadByIDs: GET of the IDs from the latest storage notification or full read.
	StorageReadByIDs = "ids"
	// StorageReadScanUnwatched: no live subscription on this client, so a notification could be missed.
	StorageReadScanUnwatched = "scan_unwatched"
	// StorageReadScanInitial: subscribed, but no ID set is known yet.
	StorageReadScanInitial = "scan_initial"
	// StorageReadScanResubscribed: the client reconnected and resubscribed; notifications may have been lost.
	StorageReadScanResubscribed = "scan_resubscribed"
	// StorageReadScanUnrecognized: a notification without a usable storage_ids/timestamp payload.
	StorageReadScanUnrecognized = "scan_unrecognized"
	// StorageReadScanConflict: a notification no newer than the one applied named a different ID set.
	StorageReadScanConflict = "scan_conflict"
	// StorageReadScanPeriodic: the bounded fallback for keys written without a notification.
	StorageReadScanPeriodic = "scan_periodic"
)

var storageRedisReads = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "unify_query", Name: "storage_redis_reads_total",
	Help: "storage configuration reads from Redis by how the keys were found: ids, a GET of the IDs the latest " +
		"storage notification or full read named; scan_*, a SCAN of the whole database, labelled by why the " +
		"IDs could not be used (unwatched, initial, resubscribed, unrecognized, conflict, periodic)",
}, []string{"read"})

// StorageRedisRead counts one storage configuration read; unknown labels are dropped.
func StorageRedisRead(read string) {
	switch read {
	case StorageReadByIDs, StorageReadScanUnwatched, StorageReadScanInitial, StorageReadScanResubscribed,
		StorageReadScanUnrecognized, StorageReadScanConflict, StorageReadScanPeriodic:
		storageRedisReads.WithLabelValues(read).Inc()
	}
}
