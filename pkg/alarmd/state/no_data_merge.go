// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// noDataMergePage is how many fields a merge reads, writes or removes at a time.
const noDataMergePage = 1000

// NoDataMergeBackend is a hash backend a piece's sources' no-data memories can be merged on (016 B9 6.1, item 3, point
// 14): a staged record's fields removed and the record sealed in place - its marker gone, its header written - only
// while its marker stands; plain field removal; and a ranked index of members.
type NoDataMergeBackend interface {
	NoDataHashBackend
	RemoveStagedFields(ctx context.Context, key, markerField string, marker []byte, fields []string) (HashDeltaOutcome, error)
	SealStagedInPlace(ctx context.Context, seal HashStageSeal) (HashDeltaOutcome, error)
	RemoveHashFields(ctx context.Context, key string, fields []string) error
	HashLength(ctx context.Context, key string) (int64, error)
	RankAdd(ctx context.Context, key string, members []RankedMember, ttl time.Duration) error
	RankRange(ctx context.Context, key string, start, stop int64) ([]string, error)
	RankTrim(ctx context.Context, key string, count int64) (int64, error)
	// RemoveKeys removes small keys whole, DEL: never a key of many fields, which DEL frees at once.
	RemoveKeys(ctx context.Context, keys []string) error
}

// HashStageSeal seals the staged record at Key in place: while MarkerField holds Marker, the marker goes, HeaderField
// takes Header and the key TTL.
type HashStageSeal struct {
	Key         string
	MarkerField string
	Marker      []byte
	HeaderField string
	Header      []byte
	TTL         time.Duration
}

// RankedMember is one member of a ranked index and its score.
type RankedMember struct {
	Member string
	Score  float64
}

// MergeNoDataSources merges a piece's several sources' no-data memories into one record (execution.NoDataMergeRequest).
// The record is staged under its own key behind the merge's marker and has no header until sealed, so a reader finds
// a whole merge or none. Each group is written with its LastSeen as its source's record reads it: compact only where
// that is the merged PresentAsOf, which a reader resolves compact groups against. Where the sources hold more groups
// than the record keeps, a ranked index beside it orders them as they are written - a group written again takes its
// new score, so the order does not hang on the order of the merge - and those past the limit are removed, the index
// with them.
func (store *ExecutionStore) MergeNoDataSources(ctx context.Context, request execution.NoDataMergeRequest) (execution.NoDataMergeResult, error) {
	unavailable := execution.NoDataMergeResult{Status: execution.NoDataMergeUnavailable}
	if request.Merge == nil || len(request.Marker) == 0 {
		return execution.NoDataMergeResult{}, errors.New("state: a no-data merge needs its rule and a marker of its own")
	}
	target, err := store.options.Router.Route(request.Target.Plan.TenantID, request.Target.Plan.StrategyID)
	if err != nil {
		return execution.NoDataMergeResult{}, err
	}
	// Probed at open (CapabilityNoDataMerge); kept here as the guard.
	backend, ok := target.Backend.(NoDataMergeBackend)
	if !ok {
		return unavailable, nil
	}
	key, err := PlanNoDataHashKeyV2(store.options.Prefix, request.Target)
	if err != nil {
		return execution.NoDataMergeResult{}, err
	}
	merge := &noDataMerge{backend: backend, request: request, key: key, rankKey: key + noDataMergeRankSuffix,
		ttl: noDataStageTTL(ctx, store.options.Now()), limit: request.Limit}
	if merge.limit <= 0 {
		// The bound the record's write is held to (applyNoData): a merge keeping more would hand the round a memory
		// its write refuses.
		merge.limit = store.options.MaxNoDataGroups
	}
	sourceKeys := make([]string, len(request.Sources))
	for index, source := range request.Sources {
		if sourceKeys[index], err = PlanNoDataHashKeyV2(store.options.Prefix, source.Identity); err != nil {
			return execution.NoDataMergeResult{}, err
		}
	}
	if merge.limit > 0 {
		total := int64(len(request.Judged))
		for _, sourceKey := range sourceKeys {
			length, err := backend.HashLength(ctx, sourceKey)
			if err != nil {
				return unavailable, nil
			}
			total += length
		}
		merge.ranked = total > int64(merge.limit)
	}
	if status := merge.write(ctx, nil, true); status != "" {
		return execution.NoDataMergeResult{Status: status}, nil
	}
	for index, source := range request.Sources {
		for cursor := uint64(0); ; {
			fields, next, err := backend.ScanHashPage(ctx, sourceKeys[index], cursor, noDataMergePage)
			if err != nil {
				return unavailable, nil
			}
			groups := make([]execution.NoDataGroupMemory, 0, len(fields))
			for _, field := range fields {
				if !strings.HasPrefix(field.Name, noDataGroupPrefix) {
					continue
				}
				group, ok := decodeNoDataGroupField(field.Name, field.Value, source.PresentAsOf)
				if !ok {
					return execution.NoDataMergeResult{Status: execution.NoDataMergeUnreadable}, nil
				}
				groups = append(groups, group)
			}
			if status := merge.page(ctx, groups); status != "" {
				return execution.NoDataMergeResult{Status: status}, nil
			}
			if next == 0 {
				break
			}
			cursor = next
		}
	}
	// The groups piece 0 took over go last, over what every source merged into: the start of an absence across
	// pieces, where a piece's own only marks it listed there.
	taken := make([]string, 0, len(request.Judged))
	for group := range request.Judged {
		taken = append(taken, group)
	}
	sort.Strings(taken)
	for start := 0; start < len(taken); start += noDataMergePage {
		if status := merge.takenOver(ctx, taken[start:min(start+noDataMergePage, len(taken))]); status != "" {
			return execution.NoDataMergeResult{Status: status}, nil
		}
	}
	dropped, status := merge.truncate(ctx)
	if status != "" {
		return execution.NoDataMergeResult{Status: status}, nil
	}
	if status := merge.seal(ctx); status != "" {
		return execution.NoDataMergeResult{Status: status}, nil
	}
	length, err := backend.HashLength(ctx, key)
	if err != nil {
		return unavailable, nil
	}
	return execution.NoDataMergeResult{Status: execution.NoDataMerged, Groups: int(length) - 1, Dropped: dropped}, nil
}

