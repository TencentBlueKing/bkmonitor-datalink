// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
)

// placementGroups are the Query Groups of a publication only some workers may hold: Realtime, those carrying a
// realtime part, which need ownership.CapabilityRealtimeInput (016 B7 section 3); Split, those whose Plan is a piece
// of a split strategy detecting no-data, which need ownership.CapabilityCrossPieceNoData (016 B9 6.2); Piece, the
// pieces of a realtime one split by series hash, which need ownership.CapabilitySeriesHashPieces (016 B9 section 5);
// Salt, the pieces of a realtime one split by salt, which need ownership.CapabilitySaltPieces (016 section 4).
//
// Plans is each realtime Query Group's Plans, by strategy and piece, which the Leader reads the pieces of a re-split
// off (pieceSources).
type placementGroups struct {
	Realtime map[execution.QueryGroupIdentity]struct{}
	Split    map[execution.QueryGroupIdentity]struct{}
	Piece    map[execution.QueryGroupIdentity]struct{}
	Salt     map[execution.QueryGroupIdentity]struct{}
	Plans    map[execution.QueryGroupIdentity][]execution.PlanKey
}

// realtimePlacement is which workers a Query Group a capability decides may be placed on (placementGroups): a
// realtime one only on those declaring ownership.CapabilityRealtimeInput (016 B7 section 3), a piece of a split
// strategy detecting no-data only on those declaring ownership.CapabilityCrossPieceNoData (016 B9 6.2), a piece of a
// realtime one split by series hash only on those declaring ownership.CapabilitySeriesHashPieces, which take their
// piece's series alone (016 B9 section 5), and a piece of a realtime one split by salt only on those declaring
// ownership.CapabilitySaltPieces, which read their piece's partitions and claim its rows by their salt (016 section 4):
// the Leader splits by salt only with every ready worker declaring it, and one without it that joins meanwhile holds
// none of the pieces until the split is left. A worker
// without the realtime input refuses its object by name, and on the round it joins the Catalog still has realtime
// Query Groups - the source round read the capability gate on the ready set before it, and compiles the items polled
// again only on its next round - so the Leader keeps them off it meanwhile. A worker without the cross-piece judgment
// skips such a Plan's no-data by name; the set follows the publication, so a piece whose strategy turns no-data on
// moves off it at the next placement. The router asks it for every placement, the check of a Query Group's holder and
// every rebalance destination; any other Query Group is placed as before.
type realtimePlacement struct {
	// groups are the publication's Query Groups a capability decides, read each Leader round; nil before the first
	// read, when every worker is eligible.
	groups atomic.Pointer[placementGroups]
}

// replace takes the Query Groups a Leader round read.
func (placement *realtimePlacement) replace(groups placementGroups) {
	placement.groups.Store(&groups)
}

// Eligible is whether worker may hold queryGroup.
func (placement *realtimePlacement) Eligible(queryGroup execution.QueryGroupIdentity, worker ownership.WorkerRegistration, _ time.Time) bool {
	if placement == nil {
		return true
	}
	return placement.Missing(queryGroup, worker) == ""
}

// Missing is the capability worker lacks for queryGroup, the first of realtime input, judging absence across pieces
// and taking a piece's series alone it needs and the worker does not declare; empty when it lacks none, or before the
// first read (scheduler.CapabilityExplainer): a Query Group every ready worker lacks one for is held for it, counted
// apart from the unplaceable (016 B9 section 11, 3e).
func (placement *realtimePlacement) Missing(queryGroup execution.QueryGroupIdentity, worker ownership.WorkerRegistration) string {
	if placement == nil {
		return ""
	}
	groups := placement.groups.Load()
	if groups == nil {
		return ""
	}
	if _, realtime := groups.Realtime[queryGroup]; realtime && !worker.Declares(ownership.CapabilityRealtimeInput) {
		return ownership.CapabilityRealtimeInput
	}
	if _, split := groups.Split[queryGroup]; split && !worker.Declares(ownership.CapabilityCrossPieceNoData) {
		return ownership.CapabilityCrossPieceNoData
	}
	if _, piece := groups.Piece[queryGroup]; piece && !worker.Declares(ownership.CapabilitySeriesHashPieces) {
		return ownership.CapabilitySeriesHashPieces
	}
	if _, salt := groups.Salt[queryGroup]; salt && !worker.Declares(ownership.CapabilitySaltPieces) {
		return ownership.CapabilitySaltPieces
	}
	return ""
}

