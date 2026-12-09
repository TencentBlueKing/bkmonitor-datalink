// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"

// RealtimeRouteSwitches is how many REAL_TIME items a publication moved between the two ways an item is read - from
// its table's topic in process, or polled - against the last publication this reconciler made in its term, by
// item (strategy, item and query_md5; 016 B7 section 5). An item that is new, gone, or edited into another
// query_md5 is no switch. Baseline is a term's first publication, which has none to compare with: it counts
// nothing. Realtime and Polled are the publication's REAL_TIME items by the way each is read.
type RealtimeRouteSwitches struct {
	ToRealtime int
	ToPolled   int
	Baseline   bool
	Realtime   int
	Polled     int
}

// The directions a REAL_TIME item switches in, closed (RealtimeRouteDirections).
const (
	RealtimeRouteToRealtime = "to_realtime"
	RealtimeRouteToPolled   = "to_polled"
)

// RealtimeRouteDirections is the closed set of the directions a switch is counted by.
func RealtimeRouteDirections() []string {
	return []string{RealtimeRouteToRealtime, RealtimeRouteToPolled}
}

// switchRealtimeRoutes counts catalog's routes against the last publication's and keeps them for the next: a
// publication that succeeded, the only kind it is called for.
func (reconciler *SourceReconciler) switchRealtimeRoutes(catalog Catalog) RealtimeRouteSwitches {
	previous := reconciler.realtimeRoutes
	reconciler.realtimeRoutes = make(map[contract.RealtimeItemKey]bool, len(catalog.realtimeRoutes))
	var switches RealtimeRouteSwitches
	for item, realtime := range catalog.realtimeRoutes {
		reconciler.realtimeRoutes[item] = realtime
		if realtime {
			switches.Realtime++
		} else {
			switches.Polled++
		}
	}
	if previous == nil {
		switches.Baseline = true
		return switches
	}
	for item, realtime := range catalog.realtimeRoutes {
		was, listed := previous[item]
		switch {
		case !listed || was == realtime:
		case realtime:
			switches.ToRealtime++
		default:
			switches.ToPolled++
		}
	}
	return switches
}