// noDataMerge is one merge under way.
type noDataMerge struct {
	backend NoDataMergeBackend
	request execution.NoDataMergeRequest
	key     string
	rankKey string
	ttl     time.Duration
	ranked  bool
	limit   int
}

// write writes fields into the staged record behind the merge's marker, the first write starting the record over.
func (merge *noDataMerge) write(ctx context.Context, fields []HashField, first bool) execution.NoDataMergeStatus {
	outcome, err := merge.backend.StageHashSegment(ctx, HashStageSegment{Key: merge.key, MarkerField: noDataStageMarkerField,
		Marker: merge.request.Marker, First: first, Set: fields, TTL: merge.ttl})
	switch {
	case err != nil:
		return execution.NoDataMergeUnavailable
	case outcome.Status == HashStageLost:
		return execution.NoDataMergeLost
	case outcome.Status != HashDeltaApplied:
		return execution.NoDataMergeUnavailable
	}
	return ""
}

// held reads what the record holds of groups, by key; a group it does not hold is not in the map.
func (merge *noDataMerge) held(ctx context.Context, groups []string) (map[string]execution.NoDataGroupMemory, execution.NoDataMergeStatus) {
	names := make([]string, len(groups))
	for index, group := range groups {
		names[index] = noDataGroupPrefix + group
	}
	values, err := merge.backend.ReadHashFields(ctx, merge.key, names)
	if err != nil || len(values) != len(names) {
		return nil, execution.NoDataMergeUnavailable
	}
	held := make(map[string]execution.NoDataGroupMemory, len(groups))
	for index, value := range values {
		if value == nil {
			continue
		}
		group, ok := decodeNoDataGroupField(names[index], value, merge.request.PresentAsOf)
		if !ok {
			return nil, execution.NoDataMergeUnreadable
		}
		held[groups[index]] = group
	}
	return held, ""
}

// page merges one source page's groups into the record.
func (merge *noDataMerge) page(ctx context.Context, groups []execution.NoDataGroupMemory) execution.NoDataMergeStatus {
	if len(groups) == 0 {
		return ""
	}
	keys := make([]string, len(groups))
	for index, group := range groups {
		keys[index] = group.GroupKey
	}
	held, status := merge.held(ctx, keys)
	if status != "" {
		return status
	}
	merged := make([]execution.NoDataGroupMemory, 0, len(groups))
	for _, group := range groups {
		entries := []execution.NoDataGroupMemory{group}
		if prior, found := held[group.GroupKey]; found {
			entries = []execution.NoDataGroupMemory{prior, group}
		}
		one := merge.request.Merge(entries, nil)
		held[group.GroupKey] = one
		merged = append(merged, one)
	}
	return merge.put(ctx, merged)
}

