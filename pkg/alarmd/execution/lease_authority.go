// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package execution

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// LeaseAuthority is the authority a Slot's side effects run under, as its
// holder sees it: the instant, on the holder's own clock, after which the
// holder no longer admits work on its lease. The ownership Session is one;
// its Deadline is the store's last renewal carried over to the holder's
// clock and, under a pending content change, capped at the change's
// effective time, so it is also the moment the content the Slot executes
// stops being authorized (decision-016).
//
// It is consulted before an output batch is started, not after: a Kafka
// write that has been acknowledged cannot be taken back, so the question
// "will this lease still be live when the batch has landed" is asked before
// the first byte, with the batch's own bound added.
type LeaseAuthority interface {
	Deadline() time.Time
}

// LeaseConfirmer is a LeaseAuthority whose deadline a fence check moves on: a
// Query Group lease held under a worker session (A2), whose holder may act
// for its lease TTL from its last confirmation. A Slot whose output would
// outlast the deadline confirms before it defers, so a long Slot is not
// turned away for having gone quiet on the store.
type LeaseConfirmer interface {
	Confirm(context.Context, time.Time) error
}

type leaseAuthorityKey struct{}

// ContextWithLeaseAuthority carries the authority a Slot runs under to the
// sinks that write on its behalf. It travels on the context rather than on
// a port because it is a fact about this attempt, set by the runner that
// holds the Session; a sink that finds none admits as it always did, which
// is what every path without a lease -- tests, tools -- expects.
func ContextWithLeaseAuthority(ctx context.Context, authority LeaseAuthority) context.Context {
	if ctx == nil || authority == nil {
		return ctx
	}
	return context.WithValue(ctx, leaseAuthorityKey{}, authority)
}

// LeaseAuthorityFromContext returns the authority the runner attached, if any.
func LeaseAuthorityFromContext(ctx context.Context) (LeaseAuthority, bool) {
	if ctx == nil {
		return nil, false
	}
	authority, ok := ctx.Value(leaseAuthorityKey{}).(LeaseAuthority)
	return authority, ok && authority != nil
}

// LeaseAuthorities hands work other than a Slot that writes under a Query
// Group's lease - a realtime point's event written early (016 B5) - the
// lease the Query Group's Slots write under. EnterLease is that authority,
// the work counted in flight on the Query Group until done is called, so a
// handover waits for it before the lease is released; false, with nothing
// counted, when this replica does not hold the Query Group, is stopping, or
// its runtime holds no lease.
type LeaseAuthorities interface {
	EnterLease(queryGroup QueryGroupIdentity) (authority LeaseAuthority, done func(), ok bool)
}

// What left a lease short of the time a write needs after it was asked to be
// confirmed on, closed.
const (
	// LeaseShortRefused: the store refused the confirmation, or could not be
	// asked; the error says which.
	LeaseShortRefused = "confirm_refused"
	// LeaseShortNotConfirmable: the authority has no confirmation: a lease
	// its holder renews on its own interval.
	LeaseShortNotConfirmable = "not_confirmable"
	// LeaseShortContentPending: capped at a content change pending for the
	// content the holder runs.
	LeaseShortContentPending = "content_pending"
	// LeaseShortContentMoved: the record names other content than the holder
	// runs.
	LeaseShortContentMoved = "content_moved"
	// LeaseShortDraining: the Query Group moved to another worker, and the
	// lease ends with the grace of the move.
	LeaseShortDraining = "draining"
	// LeaseShortSession: the worker session the lease is held under ends
	// first, or is no longer the one it was taken under.
	LeaseShortSession = "worker_session"
	// LeaseShortTTL: the lease's whole TTL is less than the write needs, or
	// the confirmation was older than one already in hand.
	LeaseShortTTL = "ttl"
)

// LeaseShortCauses is the closed set above.
func LeaseShortCauses() []string {
	return []string{LeaseShortRefused, LeaseShortNotConfirmable, LeaseShortContentPending, LeaseShortContentMoved,
		LeaseShortDraining, LeaseShortSession, LeaseShortTTL}
}

// LeaseBound is what a lease's deadline stands at and why, as its last
// confirmation left it: the content its holder declares against the content
// the record named then.
type LeaseBound struct {
	Cause        string
	Declared     string
	Scope        string
	PendingScope string
	EffectiveAt  time.Time
}

// LeaseBoundReader is a LeaseAuthority that says what bounds its deadline.
type LeaseBoundReader interface {
	Bound() LeaseBound
}

// LeaseShortObserver is a LeaseAuthority that is told each time a write was
// held back because the lease was short.
type LeaseShortObserver interface {
	NoteLeaseShort(*LeaseShortError)
}

// LeaseShortError is a lease with less than Needed left at a write, asked to
// be confirmed on first. Err is the confirmation's own error, for
// LeaseShortRefused. It is said and not unwrapped: a write held back is no
// decision about the lease, and must not be read as one.
type LeaseShortError struct {
	LeaseBound
	Remaining time.Duration
	Needed    time.Duration
	Err       error
}

func (err *LeaseShortError) Error() string {
	if err == nil {
		return "the lease is short"
	}
	text := fmt.Sprintf("the lease has %s left and %s is needed: %s", err.Remaining.Round(time.Millisecond), err.Needed, err.Cause)
	if err.Err != nil {
		return text + ": " + err.Err.Error()
	}
	if err.Declared == "" && err.Scope == "" && err.PendingScope == "" {
		return text
	}
	text += fmt.Sprintf(" (declared %q, record %q, pending %q", err.Declared, err.Scope, err.PendingScope)
	if !err.EffectiveAt.IsZero() {
		text += " effective " + err.EffectiveAt.UTC().Format(time.RFC3339Nano)
	}
	return text + ")"
}

// HoldLease reports whether authority leaves needed at now, confirming it on
// once when it does not: nil when it does, and what left it short otherwise.
func HoldLease(ctx context.Context, authority LeaseAuthority, now func() time.Time, needed time.Duration) *LeaseShortError {
	enough := func() (time.Duration, bool) {
		remaining := authority.Deadline().Sub(now())
		return remaining, remaining > 0 && remaining >= needed
	}
	remaining, ok := enough()
	if ok {
		return nil
	}
	short := &LeaseShortError{LeaseBound: LeaseBound{Cause: LeaseShortNotConfirmable}, Needed: needed}
	if confirmer, confirmable := authority.(LeaseConfirmer); confirmable {
		err := confirmer.Confirm(ctx, now())
		if err == nil {
			if remaining, ok = enough(); ok {
				return nil
			}
		}
		// A refusal can end the lease, and its deadline with it: what is left
		// is then said as it was when the write asked.
		if err != nil {
			short.Cause, short.Err = LeaseShortRefused, err
		} else if reader, reads := authority.(LeaseBoundReader); reads {
			short.LeaseBound = reader.Bound()
		}
	}
	short.Remaining = remaining
	if observer, observes := authority.(LeaseShortObserver); observes && !errors.Is(short.Err, context.Canceled) {
		observer.NoteLeaseShort(short)
	}
	return short
}
