// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package ownership

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A content change pending under a holder that stays does not cap a Slot of a
// closed Segment, which declares no content. A move does, whatever the holder
// declares and whether or not the content changes with it: a Kafka write is
// held back by the holder's deadline alone, so past the move's effective time
// the outgoing holder writes nothing, and the new one is let in only then.
func TestAHolderMovedAwayWritesNothingPastTheMoveWhateverItDeclares(t *testing.T) {
	const ttl = 10 * time.Second
	for _, declared := range []string{"", "view-a", "view-b"} {
		t.Run("declares "+declared, func(t *testing.T) {
			ctx := context.Background()
			store := newIntegrationStore(t)
			if err := store.ConfigureLeaseTTL(ttl); err != nil {
				t.Fatal(err)
			}
			authority, err := store.AcquireControlLeader(ctx, "control-1", time.Now(), 10*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			record := publishScope(t, store, authority, 0, "worker-1", "view-a", time.Now())
			worker, err := store.AcquireWorkerSession(ctx, "worker-1", time.Now(), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			next, err := store.AcquireWorkerSession(ctx, "worker-2", time.Now(), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			holder := &heldWorkerSession{}
			holder.set(worker, true)
			session, err := OpenSessionUnder(ctx, store, "query-group-1", holder.current, time.Now(), time.Minute)
			if err != nil {
				t.Fatal(err)
			}

			// The content changes, the holder stays: a Slot that declares none is
			// confirmed for its whole TTL, past the change.
			record = publishScope(t, store, authority, record.RecordRevision, "worker-1", "view-b", time.Now())
			if err := store.client.HSet(ctx, store.assignmentKey("query-group-1"), "effective_at_ms",
				serverNow(t, store).Add(2*time.Second).UnixMilli()).Err(); err != nil {
				t.Fatal(err)
			}
			session.NoteContentScope("")
			if err := session.Confirm(ctx, time.Now()); err != nil {
				t.Fatal(err)
			}
			uncapped := session.Deadline()
			if uncapped.Before(time.Now().Add(ttl - time.Second)) {
				t.Fatalf("Deadline() %s from now, want the TTL %s past the change two seconds on", time.Until(uncapped), ttl)
			}

			// Then the group moves, the content still pending.
			session.NoteContentScope(declared)
			moved, err := store.PublishAssignment(ctx, authority, AssignmentDecision{QueryGroup: "query-group-1",
				DesiredWorkerID: "worker-2", HolderWorkerID: "worker-1", ContentScope: "view-b",
				ExpectedRecordRevision: record.RecordRevision, PlacementReason: PlacementRebalance, DecidedAt: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			if moved.EffectiveAt.Before(uncapped) {
				t.Fatalf("the move takes effect at %v, before the horizon %v the holder was confirmed to", moved.EffectiveAt, uncapped)
			}
			if _, err := store.AcquireUnder(ctx, "query-group-1", next, time.Now(), time.Minute); !errors.Is(err, ErrLeaseBusy) {
				t.Fatalf("worker-2 before the move takes effect = %v, want ErrLeaseBusy", err)
			}

			// Two seconds before it takes effect a confirmation stops there.
			effective := serverNow(t, store).Add(2 * time.Second)
			key := store.assignmentKey("query-group-1")
			if err := store.client.HSet(ctx, key, "effective_at_ms", effective.UnixMilli()).Err(); err != nil {
				t.Fatal(err)
			}
			if err := session.Confirm(ctx, time.Now()); err != nil {
				t.Fatalf("Confirm() inside the grace = %v, want it valid", err)
			}
			if deadline := session.Deadline(); deadline.After(effective.Add(100 * time.Millisecond)) {
				t.Fatalf("Deadline() = %v, past the move's effective time %v", deadline, effective)
			}

			// Past it nothing is written, asked to be confirmed on or not, and
			// the new holder is let in.
			if err := store.client.HSet(ctx, key, "effective_at_ms", serverNow(t, store).Add(-time.Millisecond).UnixMilli()).Err(); err != nil {
				t.Fatal(err)
			}
			past := func() time.Time { return effective.Add(200 * time.Millisecond) }
			short := execution.HoldLease(ctx, session, past, 0)
			if short == nil || short.Cause != execution.LeaseShortRefused || !errors.Is(short.Err, ErrNotDesired) {
				t.Fatalf("a write past the move = %v, want it held back, the confirmation refused as not desired", short)
			}
			if _, err := store.AcquireUnder(ctx, "query-group-1", next, time.Now(), time.Minute); err != nil {
				t.Fatalf("worker-2 past the move = %v, want the lease", err)
			}
		})
	}
}