// takenOver merges piece 0's taken-over groups into the record: over a group absent in it, piece 0's start and
// suppression; a group none of the sources holds, as piece 0 holds it.
func (merge *noDataMerge) takenOver(ctx context.Context, groups []string) execution.NoDataMergeStatus {
	held, status := merge.held(ctx, groups)
	if status != "" {
		return status
	}
	merged := make([]execution.NoDataGroupMemory, 0, len(groups))
	for _, group := range groups {
		judged := merge.request.Judged[group]
		prior, found := held[group]
		if !found {
			merged = append(merged, execution.NoDataGroupMemory{GroupKey: group, LastSeen: judged.LastSeen,
				FirstAbsent: judged.FirstAbsent, SuppressedAt: judged.SuppressedAt})
			continue
		}
		merged = append(merged, merge.request.Merge([]execution.NoDataGroupMemory{prior}, &judged))
	}
	return merge.put(ctx, merged)
}

// put writes merged groups, and their ranks where the record is ranked.
func (merge *noDataMerge) put(ctx context.Context, groups []execution.NoDataGroupMemory) execution.NoDataMergeStatus {
	fields := make([]HashField, 0, len(groups))
	members := make([]RankedMember, 0, len(groups))
	for _, group := range groups {
		value, err := encodeMergedNoDataGroup(group, merge.request.PresentAsOf)
		if err != nil {
			return execution.NoDataMergeUnreadable
		}
		fields = append(fields, HashField{Name: noDataGroupPrefix + group.GroupKey, Value: value})
		if merge.ranked {
			_, taken := merge.request.Judged[group.GroupKey]
			members = append(members, RankedMember{Member: group.GroupKey, Score: noDataMergeRank(group, taken)})
		}
	}
	if status := merge.write(ctx, fields, false); status != "" {
		return status
	}
	if merge.ranked {
		if err := merge.backend.RankAdd(ctx, merge.rankKey, members, merge.ttl); err != nil {
			return execution.NoDataMergeUnavailable
		}
	}
	return ""
}

// truncate removes the groups ranked past the record's limit, behind the merge's marker, and then the index.
func (merge *noDataMerge) truncate(ctx context.Context) (int, execution.NoDataMergeStatus) {
	if !merge.ranked {
		return 0, ""
	}
	dropped := 0
	for start := int64(merge.limit); ; start += noDataMergePage {
		members, err := merge.backend.RankRange(ctx, merge.rankKey, start, start+noDataMergePage-1)
		if err != nil {
			return 0, execution.NoDataMergeUnavailable
		}
		if len(members) == 0 {
			break
		}
		names := make([]string, len(members))
		for index, member := range members {
			names[index] = noDataGroupPrefix + member
		}
		outcome, err := merge.backend.RemoveStagedFields(ctx, merge.key, noDataStageMarkerField, merge.request.Marker, names)
		switch {
		case err != nil:
			return 0, execution.NoDataMergeUnavailable
		case outcome.Status == HashStageLost:
			return 0, execution.NoDataMergeLost
		}
		dropped += len(members)
	}
	if err := clearRank(ctx, merge.backend, merge.rankKey); err != nil {
		return 0, execution.NoDataMergeUnavailable
	}
	return dropped, ""
}

