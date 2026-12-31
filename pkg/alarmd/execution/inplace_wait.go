// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import "context"

// InPlaceWaitFacts is how long one execution waited, holding its execution
// slot, for a later query of its Slot to become readable: a Slot whose
// queries are readable at different times is not deferred as a whole, so its
// dispatch waits for each later one in place. Nil on an execution that did
// not wait.
//
// BeforeAnySentMillis is the part of the wait spent before any of the Slot's
// queries was sent: the execution held its slot with nothing of its own
// delivered yet. HeldInputBytes is exact where it is read: the most input the
// execution had retained, from the queries already answered, as the Slot's
// own budget accounting counts it, read at the start and at the end of each
// wait - so an answer that arrived during a wait is counted, and one that came
// and was released inside a wait is not. HeldPreparedBytes is an estimate: the struct sizes of
// what this execution built for itself and keeps across the wait - the
// frozen plan's slices and map copied for it and the prepared queries - not
// what those reference in the cached plan, which is shared and would be held
// without the wait.
type InPlaceWaitFacts struct {
	Waits               uint32
	TotalMillis         int64
	LongestMillis       int64
	SentBeforeFirstWait uint32
	BeforeAnySentMillis int64
	HeldInputBytes      uint64
	HeldPreparedBytes   uint64
}

// RetainedInputReporter is a consumer that can say, from any goroutine, how
// many input bytes the execution has retained so far.
type RetainedInputReporter interface {
	RetainedInputBytesNow() uint64
}

// RetainedBytesReserver is a consumer that holds bytes retained outside its
// series against the same budget its series are: ReserveRetainedBytes
// reserves them, or refuses them past the share one Query Group's Slot may
// hold or past what the pool has left, and ReleaseRetainedBytes gives back
// what was reserved and is no longer held. Whatever is still reserved when
// the execution ends is released with it. Safe to call from any query of
// the execution while its series are delivered. A provider's sink that is
// one is what a query with named outputs reserves its alignment through, and
// what a query that holds its series until its response is whole (an APM
// application carried) reserves them through until it hands them on.
type RetainedBytesReserver interface {
	ReserveRetainedBytes(ctx context.Context, bytes uint64) error
	ReleaseRetainedBytes(bytes uint64)
}

// SettledSeriesConsumer is a QueryExecutionConsumer that holds room for the
// series of a history the storage refused (017) before the first of them is
// handed to it: they are handed on whole or not at all, for a Slot is judged
// without that history as it was before there was a store, and never fails for
// having it. A consumer that is not one has room for all of them.
type SettledSeriesConsumer interface {
	// SettledBytes is the most batch takes as it is consumed.
	SettledBytes(batch SeriesExecutionBatch) uint64
	// TakeSettled holds bytes of what the Slot's own reads left, and is
	// false, holding none of them, when the Slot is to do without. A series
	// consumed takes its bytes from what is held.
	TakeSettled(bytes uint64) bool
	// GiveSettled gives back bytes held and not consumed.
	GiveSettled(bytes uint64)
}

// RetainedBytesBorrower is a cache that holds bytes of the retained pool only
// while no Slot has reserved them. The pool's owner hands it room once, when
// it takes the borrower on: what no Slot has reserved, which bounds what the
// borrower takes in. BorrowedRetainedBytes is what it holds of the pool now,
// and YieldRetainedBytes gives back at least need bytes, or all it holds,
// before a reservation that needs them is judged. The pool's owner calls
// those two under the lock its reservations are judged under, and room takes
// that lock, so the borrower must not call room while it holds its own lock.
type RetainedBytesBorrower interface {
	BorrowRetainedWithin(room func() uint64)
	BorrowedRetainedBytes() uint64
	YieldRetainedBytes(need uint64)
}
