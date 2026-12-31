// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package ownership

import (
	"context"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A lease confirmed for a Slot of a closed Segment, which declares no
// content, runs its whole TTL past a pending change. The next Slot, on the
// content that change replaces, does not have that: from its declaration the
// lease ends at the change, and past it a write is held back though the
// earlier confirmation has not run out. One on the pending content keeps it.
func TestASlotOnContentAboutToBeReplacedDoesNotInheritAnUncappedLease(t *testing.T) {
	const ttl = 10 * time.Second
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
	holder := &heldWorkerSession{}
	holder.set(worker, true)
	session, err := OpenSessionUnder(ctx, store, "query-group-1", holder.current, time.Now(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	publishScope(t, store, authority, record.RecordRevision, "worker-1", "view-b", time.Now())
	effective := time.Now().Add(2 * time.Second)
	if err := store.client.HSet(ctx, store.assignmentKey("query-group-1"), "effective_at_ms",
		serverNow(t, store).Add(2*time.Second).UnixMilli()).Err(); err != nil {
		t.Fatal(err)
	}
	session.NoteContentScope("")
	if err := session.Confirm(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	uncapped := session.Deadline()
	if uncapped.Before(effective.Add(5 * time.Second)) {
		t.Fatalf("setup: the lease ends %s after the change, want its TTL", uncapped.Sub(effective))
	}

	session.NoteContentScope("view-b")
	if deadline := session.Deadline(); !deadline.Equal(uncapped) {
		t.Fatalf("Deadline() on the pending content = %v, want %v kept", deadline, uncapped)
	}
	session.NoteContentScope("view-a")
	if deadline := session.Deadline(); deadline.After(effective.Add(200 * time.Millisecond)) {
		t.Fatalf("Deadline() on the replaced content is %s past the change, want it to end there", deadline.Sub(effective))
	}
	if bound := session.Bound(); bound.Cause != execution.LeaseShortContentPending || bound.Declared != "view-a" {
		t.Fatalf("Bound() = %+v, want content_pending on view-a", bound)
	}
	// Past the change the write asks for a confirmation, which finds the
	// content moved. The clock is the server's too: it settles the change.
	time.Sleep(time.Until(effective.Add(300 * time.Millisecond))) // fixed-wait: until the change is due by the server's clock
	short := execution.HoldLease(ctx, session, time.Now, time.Second)
	if short == nil || short.Cause != execution.LeaseShortContentMoved {
		t.Fatalf("a write of the replaced content past the change = %v, want it held back as content_moved", short)
	}
}
