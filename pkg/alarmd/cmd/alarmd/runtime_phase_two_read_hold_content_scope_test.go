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
	"strconv"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/lookback"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/readhold"
)

// A read hold write declares the content of the Segment its Slot is frozen in, as the Slot's begin and every other
// write of it do, not the content the lease was last confirmed under: a cutover's first Slot writes on the content the
// record is moving or has moved it to, the change still pending or already promoted. Declared from the lease, a write
// after a promotion the lease was not yet confirmed past named the content the group had left, and the store refused
// it as moved. Content that is neither the record's nor pending is still refused as moved.
func TestAReadHoldWriteDeclaresTheContentOfTheSegmentItFreezes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		promote func(digest string) map[string]any
		refused bool
	}{
		{"pending", nil, false},
		{"promoted", func(digest string) map[string]any { return map[string]any{"content_scope": digest} }, false},
		{"elsewhere", func(string) map[string]any { return map[string]any{"content_scope": "scope-elsewhere"} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f, old, next, link := delayEdited(t)
			holds := f.bundle.dependencies.ReadHolds
			schedule, at := closedPredecessor(t, f, old, next, link, 300_000)
			if schedule.Segment.End != nil || schedule.Segment.ObjectDigest == "" {
				t.Fatalf("next's Segment %+v, want it open and naming its content", schedule.Segment)
			}
			digest := string(schedule.Segment.ObjectDigest)
			key := f.production.dependencies.Store.(*ownership.RedisStore).AssignmentKey(next)
			session := holds.groups[next].session
			// The lease confirmed under the content the group is leaving, the Segment's content pending.
			confirmUnderContentLeft(t, f, key, digest, session)
			if tc.promote != nil {
				if err := f.redisClient.HSet(ctx, key, tc.promote(digest)).Err(); err != nil {
					t.Fatal(err)
				}
				if err := f.redisClient.HDel(ctx, key, "pending_content_scope", "effective_at_ms").Err(); err != nil {
					t.Fatal(err)
				}
			}
			lease, _ := session.Current()

			_, err := holds.SlotReadHold(ctx, schedule, at, lease.Fence)

			if moved := errors.Is(err, ownership.ErrContentScopeMoved); moved != tc.refused || (!tc.refused && err != nil) {
				t.Fatalf("the seed's write: %v, want refused as moved %t", err, tc.refused)
			}
			if !tc.refused {
				if plan := seededFrom(t, f, next); plan.PreviousHoldUnknown || plan.PreviousHoldMillis != 300_000 {
					t.Fatalf("seeded %+v, want the predecessor's 300000 ms written", plan)
				}
			}
		})
	}
}

// confirmUnderContentLeft leaves session's lease confirmed under scope-left,
// its record's content on the way to digest. The bundle's own rounds write the
// record too, and one between this write and the confirmation puts it on
// digest already: it is written again. A confirmation at the instant of the
// last one, a round's or this one's, confirms nothing (Session.confirm): each
// is made a moment on.
func confirmUnderContentLeft(t *testing.T, f *cutoverStallFixture, key, digest string, session *ownership.Session) {
	t.Helper()
	ctx := context.Background()
	testwait.Until(t, "the lease is alive and confirmed under the content being left", func() bool {
		if err := f.redisClient.HSet(ctx, key, "content_scope", "scope-left", "pending_content_scope", digest,
			"effective_at_ms", strconv.FormatInt(f.now().Add(time.Hour).UnixMilli(), 10)).Err(); err != nil {
			t.Fatal(err)
		}
		f.clock.Add(1)
		if err := session.Confirm(ctx, f.now()); err != nil {
			t.Fatal(err)
		}
		lease, _ := session.Current()
		return lease.ContentScope == "scope-left" && session.Alive(f.now())
	})
}