// seal writes the record's header behind the merge's marker, and the marker goes.
func (merge *noDataMerge) seal(ctx context.Context) execution.NoDataMergeStatus {
	request := merge.request
	digest := sha256.New()
	for _, source := range request.Sources {
		digest.Write([]byte(source.Identity.Shard.MatcherDigest + "\x00" + strconv.FormatUint(source.MarkerRevision, 10) + "\x00" +
			string(source.PersistedMutationDigest) + "\x00"))
	}
	digest.Write([]byte(strconv.Itoa(len(request.Judged)) + "\x00" + strconv.Itoa(request.Limit)))
	header, err := json.Marshal(noDataHashHeader{
		Schema: executionNoDataSchema, Version: execution.WrittenNoDataMemorySchema, Identity: request.Target,
		MarkerRevision: 1, ApplyVersion: request.ApplyVersion,
		MemoryDigest:     execution.MutationDigest(hex.EncodeToString(digest.Sum(nil))),
		ScheduleRevision: request.ScheduleRevision, RosterVersion: request.RosterVersion, PresentAsOf: request.PresentAsOf,
		TrackingExhaustedAt: request.TrackingExhaustedAt,
	})
	if err != nil {
		return execution.NoDataMergeUnreadable
	}
	outcome, err := merge.backend.SealStagedInPlace(ctx, HashStageSeal{Key: merge.key, MarkerField: noDataStageMarkerField,
		Marker: request.Marker, HeaderField: noDataHeaderField, Header: header, TTL: merge.ttl})
	switch {
	case err != nil:
		return execution.NoDataMergeUnavailable
	case outcome.Status == HashStageLost:
		return execution.NoDataMergeLost
	case outcome.Status != HashDeltaApplied:
		return execution.NoDataMergeUnavailable
	}
	return ""
}

// noDataMergeRank is a merged group's score in the ranked index, lower ranked first: taken over, then absent, then
// present, each latest seen first. LastSeen is in seconds, under 2^32, so the score is an integer well within a
// double's 2^53; the index orders groups of one score by key.
func noDataMergeRank(group execution.NoDataGroupMemory, takenOver bool) float64 {
	class := int64(2)
	switch {
	case group.FirstAbsent != 0 && takenOver:
		class = 0
	case group.FirstAbsent != 0:
		class = 1
	}
	return float64(class<<32 + (1<<32 - 1 - group.LastSeen))
}

// encodeMergedNoDataGroup is a merged group's stored value: compact only where its LastSeen is the merged record's
// PresentAsOf, which a reader resolves a compact group against; written out otherwise, or a group a source last saw
// earlier would read as seen as late as the latest source.
func encodeMergedNoDataGroup(group execution.NoDataGroupMemory, presentAsOf int64) ([]byte, error) {
	if group.FirstAbsent == 0 && group.SuppressedAt == 0 && group.LastSeen == presentAsOf {
		return []byte(noDataPresentValue), nil
	}
	return json.Marshal(noDataGroupAbsenceValue{LastSeen: group.LastSeen, FirstAbsent: group.FirstAbsent,
		SuppressedAt: group.SuppressedAt})
}

// clearRank removes a ranked index a page at a time.
func clearRank(ctx context.Context, backend NoDataMergeBackend, key string) error {
	for {
		removed, err := backend.RankTrim(ctx, key, noDataMergePage)
		if err != nil {
			return err
		}
		if removed == 0 {
			return nil
		}
	}
}

// ClearNoDataMerge removes the record merged under identity, and its ranked index, a page at a time: a large key
// left to expire is freed in one go, at a moment no one chose.
func (store *ExecutionStore) ClearNoDataMerge(ctx context.Context, identity execution.PlanNoDataIdentity) error {
	target, err := store.options.Router.Route(identity.Plan.TenantID, identity.Plan.StrategyID)
	if err != nil {
		return err
	}
	backend, ok := target.Backend.(NoDataMergeBackend)
	if !ok {
		return nil
	}
	key, err := PlanNoDataHashKeyV2(store.options.Prefix, identity)
	if err != nil {
		return err
	}
	if err := clearHashInPages(ctx, backend, key, noDataMergePage); err != nil {
		return err
	}
	return clearRank(ctx, backend, key+noDataMergeRankSuffix)
}

// clearHashInPages removes every field of a hash a page at a time, HSCAN then HDEL, count fields a command: emptied,
// the key goes. One DEL of a hundred thousand fields frees them all at once, holding Redis for tens of milliseconds.
func clearHashInPages(ctx context.Context, backend NoDataMergeBackend, key string, count int64) error {
	for cursor := uint64(0); ; {
		fields, next, err := backend.ScanHashPage(ctx, key, cursor, count)
		if err != nil {
			return err
		}
		names := make([]string, len(fields))
		for index, field := range fields {
			names[index] = field.Name
		}
		if len(names) > 0 {
			if err := backend.RemoveHashFields(ctx, key, names); err != nil {
				return err
			}
		}
		if next == 0 {
			return nil
		}
		cursor = next
	}
}

// noDataMergeRankSuffix names a merged record's ranked index beside it.
const noDataMergeRankSuffix = ":rank"