// currentRealtimeGroups reads the Query Groups of the current publication a capability decides (placementGroups),
// from the content the content scopes are read from.
func currentRealtimeGroups(source contentScopeSource) func(context.Context) (placementGroups, error) {
	return func(ctx context.Context) (placementGroups, error) {
		if source == nil {
			return placementGroups{}, errors.New("phase-two realtime placement: catalog repository is required")
		}
		state, err := source.LoadActivationHead(ctx)
		if err != nil {
			return placementGroups{}, fmt.Errorf("phase-two realtime placement: read activation: %w", err)
		}
		published, err := source.LoadPublishedContent(ctx, state.Current)
		if err != nil {
			return placementGroups{}, fmt.Errorf("phase-two realtime placement: read published content %s: %w", state.Current.SnapshotRevision, err)
		}
		groups := placementGroups{Realtime: make(map[execution.QueryGroupIdentity]struct{}),
			Split: make(map[execution.QueryGroupIdentity]struct{}), Piece: make(map[execution.QueryGroupIdentity]struct{}),
			Salt:  make(map[execution.QueryGroupIdentity]struct{}),
			Plans: make(map[execution.QueryGroupIdentity][]execution.PlanKey)}
		for identity, entry := range published.Groups {
			if entry.Realtime {
				groups.Realtime[identity] = struct{}{}
				groups.Plans[identity] = append([]execution.PlanKey(nil), entry.Plans...)
			}
			if entry.Split {
				groups.Split[identity] = struct{}{}
			}
			if entry.Piece {
				groups.Piece[identity] = struct{}{}
			}
			if entry.SaltTable != "" {
				groups.Salt[identity] = struct{}{}
			}
		}
		return groups, nil
	}
}

// forOutput qualifies only a reported series-hash piece. The ready set
// published to readers continues to describe the registrations as read.
func (p *realtimePlacement) forOutput(workers []ownership.WorkerRegistration, at time.Time) []ownership.WorkerRegistration {
	var groups *placementGroups
	if p != nil {
		groups = p.groups.Load()
	}
	var copyOf []ownership.WorkerRegistration
	for i, w := range workers {
		copied := false
		for format, path := range w.Output {
			if path.RetryGroup == "" && len(path.FailedGroups) == 0 {
				continue
			}
			if copyOf == nil {
				copyOf = append([]ownership.WorkerRegistration(nil), workers...)
			}
			if !copied {
				copyOf[i].Output = maps.Clone(w.Output)
				copied = true
			}
			path.FailedGroups = maps.Clone(path.FailedGroups)
			maps.DeleteFunc(path.FailedGroups, func(group string, _ ownership.OutputFailure) bool {
				if groups == nil {
					return true
				}
				_, ok := groups.Piece[execution.QueryGroupIdentity(group)]
				return !ok
			})
			// A group retired or re-keyed since the failure cannot
			// demonstrate recovery. Release its hold after cooldown.
			if groups != nil && path.FailedAt < at.Unix()-ownership.OutputReturnSeconds {
				if _, ok := groups.Piece[execution.QueryGroupIdentity(path.RetryGroup)]; !ok {
					path.RetryGroup = ""
				}
			}
			copyOf[i].Output[format] = path
		}
	}
	if copyOf != nil {
		return copyOf
	}
	return workers
}