// promotedPastTheLease seeds next's first Slot, then leaves its lease confirmed under the content the group is leaving
// while the record promotes the Segment's content: the state a cutover's first writes meet before the next
// confirmation. It returns next's Segment, its first Slot and the lease.
func promotedPastTheLease(t *testing.T) (*cutoverStallFixture, execution.QueryGroupIdentity, execution.FrozenQueryGroupSchedule,
	execution.EvaluationTime, ownership.Lease) {
	t.Helper()
	ctx := context.Background()
	f, old, next, link := delayEdited(t)
	holds := f.bundle.dependencies.ReadHolds
	schedule, at := closedPredecessor(t, f, old, next, link, 300_000)
	session := holds.groups[next].session
	lease, _ := session.Current()
	if _, err := holds.SlotReadHold(ctx, schedule, at, lease.Fence); err != nil {
		t.Fatalf("the seed: %v", err)
	}
	digest := string(schedule.Segment.ObjectDigest)
	key := f.production.dependencies.Store.(*ownership.RedisStore).AssignmentKey(next)
	confirmUnderContentLeft(t, f, key, digest, session)
	if err := f.redisClient.HSet(ctx, key, "content_scope", digest).Err(); err != nil {
		t.Fatal(err)
	}
	if err := f.redisClient.HDel(ctx, key, "pending_content_scope", "effective_at_ms").Err(); err != nil {
		t.Fatal(err)
	}
	lease, _ = session.Current()
	if lease.ContentScope != "scope-left" || !session.Alive(f.now()) {
		t.Fatalf("the lease %+v, want it alive under the content left, the record promoted past it", lease)
	}
	return f, next, schedule, at, lease
}

// storedHoldRecord is next's read hold record as Redis holds it.
func storedHoldRecord(t *testing.T, f *cutoverStallFixture, next execution.QueryGroupIdentity) readhold.Record {
	t.Helper()
	raw, err := f.redisClient.Get(context.Background(), holdRecordKey(f, next)).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	record, err := readhold.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

// Closing a Segment writes as the Segment's Slots write: a closed Segment declares no content, so a close after a
// promotion the lease was not confirmed past is not refused as moved. Declared from the lease, it named the content
// the group left, and a cutover's close of its previous Segment (PrepareSchedule) lost the round.
func TestClosingASegmentAfterAPromotionTheLeaseWasNotConfirmedPastIsNotRefused(t *testing.T) {
	ctx := context.Background()
	f, next, schedule, at, lease := promotedPastTheLease(t)
	closed := schedule
	end := at + 60
	closed.Segment.End = &end

	if err := f.bundle.dependencies.ReadHolds.controller.CloseSchedule(ctx, closed, lease.Fence); err != nil {
		t.Fatalf("the close: %v, want it written", err)
	}

	if record := storedHoldRecord(t, f, next); !record.Closed {
		t.Fatalf("stored %+v, want the Segment closed", record)
	}
}

// A Slot's read hold evidence writes as the Slot did, declaring its Segment's content: learned after a promotion the
// lease was not confirmed past, it is not refused as moved and the group learns it. Declared from the lease, the
// finding was dropped - the group learned nothing from that Slot. The evidence goes in by the wiring a replica's
// lookback uses (bindLookback).
func TestReadHoldEvidenceAfterAPromotionTheLeaseWasNotConfirmedPastIsNotRefused(t *testing.T) {
	f, next, schedule, at, _ := promotedPastTheLease(t)
	holds := f.bundle.dependencies.ReadHolds
	var options lookback.Options
	holds.bindLookback(&options)
	contract := execution.FrozenExecutionContractRef{Slot: execution.SlotIdentity{QueryGroup: next, EvaluationTime: at},
		SnapshotRevision: "snapshot", QueryRevision: schedule.Segment.QueryRevision, ScheduleRevision: schedule.Segment.ScheduleRevision,
		ScheduleSegmentStart: schedule.Segment.Start, DuePlanSetDigest: "due"}
	before := storedHoldRecord(t, f, next)

	options.OnWholeWindowReadEarly(lookback.ReadHoldEvidence{Contract: contract, ArrivalAge: 180 * time.Second,
		Rung: "rung", Buckets: []int64{int64(at)}})

	if after := storedHoldRecord(t, f, next); after.LastEarlyMillis == before.LastEarlyMillis {
		t.Fatalf("stored %+v after the evidence, want it written (last early read moved from %d)", after, before.LastEarlyMillis)
	}
}
