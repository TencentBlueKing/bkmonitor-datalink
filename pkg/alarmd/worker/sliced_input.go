// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/inputslice"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// A Slot whose input does not fit its share is read in slices (decision-020
// batch 8 §7.2-7.5): every physical query of the Slot is run once a slice
// with the slice's conditions, the PRIMARY and its dependencies alike, so a
// series is read whole in exactly one slice and needs no join. A slice is
// evaluated, written and let go before the next one is read: its windows land
// as any window does, its inputs are dropped, its series stay in the present
// sets; the Slot's no-data judgement, its completion-only Plans and its tail
// come after the last slice.
//
// A slice whose input passes its limit while it streams is let go there and
// split by the next character from the end of its values (inputslice), the
// children read in its place in the same attempt; the slices already written
// are not touched, so the slices stay disjoint. The first slice is the whole
// Query Group unless this replica's last reading of it says more are needed.

// errSliceOverflow is a slice's input past its limit while it streams: the
// slice is let go and split, not the Slot refused. The access layer reads it
// too (execution.ErrSliceOverflow): what the lookback captured of the slice
// is discarded.
var errSliceOverflow = execution.ErrSliceOverflow

// errSliceDimensionsGone is a Slot started in slices on dimensions its
// queries no longer all slice on (execution.InternalExecutionHeader
// .SliceableDimensions): the tree is let go at Begin, before any query is
// sent, and the Slot is read whole (sliceReading.forgetDimensions).
var errSliceDimensionsGone = errors.New("alarmd worker: input slice dimensions no longer sliceable")

// dimensionsGone reports whether the tree this read started in cuts on a
// dimension the header's queries do not all slice on: inputslice.New holds
// its caller to every dimension being a raw group-by label of every
// physical query, and the dimensions came from the memory of a read before.
func (reading *sliceReading) dimensionsGone(header execution.InternalExecutionHeader) bool {
	if reading.tree == nil {
		return false
	}
	sliceable, err := header.SliceableDimensions()
	if err != nil {
		return true
	}
	for _, dimension := range reading.dimensions {
		if !slices.Contains(sliceable, dimension) {
			return true
		}
	}
	return false
}

// forgetDimensions lets go a tree on dimensions gone: the Slot is read
// whole, its sample choosing what the next is cut on, and a shape it was
// started in is dropped as cut on other dimensions. The size its memory
// holds stays.
func (reading *sliceReading) forgetDimensions() {
	if reading.shape.started {
		reading.shape.started, reading.shape.dropped = false, observability.InputSliceShapeVoidedDimensions
	}
	reading.tree, reading.dimensions, reading.cutFrom, reading.deferred, reading.asked = nil, nil, "", nil, 1
	reading.starting, reading.sizedLast = nil, nil
}

// sliceSampleValues bounds the values a slice keeps of each dimension it may
// be split on, the sample its split classes are drawn from.
const sliceSampleValues = 4096

// sliceReading is the Slot read slice by slice.
type sliceReading struct {
	// treeMu guards the tree's leaves as the dispatch splits and lands them
	// and the consumers count them, with k consumers (015 C1 step 3.2).
	treeMu sync.Mutex
	tree   *inputslice.Tree
	// consumers is k, the streams this Slot's slices were consumed by side
	// by side, set by the dispatch as they begin (consumeSideBySide) and
	// remembered for the next Slot, whose starting slices are counted for it;
	// zero for a Slot whose slices its own stream consumed.
	consumers int
	// chosen is the k this Slot was given by its room once the dispatch's
	// own windows had landed (consumersForRoom), zero until then: chosen
	// once a Slot, so a Slot left to its own stream does not wait on its
	// windows before every slice.
	chosen int
	// choice is where chosen came from, for the Slot's usage row.
	choice consumersChoice
	// dimensions are the ones the tree splits on, in the order it takes them.
	dimensions []string
	// index is how many slices have completed. finish is what the Slot
	// finishes on once every slice is read (finishSlices), from the slice
	// read last.
	index  int
	finish sliceFinish
	// read is the input every slice that landed held, in all; seriesRead
	// the series every slice that landed held, in all, each counted as its
	// series. timedOutTook is how long the slice that ran out of time took:
	// when the provider said it ran out (timedOutByProvider, a
	// providerTimeoutError), counted at no less than twice a slice's target,
	// the backend's own limit; when alarmd's deadline ended it, as long as it
	// took.
	read, seriesRead, timedOutTook uint64
	// unsliceable is a Slot found, at its first overflow, to have nothing it
	// can be sliced on: it is read whole and judged by its share alone, as
	// before slicing.
	unsliceable bool
	// unsupported is why it cannot be sliced (execution.InputSliceReason*).
	unsupported string
	// dispatched is how many slices were dispatched to be read, the number
	// the next one is given (sliceLedger).
	dispatched int
	// queryMillis is the time this Slot's slices' queries took on their
	// critical path so far (slowestQueryMillis, summed over the slices read).
	queryMillis uint64
	// sliceMillis is each slice's read so far, and plannedSliceMillis what
	// the last Slot's reading gives each of this Slot's first slices; a slice
	// that runs out of time is put on its size against them
	// (timedOutForSize). timeoutSplit is set once a slice that ran out of
	// time was split: a Slot splits so once.
	sliceMillis        []uint64
	plannedSliceMillis uint64
	timeoutSplit       bool
	// asked is how many slices this read was started in (sliceReadingFor):
	// what it remembers it was read in, not the slices its tree landed - a
	// tree holds at least the slices asked, and a slice split while it
	// streamed is the input's to ask again from its bytes.
	asked int
	// leafMillis is each slice's read by its leaf, for the decay of a shape
	// (shapeDecay). shape is how this read's start and end came to the
	// Query Group's shape, its usage (observability.InputSliceShapeOutcomes).
	leafMillis map[int]uint64
	shape      sliceShapeUsage
	// timedOutSplits is the time the slice the provider timed out and this
	// Slot split ran out after, by its leaf (splitsOnTimeout), and
	// slowBounds the bounds of each slice read whole slower than
	// sliceTimeTargetMillis, by its leaf: what a tree cut by prefix judges
	// that split by the round after, and where it cuts a slow slice
	// (shapeAfterPrefix).
	timedOutSplits map[int]uint64
	slowBounds     map[int]inputslice.Bounds
	// timedOutLeaves is the slices the provider timed out that completed
	// degraded, by leaf: their time is the backend's limit, and what they
	// hold is not known (inputslice.LeafRead.TimedOut).
	timedOutLeaves map[int]bool
	// out is when each read of a slice not back yet was asked, by leaf -
	// the Slot's own, its consumers' and the reads ahead alike - and cutShort
	// how long each read that ran out of time had run: at least what its
	// slice takes, what a Slot that fails for its window judges it by
	// (readsCutShort). Under treeMu, on the clock now is (sliceReadingFor).
	out      map[int]time.Time
	cutShort map[int]uint64
	now      func() time.Time
	// answered is how many of its slices' reads came back with an answer,
	// short or whole, whether completed yet or not, and delivered how many
	// of them with series; under treeMu too.
	answered, delivered int
	// rest is what the slices of a cooldown's probe complete on once it asks
	// no more of them (askNoMore): the completion of the one it asked.
	rest atomic.Pointer[execution.QueryExecutionCompletion]
	// wholeHeard is that a cooldown's probe was answered for the whole Query
	// Group, out of time, before it went on in slices (probeInSlices): what
	// it says of the backend is counted, and a slice ended by what that read
	// left of the window adds nothing to it.
	wholeHeard bool
	// ranOut is that the Slot's window ended with slices still to read and
	// the Slot completed without them, and askedAgain the slice asked once
	// more for it (completesOutOfTime).
	ranOut     bool
	askedAgain map[int]bool
	// outOfTime is that a slice of the attempt ran out of time: its window
	// is begun again no more (attemptGoesOn).
	outOfTime bool
	// roomFolded is the slices this read folded into their rest to make room
	// for a split (makeRoom), counted folded.
	roomFolded uint64
	// roomMadeForSize is the slices this read let go for their size and split
	// once room was made for it (makeRoom), counted room_made_for_size;
	// deferredForSize the ones it let go for their size with no room even
	// so, read last instead (deferForSize), counted deferred_for_size.
	roomMadeForSize, deferredForSize uint64
	// deepeningBefore is the Slots in a row before this one that split the
	// Query Group's tree cut by prefix deeper for a timeout
	// (slicedReading.timeoutDeepening).
	deepeningBefore uint64
	// switchCut is the cut of the end of the values the sample of the slice
	// that switched its tree from prefix makes (inputslice.BestCut): what the
	// Query Group's next Slot starts in (rememberSlotInput).
	switchCut inputslice.Cut
	// leafSeries is the series each slice read held, by its digest, and
	// leafPlanned what each slice of a Slot read in a shape is expected to
	// take, by its digest (shapeTree): the series that slice held the round
	// before at the time a series took then.
	leafSeries  map[string]uint64
	leafPlanned map[string]uint64
	// leafSeriesByID is leafSeries by leaf, and leafBytesByID the input each
	// slice read retained, for the decay of a split kept for a slice's size
	// (sizedDecay); sizedKept is set once this read kept one for a leaf it
	// read whole (keepSizedSplit).
	leafSeriesByID map[int]uint64
	leafBytesByID  map[int]uint64
	sizedKept      bool
	// sizedSplit is set once this read split a slice it started in for its
	// size (SplitSized): a split the decay counts from its own first round,
	// not on from the last one's (sizedDecay).
	sizedSplit bool
	// keptOnFailure is set once the slice of a Slot that failed for running
	// out of time was split for its size into the tree (keepTimedOutSplit).
	keptOnFailure bool
	// timedOutByProvider is set when the read that ran out of time ran out by
	// the provider's word (providerTimeoutError): the only time out put on a
	// slice's size. One alarmd's deadline ended is the window's, not the
	// slice's.
	timedOutByProvider bool
	// unknownSize is a Query Group with no reading on this replica: its size
	// is not known. learnedMillis is the time its whole read took when the
	// provider timed it out (providerTimeout): what the next Slot is sliced by.
	unknownSize   bool
	learnedMillis uint64
	// wholeTimedOut is a read whole the provider timed out: it delivered
	// nothing, its size is the read before's, and with no sample its next
	// read is cut on the first dimension (cutOnNext).
	wholeTimedOut bool
	// readSlices is the slices that completed, and targetMissingSlices those
	// of them every physical query of which the provider answered with its
	// target missing (targetMissingCompletion): a read all of whose slices
	// were is no reading of the Query Group's size, and the memory of it is
	// let go (forget).
	readSlices, targetMissingSlices int
	// shortSlices is the slices a query of answered short of whole
	// (execution.SlotBudgetUsage.InputSlicesShort).
	shortSlices uint64
	// cutFrom is where the dimension this read's starting slices were cut
	// on came from (observability.InputSliceCutOnSources), empty for a read
	// not started in slices counted. unsampled is a read whole found to have
	// nothing it can be sliced on, which samples nothing.
	cutFrom   string
	unsampled bool
	// deferred is the slices, by digest, the provider timed out the Slot
	// before and that completed degraded: read after the others, so that
	// the slices before them are what their time is judged against
	// (timedOutForSize). degraded is this read's own, for the next, and
	// deferredRead how many slices read last for it landed.
	deferred, degraded map[string]bool
	// heldElsewhere, set while the Slot's slices are consumed side by side,
	// says another consumer holds a slice not landed beside the one with the
	// leaf ID given - reading it, or completing it - or a read ahead not
	// taken is out; nil with one stream. On the dispatch's goroutine alone,
	// as is awaiting: the slice a judgement held for them to land
	// (sliceAwaitLanding).
	heldElsewhere func(leaf int) bool
	awaiting      *awaitedSlice
	deferredRead  uint64
	// sizedLast is the slices this read let go for their size with no room
	// to split them, read last in it (deferForSize): its own, apart from
	// deferred, which is the provider's timeouts the Slot before and what
	// deferredRead counts. The order reads the two together.
	sizedLast map[string]bool
	// timedOutSlice is the last slice the provider timed out in this read,
	// for a failed attempt's line (sliceAttemptFacts).
	timedOutSlice execution.InputSlice
	// listed is the values its provider listed of the dimension a cold
	// start's slices are cut on, for them to be sized by (listedValues); nil
	// for any other read.
	listed *listedValues
	// starting is the leaves this read started in from its memory - counted
	// on the cut a read before chose, or in its shape - and startDiscarded
	// whether one of them was let go for its size: the cut remembered did not
	// fit the input, as a sample that saw only the start of the stream may
	// not (its values' last characters sorted slowest).
	starting       map[int]bool
	startDiscarded bool
}

// sliceRead is the slice a stream is reading and consuming: its leaf and
// what it holds as it streams. The stream's own, as the window it fills is
// (015 C1 step 3.2); the Slot's slices - the tree, what is pending, read
// and remembered - are sliceReading.
type sliceRead struct {
	leaf inputslice.Leaf
	// last is whether the slice is the last one pending as it was dispatched.
	last bool
	// replaced is whether the slice's own series took the Slot past its
	// budget, its results replaced as it completed: a Slot finishing on it
	// evaluates nothing more (finishSlices).
	replaced bool
	// following is whether a slice of the Slot was judged before this one:
	// set as its read is judged, for its completion.
	following bool
	// input is what the slice being read holds of the input phase, largest
	// the most one of its series did, and sample its values on the
	// dimensions.
	input, largest uint64
	// series is the most series one physical query of the slice delivered
	// (byQuery, by its digest), the size a slice is judged by: a slice's
	// queries - a ring ratio's PRIMARY and its dependency - are each one
	// request, answered side by side, and their sum is no request's size.
	// reserved is every series the slice reserved of the pool, all its
	// queries' together.
	series, reserved uint64
	// later is what reading the slices after this one takes, as its read was
	// judged, for a round with missed rounds (missedUntil).
	later   time.Duration
	byQuery map[execution.PhysicalQueryDigest]uint64
	sample  inputslice.Sample
	// bounds is the least and greatest value of each dimension the slice
	// delivered (inputslice.Bound), every series counted: where a tree cut
	// by prefix splits the slice once it was read whole.
	bounds inputslice.Bounds
	seen   map[string]map[string]int
	keeps  map[string]*sampleKeep
	// leaveInput ends the input phase of a slice after the first.
	leaveInput func()
	// forItsSize is whether the slice, let go, held past the limit it would
	// have with nothing held beside it (ownSliceLimit), for its let_go line
	// alone: what it is split into is kept for the next Slot either way, as a
	// slice the reads ahead hold short of its own limit is held short of it
	// every round, and its split is what lets the shape settle.
	forItsSize bool
}

// sliceShapeUsage is what one Slot did with its Query Group's shape: read
// in it, kept a split in it, merged a split of it back, or dropped it, why
// (one of voided and refused at most, the words of
// observability.InputSliceShapeOutcomes).
type sliceShapeUsage struct {
	started, kept, merged, mergeRefused bool
	dropped                             string
	// next is the round's judgement of a shape cut by prefix
	// (inputslice.Tree.Next), and switched a tree cut by prefix that a slice
	// let go for its size switched to its values' ends (inputslice.Tree.Switched).
	next     inputslice.NextCounts
	switched bool
}

func (reading *sliceReading) noteLeafRead(slice *sliceRead, leaf inputslice.Leaf, took uint64, timedOut bool) {
	if reading.leafMillis == nil {
		reading.leafMillis, reading.leafSeries = map[int]uint64{}, map[string]uint64{}
		reading.leafSeriesByID, reading.leafBytesByID = map[int]uint64{}, map[int]uint64{}
	}
	reading.leafMillis[leaf.ID] = took
	if timedOut {
		if reading.timedOutLeaves == nil {
			reading.timedOutLeaves = map[int]bool{}
		}
		reading.timedOutLeaves[leaf.ID] = true
	}
	if took > sliceTimeTargetMillis && len(slice.bounds) > 0 {
		// Where a tree cut by prefix splits it for its time (shapeAfterPrefix):
		// kept for the slices slower than the target only, a few a round.
		if reading.slowBounds == nil {
			reading.slowBounds = map[int]inputslice.Bounds{}
		}
		reading.slowBounds[leaf.ID] = slice.bounds
	}
	reading.leafSeries[leaf.Slice.Digest()] = slice.series
	reading.leafSeriesByID[leaf.ID] = slice.series
	reading.leafBytesByID[leaf.ID] = slice.input
	reading.keepSizedSplit(slice, leaf)
	reading.noteListedRead(slice, leaf)
}

// noteAsked and noteBack keep how long each read of a slice ran, as it is
// asked and as it comes back: one that ran out of time says how slow its
// slice is at least (cutShort). A slice is read once at a time, on whichever
// goroutine.
func (reading *sliceReading) noteAsked(leaf inputslice.Leaf) {
	if reading == nil || reading.now == nil {
		return
	}
	reading.treeMu.Lock()
	defer reading.treeMu.Unlock()
	if reading.out == nil {
		reading.out = map[int]time.Time{}
	}
	reading.out[leaf.ID] = reading.now()
}

func (reading *sliceReading) noteBack(leaf inputslice.Leaf, completion execution.QueryExecutionCompletion, err error) {
	if reading == nil || reading.now == nil {
		return
	}
	reading.treeMu.Lock()
	defer reading.treeMu.Unlock()
	if err == nil && !unansweredCompletion(completion) {
		reading.answered++
		if deliveredSeries(completion) {
			reading.delivered++
		}
	}
	asked, out := reading.out[leaf.ID]
	delete(reading.out, leaf.ID)
	// Kept as it comes back, not as it is judged: a read ahead that came back
	// so is not judged when a slice before it fails the Slot.
	_, _, provider := providerTimedOut(completion)
	switch {
	case !out:
	case err == nil && (provider || cutShortCompletion(completion)):
		reading.keepCutShort(leaf.ID, slowestQueryMillis(completion))
	case err != nil && sliceReadTimedOut(err):
		reading.keepCutShort(leaf.ID, reading.ranFor(asked))
	}
}

// ranFor is how long a read asked at asked has run by now.
func (reading *sliceReading) ranFor(asked time.Time) uint64 {
	return uint64(max(reading.now().Sub(asked).Milliseconds(), 0))
}

// keepCutShort keeps how long a read of leaf ran, the longest of its reads.
// Caller holds treeMu.
func (reading *sliceReading) keepCutShort(leaf int, millis uint64) {
	if reading.cutShort == nil {
		reading.cutShort = map[int]uint64{}
	}
	reading.cutShort[leaf] = max(reading.cutShort[leaf], millis)
}

// readsCutShort is, for a Slot that failed for its window, the reads its
// next is cut by (inputslice.Tree.Next): the slices that came back, and the
// ones the window ended, by how long they had run - those still out as it
// failed among them. One cut short sooner than a slice is split for its time
// (sliceTimeTargetMillis) may be as quick as any, and says nothing.
func (reading *sliceReading) readsCutShort() map[int]inputslice.LeafRead {
	reading.treeMu.Lock()
	for leaf, asked := range reading.out {
		reading.keepCutShort(leaf, reading.ranFor(asked))
	}
	cutShort := maps.Clone(reading.cutShort)
	reading.treeMu.Unlock()
	reads := reading.leafReads()
	for leaf, millis := range cutShort {
		if _, back := reads[leaf]; !back && millis > sliceTimeTargetMillis {
			reads[leaf] = inputslice.LeafRead{Millis: millis, TimedOut: true}
		}
	}
	return reads
}

// deepenedForTimeout reports whether this read split its tree cut by prefix a
// level deeper for a slice the provider timed out: in place
// (splitsOnTimeout), or into its shape as the Slot failed (keepTimedOutSplit).
func (reading *sliceReading) deepenedForTimeout() bool {
	return reading.tree != nil && reading.tree.ByPrefix() && (reading.timeoutSplit || reading.keptOnFailure)
}

// sliceTimeoutDeepening is the Slots in a row, this completed one included,
// that split its Query Group's tree cut by prefix deeper for a timeout; zero
// for a Slot that did not.
func (stream *streamedExecution) sliceTimeoutDeepening() uint64 {
	if !stream.slicing() || !stream.slices.timeoutSplit || stream.slices.tree == nil || !stream.slices.tree.ByPrefix() {
		return 0
	}
	return stream.slices.deepeningBefore + 1
}

// makeRoom is whether the split that err refused for the leaves a tree may
// have - for a timeout, or for a slice let go for its size - can be made
// again: a tree cut by prefix folds the slices this read read empty into
// their rest until a split by prefix fits (inputslice.Tree.MakeRoom), counted
// folded. A split for a slice's size is of no more leaves than one by prefix:
// the classes of its values' ends, or a split by prefix at the root. Called
// under treeMu.
func (reading *sliceReading) makeRoom(err error) bool {
	var concentrated *inputslice.ValueConcentratedError
	if !errors.As(err, &concentrated) || concentrated.Reason != inputslice.ReasonMaxLeaves || !reading.byPrefix() {
		return false
	}
	folded, fits := reading.tree.MakeRoom(inputslice.PrefixSplitChildren, reading.roomReads())
	reading.roomFolded += folded
	return fits
}

// roomReads is this Slot's reads by leaf, as room is made by them
// (inputslice.Tree.MakeRoom): how long each took and whether the provider
// timed it out.
func (reading *sliceReading) roomReads() map[int]inputslice.LeafRead {
	reads := make(map[int]inputslice.LeafRead, len(reading.leafMillis))
	for leaf, took := range reading.leafMillis {
		reads[leaf] = inputslice.LeafRead{Millis: took, TimedOut: reading.timedOutLeaves[leaf]}
	}
	return reads
}

// compactForNext brings a tree cut by prefix that this Slot split past the
// leaves a Slot starts in back within them before its shape is kept, by
// folding what this Slot read empty into its rest as room is made
// (inputslice.Tree.CompactForNext), counted folded. Kept past them, the shape
// would be dropped as the next Slot starts in it (shapeTree), and a Query
// Group whose slice the provider times out a level deeper every Slot would
// start over every time. A tree it cannot bring within them is kept as it is,
// and dropped so, counted voided_max_leaves.
func (reading *sliceReading) compactForNext(children int) {
	reading.treeMu.Lock()
	defer reading.treeMu.Unlock()
	if reading.tree == nil || !reading.tree.ByPrefix() {
		return
	}
	folded, _ := reading.tree.CompactForNext(reading.roomReads(), children)
	reading.roomFolded += folded
}

// awaitedSlice is a slice read last with no room for its split, held for the
// slices other consumers hold to land (sliceAwaitLanding): let go for its
// size, or timed out by the provider after took milliseconds.
type awaitedSlice struct {
	leaf    inputslice.Leaf
	forSize bool
	took    uint64
	// sample is what its read sampled, let go as it was first judged: what
	// its split, made again, is cut by.
	sample inputslice.Sample
}

// landingAwaited says a split refused for the leaves of leaf, read last
// already, waits for the slices other consumers hold to land before it is
// final: room is made by the slices landed alone (inputslice.Tree.MakeRoom),
// and with k consumers what was handed just before leaf may be in flight as
// it is judged - with one stream every slice before it has landed (015 C2
// section 4.8). A slice not read last is read last first, as before.
func (reading *sliceReading) landingAwaited(leaf inputslice.Leaf) bool {
	if reading.heldElsewhere == nil || !reading.heldElsewhere(leaf.ID) {
		return false
	}
	digest := leaf.Slice.Digest()
	reading.treeMu.Lock()
	defer reading.treeMu.Unlock()
	return reading.deferred[digest] || reading.sizedLast[digest]
}

// deferLeaf has the Query Group's next Slot read leaf last, after every other
// slice, when this one did not: a split for a timeout with no room to make
// now finds every other slice read, and those read empty folded, once it is
// read last. False when this Slot read it last already: there is no more
// room to make.
func (reading *sliceReading) deferLeaf(leaf inputslice.Leaf) bool {
	digest := leaf.Slice.Digest()
	if reading.deferred[digest] || reading.sizedLast[digest] {
		return false
	}
	if reading.degraded == nil {
		reading.degraded = make(map[string]bool)
	}
	reading.degraded[digest] = true
	return true
}

// deferForSize has this read read leaf last - every other slice read first,
// those read empty foldable into their rests by then (makeRoom) - for a slice
// let go for its size whose split has no room in a tree cut by prefix (015
// C2 section 4.9): its time is not spent, so the Slot reads on rather than
// fail. Once a slice: false for one read last already, which, still without
// room, is refused for it. Kept apart from deferred (sizedLast): it is not
// what the next read is told (degraded), nor a slice the provider timed out
// the Slot before (deferredRead).
func (reading *sliceReading) deferForSize(leaf inputslice.Leaf) bool {
	digest := leaf.Slice.Digest()
	if reading.deferred[digest] || reading.sizedLast[digest] {
		return false
	}
	reading.treeMu.Lock()
	if reading.sizedLast == nil {
		reading.sizedLast = make(map[string]bool)
	}
	reading.sizedLast[digest] = true
	reading.treeMu.Unlock()
	reading.deferredForSize++
	return true
}

// byPrefix reports whether the read's tree is cut by prefix.
func (reading *sliceReading) byPrefix() bool { return reading.tree != nil && reading.tree.ByPrefix() }

// noteTimedOutSplit keeps the time the slice the provider timed out ran out
// after, the Slot having split it and read its children in its place
// (splitsOnTimeout): what a tree cut by prefix judges that split by the
// round after (shapeAfterPrefix).
func (reading *sliceReading) noteTimedOutSplit(leaf inputslice.Leaf, took uint64) {
	if reading.timedOutSplits == nil {
		reading.timedOutSplits = map[int]uint64{}
	}
	reading.timedOutSplits[leaf.ID] = took
}

// keepSizedSplit cuts a slice read whole that held more series than a slice
// is meant to (sliceSeries) for the next Slot to start in its parts, by the
// sample of what it read (inputslice.Tree.KeepSizedSplit): within its limit,
// nothing split it this round, and the next would read it as large again,
// alone at the head of the query span. Each part is planned at its share of
// the slice's series, by the sample, so the next Slot times it as a slice it
// read (leafPlanned) rather than at the target. A split the bounds refuse
// keeps nothing, and is counted as refused by its reason (sizedSplitRefusal).
func (reading *sliceReading) keepSizedSplit(slice *sliceRead, leaf inputslice.Leaf) {
	if reading.tree == nil || slice.series <= sizedSplitSeries() || len(slice.sample) == 0 {
		return
	}
	children, sampled, err := reading.tree.KeepSizedSplit(leaf.ID, slice.sample, slice.bounds)
	if err != nil {
		if reading.shape.dropped == "" {
			reading.shape.dropped = sizedSplitRefusal(err)
		}
		return
	}
	reading.sizedKept = true
	for _, child := range children {
		if sampled > 0 {
			reading.leafSeries[child.Slice.Digest()] = slice.series * uint64(child.Sampled) / uint64(sampled)
		}
	}
}

// sizedSplitRefusal is the shape outcome a split kept for a leaf's size
// refused ends in: by the bound it would have passed, the leaves a Slot
// starts in or the condition budget, and refused_split_error for any other
// failure - a split that kept nothing is named, never passed over.
func sizedSplitRefusal(err error) string {
	var concentrated *inputslice.ValueConcentratedError
	if errors.As(err, &concentrated) {
		switch concentrated.Reason {
		case inputslice.ReasonMaxLeaves:
			return observability.InputSliceShapeRefusedMaxLeaves
		case inputslice.ReasonConditionBudget:
			return observability.InputSliceShapeRefusedCondition
		case inputslice.ReasonSingleValue:
			return observability.InputSliceShapeRefusedSingleValue
		}
	}
	return observability.InputSliceShapeRefusedSplitError
}

// plannedLeafMillis is what the slice being read of a Slot read in a shape
// is expected to take: its series the round before at the time a series
// took then, a slice's target when that is not known - a leaf the round
// before did not read whole.
func (reading *sliceReading) plannedLeafMillis(slice *sliceRead) uint64 {
	if planned, known := reading.leafPlanned[slice.leaf.Slice.Digest()]; known {
		return planned
	}
	return sliceQueryTargetMillis
}

// slicing reports whether this Slot is read in slices.
func (stream *streamedExecution) slicing() bool { return stream.slices != nil }

// readInSlices reports whether this Slot's input is being read as more than
// one slice: a Slot read whole, its one read the Query Group, is not, and
// what its completion says of a Plan without series is the completion-only
// path's to decide.
func (stream *streamedExecution) readInSlices() bool {
	return stream.slicing() && stream.slices.tree != nil
}

// wholeSliceLimit is sliceLimit with nothing else of the Slot held, for a
// Slot whose slices k streams consume: half of the Slot's half of the share
// over k, the most a slice may retain, for judging a slice's size apart from
// any one Slot's moment (sizedDecay) and counting the slices a Slot starts
// in. Counted for one stream, a Query Group two consume started in slices
// twice the size either may hold, each of them let go (the 1.0 next release
// gate).
func (coordinator *SlotExecutionCoordinator) wholeSliceLimit(k int) uint64 {
	share := coordinator.qgShareBytes()
	if share == 0 {
		return ^uint64(0)
	}
	return share / 2 / uint64(max(k, 1)) / 2
}

// sliceLimit is what the slice being read may hold of the input phase: half
// of what the Slot's side's half of the share leaves beside everything else
// the Slot's side holds, the other half for the window that is filled from
// it (014 next9 4). The other half of the share is the apply side's - the
// window being written, what it gives back as it lands, the frames its
// writes keep (applyPipe.judgeHeldLocked) - and none of it is counted here,
// as the window bound counts none of it (windowOutside): a slice read while
// the last window of the slice before is written has the limit it has with
// that window landed, and is cut where it would be.
func (stream *streamedExecution) sliceLimit() uint64 {
	share := stream.coordinator.qgShareBytes()
	if share == 0 {
		return ^uint64(0)
	}
	return boundLess(share/2/stream.limitConsumers(), stream.sliceOthers()) / 2
}

// limitConsumers is the k a slice being read is held to: the consumers' k;
// and, on the Slot's own stream before any consumer begins, the k this Slot
// will consume with (sliceConsumers), its header known from Begin, before a
// series of the slice arrives. The slice the dispatch reads before its
// consumers begin is then no larger than theirs: held to one stream's limit,
// it was the largest slice of every Slot, read before any other began
// (45,000 series of 150,000 in the 1.0 next release gate's k = 2 cell,
// against the consumers' 6,000 to 45,000, its reads half again as long as
// theirs). A Slot its own stream consumes alone keeps one stream's limit,
// whatever the Slot before consumed with.
func (stream *streamedExecution) limitConsumers() uint64 {
	k := stream.consumerCount()
	if k == 1 && (stream.dispatch == nil || stream.dispatch == stream) && stream.slices != nil {
		k = uint64(stream.sliceConsumers())
	}
	return k
}

// ownSliceLimit is sliceLimit with nothing held beside the slice: a quarter
// of the share over k. A slice past it is let go for its own size; one let
// go short of it, for what the Slot held beside it.
func (stream *streamedExecution) ownSliceLimit() uint64 {
	share := stream.coordinator.qgShareBytes()
	if share == 0 {
		return ^uint64(0)
	}
	return share / 2 / stream.limitConsumers() / 2
}

// sliceConsumersChosen is where the Slot's k came from, for its usage row:
// none for a Slot read whole or one whose k was never more than one.
func (stream *streamedExecution) sliceConsumersChosen() consumersChoice {
	if !stream.readInSlices() {
		return consumersChoice{}
	}
	return stream.slices.choice
}

// sliceConsumersUsed is k for the Slot's usage row: the streams that
// consumed its slices side by side, one for its own stream, none for a Slot
// read whole.
func (stream *streamedExecution) sliceConsumersUsed() uint64 {
	if !stream.readInSlices() {
		return 0
	}
	return uint64(max(stream.slices.consumers, 1))
}

// noteSliceLetGo says the slice let go as it streamed on a line of its own
// (observability.StageInputSliceLetGo): what it held and the batch that took
// it past limit, and what limit counted beside it.
func (stream *streamedExecution) noteSliceLetGo(ctx context.Context, limit, retained uint64) {
	k := stream.consumerCount()
	facts := &observability.InputSliceLetGoFacts{Consumers: stream.limitConsumers(), ShareBytes: stream.coordinator.qgShareBytes(), LimitBytes: limit,
		OwnLimitBytes: stream.ownSliceLimit(), SliceBytes: stream.slice.input, BatchBytes: retained, LargestSeriesBytes: stream.slice.largest,
		ApplyHeldBytes: stream.applyHeld(), ForItsSize: stream.slice.forItsSize}
	if k > 1 {
		facts.AheadBytes = stream.aheadBytes.Load() / k
		if stream.dispatch != nil && stream.dispatch != stream {
			for phase := range retainPhaseCount {
				facts.Dispatch[phase] = stream.dispatch.heldForConsumers(phase) / k
			}
		}
	} else {
		facts.AheadBytes = stream.aheadBytes.Load()
	}
	for phase := range retainPhaseCount {
		held := stream.retainedByPhase[phase]
		if phase == retainPhaseInput {
			held -= min(held, stream.slice.input)
		}
		facts.Own[phase] = held - min(held, stream.inflightRelease(phase))
	}
	stream.coordinator.emitObservation(ctx, observability.Observation{
		Component: observability.ComponentAccess, Stage: observability.StageInputSliceLetGo,
		Result: observability.ResultSuccess, Operation: observability.Operation(stream.request.Operation),
		ReasonCode: observability.ReasonNone, InputSliceLetGo: facts,
	})
}

// sliceOthers is what the Slot's side holds beside the slice being read:
// not what the slice holds of its input, nor what the windows in flight give
// back as they land, nor what the apply side holds. What the slice holds is
// what its series not yet cut into a window hold (heldInput), not all it
// took as it was read (slice.input): cut, theirs is a window's give-back;
// landed, nothing. The two differ once the slice's series are cut - a
// consumer's limit asked between its slices, as the dispatch sizes a slice
// it reads ahead by it - and taking off all it took clamped the consumer's
// others to nothing and its limit to its own size (015 C1, c1-k2-share).
func (stream *streamedExecution) sliceOthers() uint64 {
	total := stream.boundTotal()
	inside := stream.heldInput + stream.applyHeld()
	for phase := range retainPhaseCount {
		inside += stream.inflightRelease(phase)
	}
	if inside > total {
		stream.fill.clamped[1] = true
	}
	return total - min(inside, total)
}

// serialSliceLimit is the slice's limit as a Slot applied window by window
// without a window in flight has it: half of what the whole share leaves
// beside what the Slot holds. A series alone past sliceLimit is judged by it
// once the windows in flight have landed (admitSliceInput), so no series a
// Slot written window after window took is refused for the pipeline.
func (stream *streamedExecution) serialSliceLimit() uint64 {
	share := stream.coordinator.qgShareBytes()
	if share == 0 {
		return ^uint64(0)
	}
	total := stream.boundTotal()
	others := total - min(total, stream.slice.input)
	return boundLess(share/stream.consumerCount(), others) / 2
}

// admitSliceInput judges one series batch of retained bytes against the
// slice's limit before it is reserved. A batch that takes the slice past its
// limit lets the slice go (errSliceOverflow) - unless one series the slice
// has seen alone does not fit the limit, which no split mends: the Slot is
// then refused by its share there (QG_BUDGET_SHARE_EXCEEDED, 7.3), with what
// it holds on the row, rather than split until K_max and named for its
// values, or read on whole into the half of the share its windows need. A
// Slot with nothing to slice on is read whole and judged by its share alone,
// as before slicing.
func (stream *streamedExecution) admitSliceInput(ctx context.Context, batch execution.SeriesExecutionBatch, retained uint64) error {
	if !stream.slicing() {
		return nil
	}
	if stream.slices.unsliceable {
		return nil
	}
	reading := stream.slices
	stream.slice.largest = max(stream.slice.largest, retained)
	limit := stream.sliceLimit()
	if stream.slice.input+retained <= limit {
		return nil
	}
	if reading.tree == nil {
		if _, err := stream.sliceDimensions(); err != nil {
			reading.unsliceable = true
			reading.unsupported, _ = execution.InputSliceUnsupportedOf(err)
			return nil
		}
	}
	if stream.slice.largest > limit {
		// A series alone past the Slot's half: judged again as a Slot with no
		// window in flight judges it, once the windows in flight have landed
		// - rare, a series near a quarter of its Query Group's share.
		if err := stream.drainApply(ctx); err != nil {
			return err
		}
		if limit = stream.serialSliceLimit(); stream.slice.input+retained <= limit {
			return nil
		}
	}
	if stream.slice.largest > limit {
		coordinator := stream.coordinator
		err := shareRejection(stream.reservationPhase("normal_input"), stream.retainedTotal(), retained,
			coordinator.qgShareBytes(), stream.ownBudgetUsage(coordinator.budget))
		coordinator.observeCapacityRejection(ctx, stream.request.Operation, observability.CapacityBudgetRetainedBytes, err)
		return err
	}
	stream.slice.forItsSize = stream.slice.input+retained > stream.ownSliceLimit()
	stream.noteSliceLetGo(ctx, limit, retained)
	stream.sampleSlice(batch)
	return errSliceOverflow
}

// sliceDimensions is what the Slot's physical queries can be sliced on, by
// their frozen facts, the PRIMARY requirements' first so the order is the
// Plan's own group-by (execution.InternalExecutionHeader.SliceableDimensions).
func (stream *streamedExecution) sliceDimensions() ([]string, error) {
	return stream.header.SliceableDimensions()
}

// noteSliceInput counts a batch reserved for the slice being read.
func (stream *streamedExecution) noteSliceInput(batch execution.SeriesExecutionBatch, retained uint64) {
	if !stream.slicing() || stream.slices.unsliceable {
		return
	}
	stream.slice.input += retained
	stream.slice.reserved += batch.Delivery.Series
	if stream.slice.byQuery == nil {
		stream.slice.byQuery = make(map[execution.PhysicalQueryDigest]uint64)
	}
	stream.slice.byQuery[batch.PhysicalQuery] += batch.Delivery.Series
	stream.slice.series = max(stream.slice.series, stream.slice.byQuery[batch.PhysicalQuery])
	stream.sampleSlice(batch)
}

// sampleSlice keeps a batch's values on the slice's dimensions, from its
// PRIMARY Dataset: a dependency's series are handed on without dimensions.
func (stream *streamedExecution) sampleSlice(batch execution.SeriesExecutionBatch) {
	reading := stream.slices
	feedsPrimary := false
	for _, binding := range batch.Inputs {
		feedsPrimary = feedsPrimary || binding.Role == execution.InputRolePrimary
	}
	record, ok := batch.Dataset.Record(0)
	if !feedsPrimary || !ok {
		return
	}
	if len(reading.dimensions) == 0 {
		// A read whole samples too: the dimension its sample splits most
		// evenly is what its next read, in slices, is cut on
		// (rememberSlotInput), and what its own first split cuts.
		if reading.unsampled {
			return
		}
		sliceable, err := stream.sliceDimensions()
		if err != nil {
			reading.unsampled = true
			return
		}
		reading.dimensions = sliceable
	}
	dimensions := record.Dimensions()
	if stream.slice.sample == nil {
		stream.slice.sample = make(inputslice.Sample, len(reading.dimensions))
		stream.slice.seen = make(map[string]map[string]int, len(reading.dimensions))
		stream.slice.keeps = make(map[string]*sampleKeep, len(reading.dimensions))
		stream.slice.bounds = make(inputslice.Bounds, len(reading.dimensions))
	}
	// Each value once, counted for every series sampled that carries it -
	// a split is judged by the series its parts hold - and sliceSampleValues
	// of them at most, the ones of the smallest hash (sampleKeep): a sample
	// over the whole stream, not its start.
	for _, dimension := range reading.dimensions {
		seen, keep := stream.slice.seen[dimension], stream.slice.keeps[dimension]
		if seen == nil {
			seen, keep = make(map[string]int), &sampleKeep{}
			stream.slice.seen[dimension], stream.slice.keeps[dimension] = seen, keep
		}
		value := sliceValue(dimensions[dimension])
		keep.note(&stream.slice.sample, dimension, seen, value)
		if bound, known := stream.slice.bounds[dimension]; !known {
			stream.slice.bounds[dimension] = inputslice.Bound{Low: value, High: value}
		} else if value < bound.Low || value > bound.High {
			stream.slice.bounds[dimension] = inputslice.Bound{Low: min(bound.Low, value), High: max(bound.High, value)}
		}
	}
}

// sliceValue is a dimension's value as a label matcher reads it: the string
// a JSON string holds, a missing or null dimension the empty value, and any
// other scalar its own text.
func sliceValue(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err == nil {
		return value
	}
	return string(raw)
}

// beginSlice readies the stream for the next slice's read: the streamed
// state of the slice before it has been dropped as its windows landed, and
// what is left of it is the Slot's.
func (stream *streamedExecution) beginSlice(leaf inputslice.Leaf, last bool) {
	reading := stream.slices
	stream.slice.leaf, stream.slice.last, stream.slice.replaced, stream.slice.following = leaf, last, false, false
	// The Plans the evaluation got past are this slice's: a read evaluates
	// its Plans one after another, so getting past a Plan in a slice says
	// only that the slice's series of it are done. Carried into the next,
	// a Plan not yet reached there was taken for done - landed whole by the
	// slice's replacement past the budget, its series there left unwritten
	// with no gap, and decided applied by a window cut before them.
	stream.fill.passed, stream.fill.evaluating, stream.fill.evaluatingSet = nil, execution.PlanIdentity{}, false
	stream.sliceNumber, reading.dispatched = reading.dispatched, reading.dispatched+1
	stream.slice.input, stream.slice.largest, stream.slice.series, stream.slice.sample, stream.slice.seen, stream.slice.keeps = 0, 0, 0, nil, nil, nil
	stream.slice.bounds = nil
	stream.slice.reserved, stream.slice.byQuery, stream.slice.forItsSize = 0, nil, false
	if reading.index > 0 {
		stream.slice.leaveInput = stream.enter(slotPhaseInput)
	}
}

// abandonSlice lets go everything the slice being read streamed, for its
// children to read again, and returns the sample it kept.
func (stream *streamedExecution) abandonSlice() inputslice.Sample {
	stream.seams.readLetGo()
	if stream.slice.leaveInput != nil {
		stream.slice.leaveInput()
		stream.slice.leaveInput = nil
	}
	stream.unretainInput(stream.slice.input)
	stream.coordinator.releaseProvisional(stream.slice.reserved, 0)
	stream.addSeries(-int64(stream.slice.reserved))
	stream.resetSliceStream()
	sample := stream.slice.sample
	stream.slice.input, stream.slice.series, stream.slice.sample, stream.slice.seen, stream.slice.keeps = 0, 0, nil, nil, nil
	stream.slice.reserved, stream.slice.byQuery, stream.slice.forItsSize = 0, nil, false
	return sample
}

// resetSliceStream clears the per-slice streamed state: the next slice's
// series arrive into empty maps, Begin having run once for the Slot. A window
// of the slice before still written let go of its series' bindings as it was
// cut (letGoWindowInputs).
func (stream *streamedExecution) resetSliceStream() {
	stream.streamed = make(map[streamedInputKey]streamedInput)
	stream.shared = sharedBindings{}
	stream.planSeries = make(map[execution.PlanIdentity]map[execution.SeriesIdentityDigest]struct{})
	stream.inputHolds, stream.heldInput = nil, 0
	stream.delivered = nil
	stream.hostOverlays = nil
}

// foldSliceCompletion folds one slice's completion into the Slot's: each
// physical query at the worst completeness any slice answered it with, its
// deliveries summed.
func foldSliceCompletion(slot, slice execution.QueryExecutionCompletion) (execution.QueryExecutionCompletion, error) {
	if len(slot.PhysicalQueries) == 0 {
		// Its own copy: the slices folded after are folded into it in place,
		// and the slice's completion is its consumer's to read as they are.
		slice.PhysicalQueries = slices.Clone(slice.PhysicalQueries)
		return slice, nil
	}
	index := make(map[execution.PhysicalQueryDigest]int, len(slot.PhysicalQueries))
	for position, query := range slot.PhysicalQueries {
		index[query.PhysicalQuery] = position
	}
	for _, query := range slice.PhysicalQueries {
		position, found := index[query.PhysicalQuery]
		if !found {
			slot.PhysicalQueries = append(slot.PhysicalQueries, query)
			continue
		}
		folded := &slot.PhysicalQueries[position]
		// A slice that held none of the query's series delivered nothing:
		// its zero delivery adds nothing to fold, and is not a delivery
		// AccumulateSeriesDelivery takes.
		delivery := folded.Delivery
		if query.Delivery.Series != 0 {
			var err error
			if delivery, err = execution.AccumulateSeriesDelivery(folded.Delivery, query.Delivery); err != nil {
				return execution.QueryExecutionCompletion{}, fmt.Errorf("alarmd worker: fold slice delivery: %w", err)
			}
		}
		if completenessRank(query.Completeness) > completenessRank(folded.Completeness) {
			*folded = query
		}
		folded.Delivery = delivery
	}
	slot.CompletionBindings = slice.CompletionBindings
	slot.AllRequiredCompleted = slot.AllRequiredCompleted && slice.AllRequiredCompleted
	if slot.InPlaceWait == nil {
		slot.InPlaceWait = slice.InPlaceWait
	}
	return slot, nil
}

func completenessRank(completeness execution.Completeness) int {
	switch completeness {
	case execution.CompletenessUnavailable:
		return 2
	case execution.CompletenessPartial:
		return 1
	default:
		return 0
	}
}

// sliceTrees keeps, by Query Group, the input bytes this replica read of it
// on its last completed Slot: the reading the next Slot's first slices are
// counted from.
//
// A Query Group not started on this replica for sliceMemoryIdlePeriods of
// its periods, and no less than sliceMemoryIdleFloor, is dropped from it
// with its shape: a strategy deleted, a Query Group moved to another
// replica, and the memory only ever growing are all ended so, with no word
// from the scheduler. The Slots that start sweep it, at most once
// sliceMemorySweepEvery; evicted is how many it dropped not yet counted,
// the next Slot to complete counting them. voided is the same for the
// shapes dropped as a Slot started in one was refused for its leaves
// (voidRefusedShape).
type sliceTrees struct {
	mu      sync.Mutex
	input   map[execution.QueryGroupIdentity]slicedReading
	started map[execution.QueryGroupIdentity]sliceStart
	swept   time.Time
	evicted uint64
	voided  uint64
	// keptAfterRefusal is the shapes refused Slots compacted and kept, not
	// yet counted (keepRefusedShape, takeKeptAfterRefusal).
	keptAfterRefusal uint64
}

// sliceStart is when a Query Group last started a Slot on this replica, and
// its period as last known: the Slot after it, by the scheduler's
// FollowingSlot, less its own evaluation time. A Query Group whose period
// was never known is never dropped: how often it is read is not known, so
// it cannot be judged idle - its entries stay, as every Query Group's did
// before, and a Slot of a live Query Group gives its FollowingSlot.
type sliceStart struct {
	at     time.Time
	period time.Duration
}

const (
	// sliceMemoryIdlePeriods is how many of its periods a Query Group's
	// memory is kept without a Slot started, and sliceMemoryIdleFloor the
	// least it is kept for, whatever its period.
	sliceMemoryIdlePeriods = 10
	sliceMemoryIdleFloor   = 10 * time.Minute
	// sliceMemorySweepEvery is how often the Slots that start look for the
	// idle.
	sliceMemorySweepEvery = time.Minute
)

// start notes group's Slot started at now, its period period (zero when
// not known, its last known one kept), and drops every other Query Group
// idle past its bound.
func (trees *sliceTrees) start(group execution.QueryGroupIdentity, now time.Time, period time.Duration) {
	trees.mu.Lock()
	defer trees.mu.Unlock()
	if trees.started == nil {
		trees.started = make(map[execution.QueryGroupIdentity]sliceStart)
	}
	if period <= 0 {
		period = trees.started[group].period
	}
	trees.started[group] = sliceStart{at: now, period: period}
	if !trees.swept.IsZero() && now.Sub(trees.swept) < sliceMemorySweepEvery {
		return
	}
	trees.swept = now
	for other, last := range trees.started {
		if last.period <= 0 || now.Sub(last.at) <= max(sliceMemoryIdlePeriods*last.period, sliceMemoryIdleFloor) {
			continue
		}
		delete(trees.started, other)
		if _, remembered := trees.input[other]; remembered {
			delete(trees.input, other)
			trees.evicted++
		}
	}
}

// SliceMemoryReading is the sliced-input memory a coordinator keeps, as the
// worker_slice_memory gauges report it (metric.SliceMemoryReading).
type SliceMemoryReading struct {
	Remembered, Unswept          uint64
	Leaves, LeafSeries, Deferred uint64
	// LeavesMax is the leaves of the largest shape remembered.
	LeavesMax uint64
}

// SliceMemory reads the coordinator's sliced-input memory, at the scrape.
func SliceMemory(coordinator *SlotExecutionCoordinator) SliceMemoryReading {
	return coordinator.slicedInput.reading()
}

// reading is what the memory holds: every Query Group remembered, those of
// them the idle sweep in start cannot drop - it walks started only, and
// passes over a Query Group whose period is not known - and the entries the
// memories keep, summed.
func (trees *sliceTrees) reading() SliceMemoryReading {
	trees.mu.Lock()
	defer trees.mu.Unlock()
	reading := SliceMemoryReading{Remembered: uint64(len(trees.input))}
	for group, remembered := range trees.input {
		if last, walked := trees.started[group]; !walked || last.period <= 0 {
			reading.Unswept++
		}
		leaves := uint64(remembered.shape.Leaves())
		reading.Leaves += leaves
		reading.LeavesMax = max(reading.LeavesMax, leaves)
		reading.LeafSeries += uint64(len(remembered.leafSeries))
		reading.Deferred += uint64(len(remembered.deferred))
	}
	return reading
}

// takeEvicted is the Query Groups dropped as idle not yet counted, now
// counted: taken as a Slot's usage is made, at the exits that report it
// (budgetUsage), so an exit that reports none leaves them for the next.
func (trees *sliceTrees) takeEvicted() uint64 {
	trees.mu.Lock()
	defer trees.mu.Unlock()
	evicted := trees.evicted
	trees.evicted = 0
	return evicted
}

// slotPeriod is the Query Group's period as its Slot's run gives it: the
// scheduler's FollowingSlot (execution.WithFollowingSlot) less this Slot's
// evaluation time, zero when it gives none.
func slotPeriod(ctx context.Context, request execution.SlotExecutionRequest) time.Duration {
	evaluation, next := request.Contract.Slot.EvaluationTime, execution.FollowingSlotOf(ctx)
	if next <= evaluation {
		return 0
	}
	return time.Duration(next-evaluation) * time.Second
}

// slicedReading is one Query Group's last read on this replica: its input
// bytes and series, the dimensions it is sliced on, and for a read that ran
// out of time the time it took on its critical path (timedOutMillis), zero
// for one that completed. slices is how many slices the next read starts in
// at least - what the reads before it learned, a read out of time among
// them - and quickRounds how many completed reads in a row took under half a
// slice's target on every slice, after sliceDecayRounds of which it is one
// fewer.
//
// shape is the leaves a slice that ran out of time for its size was split
// into, and the starting slices it was split among
// (inputslice.Tree.Shape): the next read starts in them, not in slices
// counted anew - a tree started in a count is cut by the fixed alphabet,
// shallowest first, and would hold that slice whole again, to run out of
// time and be split once a round. revision is the Query Group's query
// revision the shape was read at, and shapeQuickRounds how many completed
// reads in a row read every leaf of its last kept split whole under half a
// slice's target, after sliceDecayRounds of which that split is taken back.
// A shape lives in this process only: lost on a restart, the Query Group
// runs out of time once more and is split so again.
type slicedReading struct {
	bytes            uint64
	series           uint64
	dimensions       []string
	timedOutMillis   uint64
	slices           int
	quickRounds      int
	shape            inputslice.Shape
	revision         execution.QueryRevision
	shapeQuickRounds int
	// shapeSizedRounds is how many completed reads in a row read every leaf
	// of the shape's last split kept for a slice's size, together under half
	// a slice's series (sizedDecay).
	shapeSizedRounds int
	// history is what a shape cut by prefix carries from round to round, by
	// node (inputslice.History, shapeAfterPrefix).
	history inputslice.History
	// timeoutDeepening is the Slots in a row that split the Query Group's
	// tree cut by prefix a level deeper for a slice the provider timed out:
	// one more for each that did, completed or failed, held by a failed one
	// that did not, ended by a completed one that did not
	// (observability.SlotBudgetUsageFacts.InputSliceTimeoutDeepening).
	timeoutDeepening uint64
	// leafSeries is the series each slice of the last completed read held,
	// by its digest, and seriesMicros the time a series of it took on its
	// critical path: what the next Slot read in the shape plans each slice
	// to take.
	leafSeries   map[string]uint64
	seriesMicros uint64
	// cut is how the next read's starting slices are cut - the dimension
	// and the classes of its root (inputslice.Cut) - and cutFrom where it
	// came from (observability.InputSliceCutOnSources): the cut the last
	// read's tree had its root split by, or the one the sample of the last
	// read, read whole, split most evenly; the zero Cut when no read chose.
	cut     inputslice.Cut
	cutFrom string
	// deferred is the slices, by digest, the provider timed out in the last
	// read and that completed degraded (sliceReading.deferred). Lost with
	// this memory on a restart: such a Query Group degrades a round more.
	deferred map[string]bool
	// consumers is k the last read consumed its slices with, one for its
	// own stream: what the next read's slices are counted and held for.
	consumers int
	// wholeUnanswered is a cooldown's probe having read the Query Group whole
	// and the provider timed it out, no Slot of it completed since but probes
	// not answered: the next probe asks for a slice of it, not the whole.
	wholeUnanswered bool
}

// sliceDecayRounds is how many completed reads in a row, every slice under
// half a slice's target, a Query Group's learned slices are kept before it
// starts in one fewer: a Query Group sliced for a read that ran out of time
// is not read whole again the round after its slices answered - it would run
// out again, every other round - and slices it no longer needs go one at a
// time. Three, as the query cooldown counts its rounds
// (scheduler.unavailableThreshold): three rounds is what this module takes
// as a Query Group's way of reading, not one round's chance.
const sliceDecayRounds = 3

func (trees *sliceTrees) lastInput(group execution.QueryGroupIdentity) slicedReading {
	trees.mu.Lock()
	defer trees.mu.Unlock()
	return trees.input[group]
}

// heldInput is lastInput, and whether a read of the Query Group here left
// it: a Query Group read whole holds one too, its counts maybe zero.
func (trees *sliceTrees) heldInput(group execution.QueryGroupIdentity) (slicedReading, bool) {
	trees.mu.Lock()
	defer trees.mu.Unlock()
	reading, held := trees.input[group]
	return reading, held
}

// noteWholeUnanswered keeps, of a cooldown's probe that was not answered, that
// its read whole ran out of the provider's time (slicedReading.wholeUnanswered),
// and the dimensions its next is cut on where no read before left any.
func (trees *sliceTrees) noteWholeUnanswered(group execution.QueryGroupIdentity, dimensions []string, revision execution.QueryRevision) {
	reading := trees.lastInput(group)
	if len(reading.dimensions) == 0 {
		reading.dimensions, reading.revision = dimensions, revision
	}
	reading.wholeUnanswered = true
	reading.timedOutMillis = max(reading.timedOutMillis, 2*sliceQueryTargetMillis)
	trees.remember(group, reading)
}

func (trees *sliceTrees) remember(group execution.QueryGroupIdentity, reading slicedReading) {
	trees.mu.Lock()
	defer trees.mu.Unlock()
	if trees.input == nil {
		trees.input = make(map[execution.QueryGroupIdentity]slicedReading)
	}
	reading.dimensions = append([]string(nil), reading.dimensions...)
	trees.input[group] = reading
}

// sliceSeries is how many series one slice of a Query Group is cut to read
// before it is read (decision-020 throughput design 3.1, way 6): the series
// UQ answers in sliceQueryTargetMillis at the rate the line read of it,
// 16.5 s at P95 for the largest Query Group's 96,000 series - 0.172 ms a
// series, 87,000 series in 15 s. A Query Group whose last read held more
// starts its next Slot in as many slices as its series over this. The
// series, not the time a read took: a backend slow as a whole is as slow for
// a slice as for the Query Group, and slicing for its time would read the
// same slow answer once a slice, one after another. Read again when the line
// reads UQ otherwise.
const sliceSeries = 87_000

// sizedSplitSeriesOverride, set only by tests (SetSizedSplitSeriesForTest),
// is the series a slice read whole is kept split past, and a split for size
// taken back under half of, in place of sliceSeries: a Slot of a slice that
// large, whole, is past what a test's budget holds. Zero, as it is in every
// process, is sliceSeries.
var sizedSplitSeriesOverride atomic.Uint64

func sizedSplitSeries() uint64 {
	if series := sizedSplitSeriesOverride.Load(); series > 0 {
		return series
	}
	return sliceSeries
}

// slicesBySeries is how many slices a read of that many series asks for.
func slicesBySeries(series uint64) int {
	return int((series + sliceSeries - 1) / sliceSeries)
}

// sliceQueryTargetMillis is the time one slice's query is cut to take: half
// the 30 s a provider's backend gives one request (UQ's VictoriaMetrics
// timeout, its default). A Query Group whose last read ran out of time - and
// only then: a read that answered is within the backend's limit, however
// slow - starts its next Slot in as many slices as that time over this
// target, a read that ran out counted at no less than twice it
// (decision-020 throughput design 3.1, way 6).
const sliceQueryTargetMillis = 15_000

// sliceTimeTargetMillis is T, the time one slice's read of a tree cut by
// prefix is kept under from round to round (015 C2 section 4.3): a slice
// read slower is split a level deeper for the next Slot, when it is no
// backend slow as a whole, and a kept split whose slices together would read
// under half of it is taken back. Three seconds: a slice's read time measured
// proportional to its series at about 300,000 to 400,000 a second and 0.3 s
// of fixed cost, so about a million series, a fifth of what one query may
// read; and at a read width of four, a round of slices that slow is well
// inside a minute.
const sliceTimeTargetMillis = 3_000

// slicesByTime is how many slices the time of a read's queries asks for at
// sliceQueryTargetMillis each.
func slicesByTime(queryMillis uint64) int {
	return int((queryMillis + sliceQueryTargetMillis - 1) / sliceQueryTargetMillis)
}

// sliceTimeoutError is a Slot's query failure after one of its slices ran
// out of time, carrying how that slice ended for the query line
// (observability.InputSliceTimeoutOutcomes).
type sliceTimeoutError struct {
	err     error
	outcome string
	// cause is who timed the slice's read out (InputSliceTimeoutCauses).
	cause string
}

func (failure *sliceTimeoutError) Error() string { return failure.err.Error() }

func (failure *sliceTimeoutError) Unwrap() error { return failure.err }

// sliceTimeoutsSplit is the slices of this Slot split for running out of
// time, for a Slot that completed: one or none.
func (stream *streamedExecution) sliceTimeoutsSplit() uint64 {
	if stream.slicing() && stream.slices.timeoutSplit {
		return 1
	}
	return 0
}

// splitsOnTimeout says whether the slice the provider timed out
// (providerTimeoutError), after took milliseconds - its query's time, at
// least the backend's 30 s - is split and its children read in its place. A
// read alarmd's deadline ended is never asked: the window was short, not the
// slice large. A slice runs out of
// time more often because the backend is slow than because the slice is
// large, and splitting one sends two requests more to a slow backend: so only
// when all hold - the cooldown does not hold, the time is put on the slice's
// size (timedOutForSize), the window left reads its children at the Slot's
// width, and the Slot has not split so before.
func (stream *streamedExecution) splitsOnTimeout(ctx context.Context, took uint64) bool {
	reading := stream.slices
	if reading == nil || reading.unsliceable || reading.timeoutSplit || stream.cooldownHeld() {
		return false
	}
	if !reading.timedOutForSize(&stream.slice, took, stream.cooldownHeld()) {
		return false
	}
	// The children read what the slice did, at least that slice's time,
	// read width at a time beside the slices left.
	if deadline, bounded := ctx.Deadline(); bounded {
		width := uint64(max(stream.coordinator.sliceReadWidth(judgedRequests(stream.header)), 1))
		estimate := max(took, reading.plannedSliceMillis)
		if time.Until(deadline) < time.Duration(estimate/width)*time.Millisecond {
			return false
		}
	}
	return true
}

// timedOutForSize says whether a slice's read that ran out of time after
// took milliseconds is put on its size: it took well over the slices read
// before it in the Slot (twice their median), or with none read before it,
// the last Slot's reading gives each slice more than sliceQueryTargetMillis.
// Neither, and the backend is as likely slow as the slice large.
//
// A slice of a Slot read in a shape with no slice read before it is the one
// reading there is: its time is put on its size against its plan only while
// the query cooldown does not hold (cooldown). A backend slow as a whole
// times a first read out at the 30 s it is counted at whatever its plan,
// and the cooldown is there for that backend; a Query Group in it is not
// split deeper on one read's word.
func (reading *sliceReading) timedOutForSize(slice *sliceRead, took uint64, cooldown bool) bool {
	if len(reading.sliceMillis) > 0 {
		sorted := append([]uint64(nil), reading.sliceMillis...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
		return took >= 2*sorted[len(sorted)/2]
	}
	if reading.shape.started {
		if cooldown {
			return false
		}
		// A slice of a shape is the first read of the Slot: put on its size
		// when it took twice what it was planned to, as a slice is against
		// the median of those before it.
		return took >= 2*reading.plannedLeafMillis(slice)
	}
	return reading.plannedSliceMillis > sliceQueryTargetMillis
}

// cooldownHeld reports whether the Query Group's query cooldown holds as
// this Slot runs (SlotExecutionRequest.QueryCooldownHeld): what a slice out
// of time is judged under, whether to split it now (splitsOnTimeout) and
// whether to split it into the tree when the Slot fails (keepTimedOutSplit).
func (stream *streamedExecution) cooldownHeld() bool { return stream.request.QueryCooldownHeld }

// providerTimeoutError is a slice's read the provider answered as out of
// time - UQ's 504 or 408 before the query's deadline (providerTimedOut) -
// whose time is put on the slice's size (providerTimeout): the read is let
// go and the slice split, or the Slot fails as a read out of time does. took
// is its query's time, at no less than the backend's 30 s.
type providerTimeoutError struct {
	took    uint64
	request *execution.RequestFacts
}

func (*providerTimeoutError) Error() string {
	return "alarmd worker: the provider answered the slice's query as out of time"
}

func (*providerTimeoutError) QueryFailure() (string, string) {
	return observability.QueryFailureCategoryProviderTransport, contract.ReasonQueryTimeout
}

func (err *providerTimeoutError) QueryFailureRequest() *execution.RequestFacts { return err.request }

// providerTimedOut is the time a read's query took when the provider itself
// answered it as out of time, and its request: a physical query completed
// UNAVAILABLE whose attempt was answered 504 or 408, or whose request says
// provider_status, before the query's deadline. A query alarmd's deadline
// ended - deadline_passed, transport_class_timeout, or an answer at or past
// the deadline - is none: the provider never said so. Only an answer like
// this comes back as a completion; every timeout that comes back as an
// error is the deadline's (sliceReadTimedOut).
func providerTimedOut(completion execution.QueryExecutionCompletion) (uint64, *execution.RequestFacts, bool) {
	for _, query := range completion.PhysicalQueries {
		if query.Completeness != execution.CompletenessUnavailable {
			continue
		}
		for _, attempt := range query.RouteFacts.Attempts {
			status, answered := attempt.HTTPStatus, attempt.Request
			if answered != nil && answered.AnswerStatus != 0 {
				status = answered.AnswerStatus
			}
			said := status == http.StatusGatewayTimeout || status == http.StatusRequestTimeout ||
				answered != nil && answered.TimeoutSource == observability.QueryTimeoutSourceProviderStatus
			if !said || answered != nil && answered.DeadlineUnixMilli > 0 && answered.AnsweredUnixMilli >= answered.DeadlineUnixMilli {
				continue
			}
			return query.Stats.QueryMillis, answered, true
		}
	}
	return 0, nil, false
}

// providerTimeout is how a read the provider timed out (providerTimedOut,
// after took) goes on: a providerTimeoutError when its time is put on the
// slice's size - as a slice is (timedOutForSize), the cooldown not holding -
// for the Slot to split the slice or fail; nil when it is not, the read
// completing UNAVAILABLE as it came and the Slot degraded. A Query Group of
// unknown size read whole and timed out so, the cooldown not holding, is
// read in slices next (learnedMillis): the backend's limit over a slice's
// target, two slices, the time being all it says of the size.
func (stream *streamedExecution) providerTimeout(took uint64, answered *execution.RequestFacts) error {
	reading := stream.slices
	took = max(took, 2*sliceQueryTargetMillis)
	if reading != nil && reading.tree == nil {
		// What happened, whatever it is put on: under the cooldown too.
		reading.wholeTimedOut = true
	}
	if reading == nil || reading.unsliceable || stream.cooldownHeld() {
		return nil
	}
	if reading.tree == nil {
		if reading.unknownSize {
			reading.learnedMillis = took
		}
		return nil
	}
	// A probe's first slice says no more of its size than one under the
	// cooldown does: the backend the cooldown holds for may be slow yet.
	if !reading.timedOutForSize(&stream.slice, took, stream.request.QueryCooldownProbe) {
		return nil
	}
	return &providerTimeoutError{took: took, request: answered}
}

// timedOutTook is how long a read that ran out of time took, and whether
// the provider said it ran out: a providerTimeoutError's time, at least the
// backend's 30 s; any other's as long as it took (elapsed), alarmd's
// deadline having ended it - a read ahead failed past the deadline and read
// again takes nothing, and is no 30 s read.
func timedOutTook(err error, elapsed time.Duration) (uint64, bool) {
	var provider *providerTimeoutError
	if errors.As(err, &provider) {
		return provider.took, true
	}
	return uint64(elapsed.Milliseconds()), false
}

// sliceReadTimedOut says whether a slice's read ended because it ran out of
// time: its deadline passed, or the query failed as a timeout or as a
// delivery past its deadline - every one alarmd's deadline - or the provider
// timed it out and its time is put on its size (providerTimeoutError).
func sliceReadTimedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var diagnostic interface{ QueryFailure() (string, string) }
	if errors.As(err, &diagnostic) {
		_, code := diagnostic.QueryFailure()
		return code == contract.ReasonQueryTimeout || code == contract.ReasonQueryDeliveryTimeout
	}
	return false
}

// slowestQueryMillis is the time a slice's read took on its critical path:
// its physical queries run side by side, so the slowest of them.
func slowestQueryMillis(completion execution.QueryExecutionCompletion) uint64 {
	var slowest uint64
	for _, query := range completion.PhysicalQueries {
		slowest = max(slowest, query.Stats.QueryMillis)
	}
	return slowest
}

// landSlice writes what is left of a slice before the last, as a window of
// its own, and lets its inputs go: the next slice is read into a Slot that
// holds only what it keeps whole. A Slot whose windows could not begin -
// its activations unread - cannot be read in slices and is retried.
func (stream *streamedExecution) landSlice(ctx context.Context) error {
	stream.fill.reached = len(stream.fill.prepared)
	if err := stream.cutWindow(ctx); err != nil {
		return err
	}
	if stream.windows.single {
		return errors.New("alarmd worker: a Slot read in slices could not begin its windows")
	}
	// The slice's last window may still be written as the next slice is read:
	// the next slice's limit counts only what the Slot's side holds
	// (sliceLimit), and the prepared series are the window's, let go of as it
	// lands (windowTask.series).
	stream.fill.prepared, stream.fill.reached, stream.fill.dropped = nil, 0, 0
	return nil
}

// applySliceHead is a slice's own head, after the first (§7.5): in a
// Sequence of its own before the slice's first events, the open statements
// its series propose are folded into each Plan's marker - grown, never
// shrunk, so every event written is covered by a marker already down. It
// writes only what is the apply side's, from statements worked out here from
// the slice's bindings: it is handed to the apply goroutine as a task of its
// own, after the previous slice's last window and before this slice's
// first, and nothing waits for it. A Slot read in slices judges no Plan
// first-seen (first_seen.go), so a head has nothing to judge.
func (coordinator *SlotExecutionCoordinator) applySliceHead(ctx context.Context, stream *streamedExecution) error {
	if stream.dispatch != nil {
		// One of several consumers: the Slot's windows may not have been
		// started by the slices below this one yet, and a head is written in
		// them (startWindows).
		if _, err := stream.startWindows(ctx); err != nil {
			return err
		}
	}
	if !stream.windowsStarted() || stream.windows.apply == nil {
		return nil
	}
	opens, err := stream.headOpenStatements()
	if err != nil {
		return err
	}
	return stream.handOver(ctx, applyTask{run: func(applyCtx context.Context) error {
		return coordinator.writeSliceHead(applyCtx, stream, opens)
	}})
}

// writeSliceHead is a slice's head, on the apply goroutine: its own
// Sequence, its statements grown into each Plan's marker.
func (coordinator *SlotExecutionCoordinator) writeSliceHead(
	ctx context.Context, stream *streamedExecution, opens map[execution.PlanIdentity]execution.PlanGapMutation,
) error {
	return coordinator.ports.Sequencer.Sequence(ctx, sequencingScope(stream.header, nil, stream.gapItems), func(sequenceCtx context.Context) error {
		return coordinator.sliceHeadStatements(sequenceCtx, stream, opens)
	})
}

// sliceHeadStatements writes a slice's open statements, each Plan's grown
// from the one its marker took, inside the head's Sequence: what is the apply
// side's - the activations' verdicts, the markers, the withheld no-data.
func (coordinator *SlotExecutionCoordinator) sliceHeadStatements(
	sequenceCtx context.Context, stream *streamedExecution, opens map[execution.PlanIdentity]execution.PlanGapMutation,
) error {
	windows := &stream.windows
	apply := windows.apply
	for _, due := range sortedDuePlans(stream.header.DuePlans) {
		if apply.changed(due) {
			apply.withheldNoData[due.Identity] = struct{}{}
			continue
		}
		open, found := opens[due.Identity]
		if !found {
			continue
		}
		if previous, written := windows.headStatements[due.Identity]; written {
			grown, grows, err := growOpenStatement(previous, open)
			if err != nil {
				return err
			}
			if !grows {
				continue
			}
			open = grown
			// Admitted with the first slice's head; its growth is a step of
			// its own, the fence checked again before it (014 ⑩ F1).
			fenceStep(sequenceCtx)
		} else if err := coordinator.admit(sequenceCtx, stream.request, due); err != nil {
			return err
		}
		statement := execution.PlanEvaluationResult{Plan: due.Identity, GuardBeforeEvents: []execution.PlanGapMutation{open}}
		if _, err := apply.planGapsBefore(sequenceCtx, due, &statement); err != nil {
			return err
		}
		if windows.headOpened == nil {
			windows.headOpened = make(map[execution.PlanIdentity]struct{})
			windows.headStatements = make(map[execution.PlanIdentity]execution.PlanGapMutation)
		}
		windows.headOpened[due.Identity] = struct{}{}
		windows.headStatements[due.Identity] = open
	}
	return nil
}

// growOpenStatement is the statement that grows the marker an earlier
// slice's head left (previous) by what this slice's open adds, and whether
// it adds anything. It is a second statement at the Slot's version, so it
// says only what the store extends a marker with at its own version
// (execution.ExtendSameSlotGap): a scope the marker does not hold, more
// FULL Slots on one it does, or a worse reason on one it does (UNAVAILABLE
// over PARTIAL, execution.GapReasonRank). Fewer FULL Slots or another reason
// of the same rank is no growth - the store refuses either alone as a
// CONFLICT - so the marker never shrinks and every event written stays
// under it.
func growOpenStatement(previous, open execution.PlanGapMutation) (execution.PlanGapMutation, bool, error) {
	if previous.Identity != open.Identity || previous.ScheduleRevision != open.ScheduleRevision ||
		execution.CompareApplyVersion(previous.ApplyVersion, open.ApplyVersion) != execution.ApplyVersionEqual {
		return execution.PlanGapMutation{}, false, errors.New("alarmd worker: two slices' open statements address different markers")
	}
	scopes := append([]execution.GapScopeMutation(nil), previous.Scopes...)
	grows := false
	for _, proposed := range open.Scopes {
		held := -1
		for index := range scopes {
			if scopes[index].Scope == proposed.Scope {
				held = index
			}
		}
		switch {
		case held < 0:
			scopes = append(scopes, proposed)
			grows = true
		default:
			if proposed.RequiredFullSlots > scopes[held].RequiredFullSlots {
				scopes[held].RequiredFullSlots = proposed.RequiredFullSlots
				grows = true
			}
			// A later slice answering a held scope worse: the worse reason
			// is what the marker says (execution.GapReasonRank).
			if execution.GapReasonRank(proposed.ReasonCode) > execution.GapReasonRank(scopes[held].ReasonCode) {
				scopes[held].ReasonCode = proposed.ReasonCode
				grows = true
			}
		}
	}
	if !grows {
		return previous, false, nil
	}
	sort.Slice(scopes, func(left, right int) bool {
		if scopes[left].Scope.HasLevel != scopes[right].Scope.HasLevel {
			return !scopes[left].Scope.HasLevel
		}
		return scopes[left].Scope.LevelID < scopes[right].Scope.LevelID
	})
	// The marker as the earlier head left it: one revision on.
	grown, err := execution.BuildPlanGapMutation(execution.PlanGapMutation{
		Identity: previous.Identity, ExpectedMarkerRevision: previous.ExpectedMarkerRevision + 1,
		ApplyVersion: previous.ApplyVersion, ScheduleRevision: previous.ScheduleRevision, Scopes: scopes,
	})
	if err != nil {
		return execution.PlanGapMutation{}, false, fmt.Errorf("alarmd worker: grow a slice's open statement: %w", err)
	}
	return grown, true, nil
}

// sliceReadingFor is how this Slot's input is read: slice by slice from its
// first read on, the first slice the whole Query Group, unless this
// replica's last completed Slot of it read more input than one slice may
// hold, in which case the first read is already the slices that reading
// asks for (§7.4). A supplement is read whole: it reads late series of a
// Slot already decided.
func (coordinator *SlotExecutionCoordinator) sliceReadingFor(ctx context.Context, request execution.SlotExecutionRequest) *sliceReading {
	if request.Supplement != nil {
		return nil
	}
	reading := &sliceReading{now: coordinator.now}
	coordinator.slicedInput.start(request.Contract.Slot.QueryGroup, coordinator.now(), slotPeriod(ctx, request))
	last := coordinator.slicedInput.lastInput(request.Contract.Slot.QueryGroup)
	reading.unknownSize = last.series == 0 && last.bytes == 0
	reading.deepeningBefore = last.timeoutDeepening
	reading.deferred = last.deferred
	dimensions := last.dimensions
	if len(dimensions) == 0 {
		return reading
	}
	// A query cooldown's probe asks only whether the Query Group can be read
	// again: read whole, one request a query, not in the slices a memory
	// counts - each of those is one more request the cooldown is there to
	// stop, and a backend slow as a whole has every Query Group count some.
	// One whose slices were cut for their time (a shape cut by prefix), by a
	// read that had others answered, is too large to read whole, and is
	// asked for a slice of it first (askNoMore). So is one a probe has read
	// whole and heard time out: its retry and the probes after ask for a
	// slice, until a Slot of it completes.
	wholeFirst := request.QueryCooldownProbe && !last.wholeUnanswered
	if wholeFirst && !last.shape.ByPrefix() {
		return reading
	}
	// As many slices as the last read's input over a slice's limit with
	// nothing else of the Slot held (wholeSliceLimit), its
	// series over a slice's (sliceSeries), or - a read that ran out of
	// time - its time over the target, whichever asks for most: a Query
	// Group within its share may still be too large to read in one request.
	if tree := coordinator.shapeTree(request, last, reading); tree != nil {
		reading.noteStarting(tree)
		// The slices the Query Group was last read in, a slice that ran out
		// of time split among them; the count the shape started in is what
		// it falls back to once its kept splits are merged back.
		reading.tree, reading.dimensions = tree, dimensions
		reading.asked = max(last.slices, 1)
		return reading
	}
	if wholeFirst {
		// Its shape did not hold: read whole.
		return reading
	}
	coordinator.startInSlices(ctx, request, last, reading)
	return reading
}

// startInSlices starts a read in the slices its Query Group's memory counts,
// cut from the root: whole, its tree none, when it counts one.
func (coordinator *SlotExecutionCoordinator) startInSlices(ctx context.Context, request execution.SlotExecutionRequest, last slicedReading, reading *sliceReading) {
	dimensions, limit := last.dimensions, coordinator.wholeSliceLimit(last.consumers)
	leaves := max(slicesBySeries(last.series), slicesByTime(last.timedOutMillis), last.slices)
	if limit < ^uint64(0) && last.bytes > 0 {
		leaves = max(leaves, int((last.bytes+limit-1)/limit))
	}
	// The starting slices are cut on the dimension a read chose. A Query
	// Group no read delivered a series of - its read whole the provider
	// timed out - has no sample to choose by, and its first dimension is all
	// there is; any other with none chosen is read whole, and its sample
	// chooses.
	on, from := last.cut, last.cutFrom
	if !slices.Contains(dimensions, on.Dimension) {
		on, from = inputslice.Cut{}, ""
		if last.series == 0 && last.bytes == 0 {
			on, from = inputslice.FixedCut(dimensions[0]), observability.InputSliceCutOnFirstDimension
		}
	}
	if on.IsZero() {
		leaves = 1
	}
	// A cold start - the read whole ran out of time, no value of it ever
	// delivered - about to start in slices cut by the fixed alphabet for
	// want of any value: the values its provider lists cut it past a
	// dimension of one value instead, at their common prefix (015 C2 section
	// 4.9, (d)). A Query Group that read whole and answered none is read
	// whole again and asks nothing.
	if leaves > 1 && last.timedOutMillis > 0 && from == observability.InputSliceCutOnFirstDimension && last.series == 0 && last.bytes == 0 {
		if listed, values, ok := coordinator.listedCut(ctx, request, dimensions); ok {
			on, from = listed, observability.InputSliceCutOnListedValues
			if len(values) > 0 {
				reading.listed = &listedValues{dimension: listed.Dimension, values: values}
			}
		}
	}
	reading.plannedSliceMillis = last.timedOutMillis / uint64(max(leaves, 1))
	reading.asked = max(leaves, 1)
	if leaves <= 1 {
		return
	}
	tree, err := inputslice.NewCut(dimensions, min(leaves, inputslice.MaxLeaves-3), on)
	if err != nil {
		reading.listed = nil
		return
	}
	reading.tree, reading.dimensions, reading.cutFrom = tree, dimensions, from
	// Cut by its listed values: each starting slice holding few of them, the
	// first read before any value's bytes are known (015 C2 section 4.10).
	reading.refineListed(coordinator.sliceReadWidth(1))
	reading.noteStarting(tree)
}

// noteStarting keeps the leaves a read starts in from its memory.
func (reading *sliceReading) noteStarting(tree *inputslice.Tree) {
	reading.starting = make(map[int]bool)
	for _, leaf := range tree.Pending() {
		reading.starting[leaf.ID] = true
	}
}

// slicesDeferred is the slices of this Slot read last for the provider
// having timed them out the Slot before (sliceReading.deferred).
func (stream *streamedExecution) slicesDeferred() uint64 {
	if !stream.slicing() {
		return 0
	}
	return stream.slices.deferredRead
}

// sliceCutFrom is where the dimension this Slot's starting slices were cut
// on came from, empty for a Slot not started in slices counted.
func (stream *streamedExecution) sliceCutFrom() string {
	if !stream.slicing() {
		return ""
	}
	return stream.slices.cutFrom
}

// sliceDimension is the dimension this Slot's slices were cut on at their
// root, however they started, empty for a Slot read whole.
func (stream *streamedExecution) sliceDimension() string {
	if !stream.readInSlices() {
		return ""
	}
	stream.slices.treeMu.Lock()
	defer stream.slices.treeMu.Unlock()
	return stream.slices.tree.RootCut().Dimension
}

// cutOnNext is the dimension the next read's starting slices are cut on,
// and where it came from: the one this read's tree had its root split on;
// for a read whole, the one its sample splits most evenly; failing both, the
// one before carried, while it is one of the dimensions; and only failing
// that, for a read whole that ran out of time (timedOut, or the provider's,
// wholeTimedOut) before any series reached its sample, the first dimension
// - there is no sample to choose by, and read whole again it would run out
// again, every round.
func (reading *sliceReading) cutOnNext(slice *sliceRead, dimensions []string, before slicedReading, timedOut bool) (inputslice.Cut, string) {
	if reading.tree != nil && slices.Equal(reading.dimensions, dimensions) {
		if cut := reading.tree.RootCut(); !cut.IsZero() {
			return cut, observability.InputSliceCutOnRootSplit
		}
	}
	if reading.tree == nil && slices.Equal(reading.dimensions, dimensions) {
		if cut, ok := inputslice.BestCut(dimensions, slice.sample); ok {
			return cut, observability.InputSliceCutOnWholeSample
		}
	}
	if slices.Equal(before.dimensions, dimensions) && slices.Contains(dimensions, before.cut.Dimension) {
		return before.cut, before.cutFrom
	}
	if reading.tree == nil && len(slice.sample) == 0 && (timedOut || reading.wholeTimedOut) && len(dimensions) > 0 {
		return inputslice.FixedCut(dimensions[0]), observability.InputSliceCutOnFirstDimension
	}
	return inputslice.Cut{}, ""
}

// pending is the slices left to read, in the order to read them: the
// whole Query Group while no slice has been split off it; the tree's, the
// slices the provider timed out the Slot before (deferred) after the rest,
// and those let go for their size this Slot with no room to split them
// (deferForSize).
// A slice the provider times out with no slice read before it cannot be put
// on its size - the backend may be slow as a whole - and, read first again,
// never would be: read after the others, it is judged against them, as any
// slice is. Every reader of the order - the next slice, the reads ahead,
// the last - takes it from here, by leaf.
func (reading *sliceReading) pending() []inputslice.Leaf {
	if reading.tree == nil {
		return []inputslice.Leaf{{}}
	}
	// The order under treeMu with the tree: a slice let go for its size is
	// put last as the Slot reads (deferForSize).
	reading.treeMu.Lock()
	pending, deferred := reading.tree.Pending(), reading.deferred
	sizedLast := make(map[string]bool, len(reading.sizedLast))
	for digest := range reading.sizedLast {
		sizedLast[digest] = true
	}
	// A cold start cut by its listed values reads the slices holding the
	// fewest of them first until one lands: the bytes a value takes are known
	// from it, and the slices after are sized by them (015 C2 section 4.10).
	// Only until then: kept by the values' count after, the children of a
	// slice split before it is read would come before a slice read ahead and
	// push it past the reads ahead kept, let go and read again in pieces.
	if listed := reading.listed; listed != nil && listed.bytesPerValue == 0 {
		held := make(map[int]int, len(pending))
		for _, leaf := range pending {
			held[leaf.ID] = len(reading.tree.ValuesIn(leaf.ID, listed.dimension, listed.values))
		}
		slices.SortStableFunc(pending, func(left, right inputslice.Leaf) int { return held[left.ID] - held[right.ID] })
	}
	reading.treeMu.Unlock()
	if len(deferred) == 0 && len(sizedLast) == 0 {
		return pending
	}
	ordered := make([]inputslice.Leaf, 0, len(pending))
	var last []inputslice.Leaf
	for _, leaf := range pending {
		if digest := leaf.Slice.Digest(); deferred[digest] || sizedLast[digest] {
			last = append(last, leaf)
		} else {
			ordered = append(ordered, leaf)
		}
	}
	return append(ordered, last...)
}

// noteDegradedTimeout keeps the slice being read, which the provider timed
// out and which completes degraded, for the next Slot to read after the
// others (deferred).
func (reading *sliceReading) noteDegradedTimeout(slice *sliceRead) {
	if reading == nil || reading.tree == nil {
		return
	}
	if reading.degraded == nil {
		reading.degraded = make(map[string]bool)
	}
	reading.degraded[slice.leaf.Slice.Digest()] = true
}

// askNoMore has a cooldown's probe ask no more of its slices once one was not
// answered before any delivered a series: the slices left complete on what
// that one came back with, asked of no one, and the probe ends unanswered for
// one slow request a query, as one read whole does. A slice that delivered
// series says the Query Group can be read, and the probe reads on; one that
// holds none is answered at once by a backend that answers nothing else, and
// says nothing. On the stream judging its reads.
//
// Cut short by what a whole read timed out before it left of the window, a
// slice was not given the time to answer: the probe fails, and its retry asks
// for it again with a window of its own.
func (stream *streamedExecution) askNoMore(completion execution.QueryExecutionCompletion, cutShort bool) {
	reading := stream.slices
	if cutShort && reading.wholeHeard && stream.request.Operation == execution.OperationNormal {
		return
	}
	if !stream.request.QueryCooldownProbe || reading.tree == nil || reading.rest.Load() != nil || !unansweredCompletion(completion) {
		return
	}
	if !stream.probeDelivered() {
		reading.rest.Store(&completion)
	}
}

// probeDelivered is whether a slice this Slot read delivered series: what a
// cooldown's probe reads its slices one at a time for, none ahead, until one
// does.
func (stream *streamedExecution) probeDelivered() bool {
	stream.slices.treeMu.Lock()
	defer stream.slices.treeMu.Unlock()
	return stream.slices.delivered > 0
}

// completesOutOfTime is whether a slice that ran out of time completes the
// Slot without it rather than fail it: on its last attempt - the first failed
// and this is its retry - so a backend slow as a whole costs a round two
// attempts, completes it unanswered and is counted by the query cooldown,
// which counts the rounds completed (scheduler recordQueryAvailability).
// Failed, the round was asked again until its replay age ended, over every
// round due meanwhile, and counted by nothing.
func (stream *streamedExecution) completesOutOfTime() bool {
	return stream.readInSlices() && stream.request.Operation != execution.OperationNormal && stream.request.AttemptNo > 1
}

// attemptGoesOn is whether the window of a retry, a replay or a probe begins
// again as completion comes back: a slice answered with series, none before it
// out of time. A Query Group its backend answers slice by slice, over longer
// than a window, is read to its end; ended at one window it would leave the
// same slices, the last in order, unread every round.
func (stream *streamedExecution) attemptGoesOn(completion execution.QueryExecutionCompletion, timedOut bool) bool {
	stream.slices.outOfTime = stream.slices.outOfTime || timedOut
	return stream.request.Operation != execution.OperationNormal && !stream.slices.outOfTime && deliveredSeries(completion)
}

// askAgainOutOfTime lets go what a slice that ran out of the last attempt's
// window read and asks for it once more: past the window it is asked of no
// one and completes as out of budget (execution.QueryExecutionRequest.
// AttemptStartedAt), with the slices left after it.
func (stream *streamedExecution) askAgainOutOfTime(leaf inputslice.Leaf) bool {
	reading := stream.slices
	if !stream.completesOutOfTime() || reading.askedAgain[leaf.ID] {
		return false
	}
	if reading.askedAgain == nil {
		reading.askedAgain = map[int]bool{}
	}
	reading.askedAgain[leaf.ID] = true
	stream.abandonSlice()
	return true
}

// deliveredSeries is whether a query of completion delivered a series.
func deliveredSeries(completion execution.QueryExecutionCompletion) bool {
	return slices.ContainsFunc(completion.PhysicalQueries, func(query execution.PhysicalQueryCompletion) bool { return query.Delivery.Series > 0 })
}

// notAskedCompletion is whether completion is of a read asked of no one: its
// attempt's window had passed (EXECUTION_BUDGET_EXHAUSTED).
func notAskedCompletion(completion execution.QueryExecutionCompletion) bool {
	return unansweredCompletion(completion) &&
		!slices.ContainsFunc(completion.PhysicalQueries, func(query execution.PhysicalQueryCompletion) bool { return len(query.RouteFacts.Attempts) > 0 }) &&
		slices.ContainsFunc(completion.CompletionBindings, func(binding execution.NamedInputBinding) bool {
			return binding.ReasonCode == execution.ReasonCode(contract.ReasonExecutionBudgetExhausted)
		})
}

// cutShortCompletion is whether a query of completion was still out when its
// deadline ended it: its time is at least what the read takes.
func cutShortCompletion(completion execution.QueryExecutionCompletion) bool {
	return slices.ContainsFunc(completion.PhysicalQueries, func(query execution.PhysicalQueryCompletion) bool {
		return query.Completeness == execution.CompletenessUnavailable &&
			slices.ContainsFunc(query.RouteFacts.Attempts, func(attempt execution.RouteAttemptFact) bool {
				return attempt.Request != nil && attempt.Request.TimeoutSource == observability.QueryTimeoutSourceDeadlinePassed
			})
	})
}

// probeInSlices has a cooldown's probe whose read of the whole Query Group the
// provider timed out go on in slices, in the same Slot: a Query Group too
// large to read whole times out so however well the provider is, and a probe
// that ends there keeps it in the cooldown for good - after a restart above
// all, when nothing here remembers that it is read in slices. One of its size
// known, and small, is timed out by a backend slow as a whole: it ends here.
// The first slice says which it is (askNoMore).
func (coordinator *SlotExecutionCoordinator) probeInSlices(ctx context.Context, stream *streamedExecution, whole execution.QueryExecutionCompletion, took uint64) bool {
	reading := stream.slices
	if !stream.request.QueryCooldownProbe || stream.cooldownHeld() || reading == nil || reading.tree != nil || reading.unsliceable {
		return false
	}
	dimensions, err := stream.sliceDimensions()
	if err != nil || len(dimensions) == 0 {
		return false
	}
	last := coordinator.slicedInput.lastInput(stream.request.Contract.Slot.QueryGroup)
	if !reading.unknownSize && last.timedOutMillis == 0 && last.slices < 2 {
		return false
	}
	last.dimensions, last.timedOutMillis = dimensions, max(last.timedOutMillis, took)
	if coordinator.startInSlices(ctx, stream.request, last, reading); reading.tree == nil {
		return false
	}
	stream.abandonSlice()
	stream.hearLetGo(whole)
	reading.wholeHeard = true
	return true
}

// hearLetGo counts what a read the provider timed out says of the backend,
// the read let go for its slices to be read in its place: they answer for
// themselves, and where none delivers a series, this is why.
func (stream *streamedExecution) hearLetGo(completion execution.QueryExecutionCompletion) {
	physical := classifiedPhysicalCompletions(completion.PhysicalQueries)
	stream.addShared(func() {
		stream.queryEvidence.observeSlices(false)
		// An input of its other than the primary is read again with the
		// slices: whether the round is judged without it is theirs to say.
		dependency := stream.queryEvidence.dependencyMayAnswer
		defer func() { stream.queryEvidence.dependencyMayAnswer = dependency }()
		for _, binding := range completion.CompletionBindings {
			if item, ok := physical[binding.Provenance.PhysicalQuery]; ok {
				stream.queryEvidence.observe(binding, item.PhysicalQueryCompletion, false, item.sourceBackend)
			}
		}
	})
}

// askSlice reads a slice of the Slot, or the whole of it, on this stream; one
// the Slot asks no more (askNoMore) completes on what the ones it asked came
// back with.
func (stream *streamedExecution) askSlice(ctx context.Context, request execution.QueryExecutionRequest, leaf inputslice.Leaf) (execution.QueryExecutionCompletion, error) {
	if stream.slicing() {
		if rest := stream.slices.rest.Load(); rest != nil {
			return *rest, stream.Begin(ctx, stream.header)
		}
	}
	stream.slices.noteAsked(leaf)
	completion, err := stream.coordinator.ports.Query.Execute(ctx, request, stream)
	stream.slices.noteBack(leaf, completion, err)
	return completion, err
}

// splitSlice lets the slice being read go and splits it, the children read
// in its place. The first split of a Slot read whole makes the tree, on the
// dimensions every physical query of the Slot groups by. It returns why the
// Slot cannot be read in slices when it cannot: no dimension to split on
// (execution.InputSliceUnsupportedError), or a slice that splitting cannot
// make fit (inputslice.ErrValueConcentrated).
func (stream *streamedExecution) splitSlice(leaf inputslice.Leaf) error {
	return stream.splitSliceAs(leaf, false)
}

// splitSliceKept is splitSlice for a slice split for its time: the split is
// kept in the Query Group's shape, for its next Slot to be read split too
// (inputslice.Tree.SplitKept).
func (stream *streamedExecution) splitSliceKept(leaf inputslice.Leaf) error {
	return stream.splitSliceAs(leaf, true)
}

func (stream *streamedExecution) splitSliceAs(leaf inputslice.Leaf, kept bool) error {
	stream.splitSample = stream.abandonSlice()
	return stream.splitLeaf(leaf, kept, stream.splitSample)
}

// splitLeaf splits leaf by sample, its read let go: what splitSliceAs makes
// of the slice it lets go, and what a slice held for the slices out to land
// is split by again, by the sample its read was let go with, its consumer
// reading another (judgeLanded). Only the slices it touches, shared by the
// Slot's streams, and the tree: none of the stream's own slice.
func (stream *streamedExecution) splitLeaf(leaf inputslice.Leaf, kept bool, sample inputslice.Sample) error {
	reading := stream.slices
	if !kept && reading.starting[leaf.ID] {
		reading.startDiscarded = true
	}
	if reading.tree == nil {
		dimensions, err := stream.sliceDimensions()
		if err != nil {
			return err
		}
		tree, err := inputslice.New(dimensions, 1, "")
		if err != nil {
			return err
		}
		reading.tree, reading.dimensions = tree, dimensions
		// The root is cut by the cut its sample makes (inputslice.BestCut):
		// the dimension and the classes that split its series most evenly.
		// That cut is what this Slot's retry and the Slot after it start in
		// (RootCut, NewCut), the same root slices unless a shape compacted
		// for the next read folded them (015 C2 section 4.9): nothing holds
		// to a slice but the estimates and the order carried by its digest -
		// the markers are a Plan's, first-seen is not judged in slices, a
		// replay is a read ahead within the Slot. Only with no sample to cut
		// by is the first dimension cut by the fixed alphabet, and the row
		// says so (first_dimension_fallback).
		if cut, ok := inputslice.BestCut(dimensions, sample); ok {
			// A read whole split for its time is cut by prefix on the
			// dimension the sample chose, as every tree split for its time
			// is (015 C2 section 4.8): the sample of a read cut short is of
			// the start of its stream, which only the values' ends sample
			// evenly, and the time is no size to cut the ends by.
			if kept {
				cut = inputslice.PrefixCutOn(cut)
			}
			if _, err := tree.SplitCut(tree.Pending()[0].ID, cut); err != nil {
				return fmt.Errorf("alarmd worker: split input slice: %w", err)
			}
			return nil
		}
		reading.cutFrom = observability.InputSliceCutOnFirstDimension
		leaf, sample = tree.Pending()[0], nil
	}
	// A slice the Slot started in, let go for its size, is split for the
	// next Slot too (inputslice.Tree.SplitSized): started there again, it
	// would be let go again, every round.
	split := reading.tree.Split
	switch {
	case kept:
		split = reading.tree.SplitKept
	case reading.starting[leaf.ID]:
		split, reading.sizedSplit = reading.tree.SplitSized, true
	}
	reading.treeMu.Lock()
	_, err := split(leaf.ID, sample)
	// No room for it in a tree cut by prefix: room is made by the slices this
	// read read empty, for a slice let go for its size as for one split for
	// its time (015 C2 section 4.9); with none, a slice let go for its size is
	// read last in this read (judgeSliceRead, deferForSize).
	if reading.makeRoom(err) {
		if _, err = split(leaf.ID, sample); err == nil && !kept {
			reading.roomMadeForSize++
		}
	}
	switched := reading.tree.Switched()
	reading.treeMu.Unlock()
	if err != nil {
		return fmt.Errorf("alarmd worker: split input slice: %w", err)
	}
	if switched && reading.switchCut.IsZero() {
		// The cut the Query Group's next Slot starts in from its root: the
		// one this slice's sample makes of the end of the values, or, with
		// none, the end of its own dimension by the fixed classes.
		if cut, ok := inputslice.BestCut(reading.dimensions, sample); ok {
			reading.switchCut = cut
		} else {
			reading.switchCut = inputslice.SuffixCut(reading.dimensions[0])
		}
	}
	return nil
}

// sliceFinish is what the slice read last completed with, which the Slot
// finishes on (finishSlices): its completion and completion bindings, its
// prepared series - absence is decided after them - and whether its own
// series took the Slot past its budget, the replacement having answered
// every Plan not passed. set is whether that slice completed.
type sliceFinish struct {
	set        bool
	completion execution.QueryExecutionCompletion
	bindings   map[struct {
		consumer    execution.ConsumerRef
		requirement execution.RequirementID
	}]execution.NamedInputBinding
	prepared []preparedSeries
	replaced bool
}

// finishSlices is the Slot's step once every slice of it is read: what needs
// every series - the exact sets of the Plans no slice held a series of,
// absence, the Plans without series - on what the slice read last completed
// with, and then the no-data partition reported. The Slot's step and not a
// slice's: which slice is read last is the reading's to know, not the
// slice's own. A Slot read whole - one read, no tree - is finished here too,
// its exact sets validated as it completed.
func (stream *streamedExecution) finishSlices(ctx context.Context) error {
	finish := stream.slices.finish
	stream.slices.finish = sliceFinish{}
	if !finish.set {
		return errors.New("alarmd worker: a Slot read in slices finished without the slice read last")
	}
	// A Slot read whole validated them as it completed, before anything
	// was loaded or evaluated.
	if stream.readInSlices() {
		if err := stream.validateCompletionOnlyPlans(finish.bindings, finish.completion.PhysicalQueries); err != nil {
			return err
		}
	}
	if !finish.replaced {
		err := stream.finishEvaluation(ctx, finish.completion, finish.prepared)
		if _, err := stream.replaceBeyondSlotBudget(ctx, err); err != nil {
			return err
		}
	}
	stream.observeFinished(ctx)
	return nil
}

// landSliceRead counts the slice just completed as landed and reports
// whether it was the last.
func (reading *sliceReading) landSliceRead(slice *sliceRead, leaf inputslice.Leaf) bool {
	reading.read += slice.input
	reading.seriesRead += slice.series
	if reading.tree == nil {
		return true
	}
	reading.treeMu.Lock()
	defer reading.treeMu.Unlock()
	_ = reading.tree.Land(leaf.ID)
	if reading.deferred[leaf.Slice.Digest()] {
		reading.deferredRead++
	}
	reading.index++
	return len(reading.tree.Pending()) == 0
}

// noteSliceCompletion counts a slice that completed, and whether the
// provider answered its target missing for every physical query of it.
func (reading *sliceReading) noteSliceCompletion(completion execution.QueryExecutionCompletion) {
	reading.readSlices++
	if targetMissingCompletion(completion) {
		reading.targetMissingSlices++
	}
}

// foundEmpty is whether the Slot's slices, every one answered whole, held no
// series, for a Query Group none is known of, and it can be read whole: that
// takes no longer than they did together. No series alone does not say so - an
// aggregation past its threshold delivers none of the millions it reads (015 C2
// section 4.1). A slice answered in part says nothing of what it left out, and
// is short as one not answered is.
func (reading *sliceReading) foundEmpty() bool {
	return reading.unknownSize && reading.seriesRead == 0 && reading.read == 0 && reading.shortSlices == 0 &&
		slicesByTime(reading.queryMillis) <= 1
}

// everySliceTargetMissing is whether every slice the Slot read completed
// with its target missing.
func (reading *sliceReading) everySliceTargetMissing() bool {
	return reading.readSlices > 0 && reading.targetMissingSlices == reading.readSlices
}

// unansweredCompletion is whether no physical query of completion was
// answered: each UNAVAILABLE, whatever for.
func unansweredCompletion(completion execution.QueryExecutionCompletion) bool {
	return len(completion.PhysicalQueries) > 0 && !slices.ContainsFunc(completion.PhysicalQueries, func(query execution.PhysicalQueryCompletion) bool {
		return query.Completeness != execution.CompletenessUnavailable
	})
}

// targetMissingCompletion is whether the provider answered every physical
// query of completion with its target missing: UNAVAILABLE, attributed
// QUERY_TARGET_MISSING (access/uq's SPACE_TABLE_ID_FIELD_IS_NOT_EXISTS with
// no series).
func targetMissingCompletion(completion execution.QueryExecutionCompletion) bool {
	if len(completion.PhysicalQueries) == 0 {
		return false
	}
	for _, item := range completion.PhysicalQueries {
		if item.Completeness != execution.CompletenessUnavailable {
			return false
		}
		if code, _ := physicalFailureReason(item.RouteFacts); code != execution.ReasonCode(contract.ReasonQueryTargetMissing) {
			return false
		}
	}
	return true
}

// rememberSlotInput keeps what this Slot read, for the next Slot of its
// Query Group on this replica to count its first slices from: the bytes and
// series its slices held in all, the dimensions it split on, and, for a read
// that ran out of time (timedOut), the time its queries took. A read that
// ran out keeps the series the Query Group's read before held, where it read
// fewer: it did not read them all.
func (coordinator *SlotExecutionCoordinator) rememberSlotInput(request execution.SlotExecutionRequest, stream *streamedExecution, timedOut bool) {
	if !stream.slicing() {
		return
	}
	reading := stream.slices
	dimensions := reading.dimensions
	// What the Query Group is sliced on now, by its header: the dimensions
	// it would be split on when read whole, and the ones a shape is held to.
	current, sliceable := stream.sliceDimensions()
	if sliceable == nil && (len(dimensions) == 0 || !slices.Equal(current, dimensions)) {
		dimensions = current
	}
	before := coordinator.slicedInput.lastInput(request.Contract.Slot.QueryGroup)
	remembered := slicedReading{bytes: reading.read, series: reading.seriesRead, dimensions: dimensions,
		revision: request.Contract.QueryRevision}
	remembered.cut, remembered.cutFrom = reading.cutOnNext(&stream.slice, dimensions, before, timedOut)
	remembered.deferred = reading.degraded
	// The k its slices were consumed with, one on its own stream; a Slot
	// read whole says nothing of it and keeps the one before.
	remembered.consumers = before.consumers
	if reading.tree != nil {
		remembered.consumers = max(reading.consumers, 1)
	}
	if timedOut {
		remembered.bytes = max(remembered.bytes, before.bytes)
		remembered.series = max(remembered.series, before.series)
		remembered.slices = before.slices
		// A read that ran out of time keeps the shape it started in, unless
		// the slice that ran out is put on its size: then the tree it was
		// read in, that slice split too (keepTimedOutSplit), is the Query
		// Group's next, a Slot that failed so read a level deeper each time
		// it is read again - its retry too, as a retry after a read out of
		// time in slices counted is read in more of them (slicesByTime) -
		// until it completes or grows past a starting tree's leaves.
		remembered.shape, remembered.shapeQuickRounds = before.shape, before.shapeQuickRounds
		remembered.shapeSizedRounds, remembered.history = before.shapeSizedRounds, before.history
		remembered.timeoutDeepening = before.timeoutDeepening
		if reading.deepenedForTimeout() {
			remembered.timeoutDeepening++
		}
		remembered.leafSeries, remembered.seriesMicros = before.leafSeries, before.seriesMicros
		// A read that failed read none of its slices to the end: what the
		// one before deferred is deferred still, with what this one did.
		for digest := range before.deferred {
			if remembered.deferred == nil {
				remembered.deferred = make(map[string]bool)
			}
			remembered.deferred[digest] = true
		}
		if remembered.revision != before.revision {
			remembered.shape, remembered.history = inputslice.Shape{}, nil
		}
		// A tree that switched from prefix keeps, for the retry, the shape it
		// started in with the splits this Slot made for the provider's
		// timeouts, the switch left out (inputslice.Tree.ShapeUnswitched):
		// the same root slices (inputslice.Tree.RootCut), leaves cut by
		// prefix alone, switched again at the same slice. Only a Slot that
		// completes leaves it for a tree cut from the end. Kept as it
		// started, a Slot that timed out a level deeper and switched each
		// time would start in the same leaves every time, and never be read
		// (015 C2 section 4.9). A tree cut by prefix keeps the split this Slot made in place of the
		// slice the provider timed out (splitsOnTimeout) even when the split
		// of its child that failed the Slot was refused: a split by prefix is
		// of up to 41 leaves, and the two of one Slot pass the leaves a tree
		// may have far sooner than a split of the end's five - lost with the
		// refused one, the Query Group would split the same slice the same
		// way every Slot and never come out of it.
		keep := reading.keptOnFailure || reading.timeoutSplit && reading.tree != nil && reading.tree.ByPrefix()
		if reading.tree != nil {
			// Read in slices, it is asked in slices again, however it ended:
			// the time it was cut for stands until a Slot completes. Dropped
			// here, the next is read whole, times out, is cut the same way
			// and runs out of its window the same way, for good.
			remembered.timedOutMillis = before.timedOutMillis
			remembered.wholeUnanswered = before.wholeUnanswered || reading.wholeHeard
			if reading.wholeHeard {
				remembered.timedOutMillis = max(remembered.timedOutMillis, 2*sliceQueryTargetMillis)
			}
			if !keep && !stream.cooldownHeld() {
				coordinator.shapeCutShort(reading, before, current, sliceable == nil, &remembered)
			}
		}
		if keep {
			remembered.shape, remembered.shapeQuickRounds = coordinator.shapeOnFailure(reading), 0
			// What its nodes carried goes on with the shape kept, and a split
			// this Slot made for a slice the provider timed out is judged the
			// Slot after against the time it ran out after, as it is when a
			// Slot completes (inputslice.Tree.KeptHistory): cleared, a split
			// of no help would not be taken back, nor a mark kept.
			remembered.history = nil
			if !remembered.shape.IsZero() {
				remembered.history = reading.tree.KeptHistory(reading.timeoutSplitReads(), before.history)
			}
		}
		// The time slices the next read only when the provider said the
		// read ran out (timedOutByProvider) and it is put on the slice's size
		// (timedOutForSize, as a slice is split for it), or the Query Group's
		// size is not known yet - its first read. A backend slow as a whole
		// times out a small Query Group as it does a large one, and slicing
		// for it would read the same slow answer once a slice; a read
		// alarmd's deadline ended says only that the window was short.
		if reading.timedOutByProvider && (reading.timedOutForSize(&stream.slice, reading.timedOutTook, stream.cooldownHeld()) || before.series == 0 && before.bytes == 0) {
			remembered.timedOutMillis = reading.queryMillis
		}
	} else {
		// The slices this read was read in are what the next starts in at
		// least, one fewer after sliceDecayRounds quick reads in a row.
		slices := max(reading.asked, 1)
		quick := true
		for _, took := range reading.sliceMillis {
			quick = quick && took < sliceQueryTargetMillis/2
		}
		remembered.slices = slices
		// A Query Group of unknown size the provider timed out read whole
		// completed degraded, and is read in slices by that time next
		// (providerTimeout).
		remembered.timedOutMillis = reading.learnedMillis
		// A read whole the provider timed out read nothing: it keeps the
		// size the read before saw, as a read that failed does, so a Query
		// Group known large is still read in slices next, on the dimension
		// chosen above, and one known small whole.
		if reading.wholeTimedOut {
			remembered.bytes = max(remembered.bytes, before.bytes)
			remembered.series = max(remembered.series, before.series)
		}
		if reading.tree != nil && reading.tree.ByPrefix() && reading.timeoutSplit {
			remembered.timeoutDeepening = before.timeoutDeepening + 1
		}
		switch {
		case reading.tree != nil && reading.foundEmpty():
			// The time it was cut for was its backend's, and is over: it is read
			// whole next rather than a slice fewer a round.
			slices, remembered.slices = 1, 1
			reading.shape.merged = reading.shape.started
		case reading.tree != nil && reading.tree.Switched():
			// A tree cut by prefix a slice of which was let go for its size:
			// its shape dropped, the next Slot cut from the end of the values
			// from its root, by the cut the sample of that slice makes
			// (015 C2 section 4.8).
			reading.shape.switched = true
			if !reading.switchCut.IsZero() {
				remembered.cut, remembered.cutFrom = reading.switchCut, observability.InputSliceCutOnSwitchedToSuffix
			}
		case reading.tree != nil && reading.tree.ByPrefix():
			remembered.shape, remembered.history = coordinator.shapeAfterPrefix(reading, before, current, sliceable == nil, stream.cooldownHeld())
		default:
			remembered.shape, remembered.shapeQuickRounds = coordinator.shapeAfter(reading, before, current, sliceable == nil)
			remembered.shape, remembered.shapeSizedRounds = reading.sizedDecay(remembered.shape, before, coordinator.wholeSliceLimit(max(reading.consumers, 1)))
		}
		if !remembered.shape.IsZero() && reading.seriesRead > 0 {
			remembered.leafSeries = reading.leafSeries
			remembered.seriesMicros = reading.queryMillis * 1000 / reading.seriesRead
		}
		if remembered.shape.IsZero() {
			if quick && slices > 1 {
				remembered.quickRounds = before.quickRounds + 1
			}
			if remembered.quickRounds >= sliceDecayRounds {
				remembered.slices, remembered.quickRounds = slices-1, 0
			}
		}
	}
	coordinator.slicedInput.remember(request.Contract.Slot.QueryGroup, remembered)
}

// InputSliceRefusal names why a Slot that has to be read in slices cannot be,
// when err says so: the store, the query or a dimension it cannot be sliced
// on (INPUT_SLICE_UNSUPPORTED), a split the tree has no leaves left for
// (INPUT_SLICE_LEAVES_EXHAUSTED: the Slot's size against the slice limit,
// not its values), or values no slice can hold
// (INPUT_SLICE_VALUE_CONCENTRATED).
func InputSliceRefusal(err error) (string, bool) {
	if _, unsupported := execution.InputSliceUnsupportedOf(err); unsupported {
		return contract.ReasonInputSliceUnsupported, true
	}
	var concentrated *inputslice.ValueConcentratedError
	if errors.As(err, &concentrated) && concentrated.Reason == inputslice.ReasonMaxLeaves {
		return contract.ReasonInputSliceLeavesExhausted, true
	}
	if errors.Is(err, inputslice.ErrValueConcentrated) {
		return contract.ReasonInputSliceValueConcentrated, true
	}
	var tooLong *inputSliceQueryTooLongError
	if errors.As(err, &tooLong) {
		return contract.ReasonInputSliceQueryTooLong, true
	}
	return "", false
}

// slicesRead and slicesDiscarded are the completion row's counts of how the
// Slot's input was read.
func (stream *streamedExecution) slicesRead() uint64 {
	if !stream.slicing() {
		return 0
	}
	if stream.slices.tree == nil {
		return 1
	}
	return uint64(stream.slices.index)
}

// slicesShort is the slices of the Slot a query of answered short of whole.
func (stream *streamedExecution) slicesShort() uint64 {
	if !stream.readInSlices() {
		return 0
	}
	return stream.slices.shortSlices
}

// everySliceLanded fails a Slot about to complete with a slice of its tree
// not read: together its slices are its input, so one left out is series
// nothing says were not judged. A slice read short is said, by its completion
// (slicesShort); this is one no read answered for at all.
func (stream *streamedExecution) everySliceLanded() error {
	if !stream.readInSlices() {
		return nil
	}
	stream.slices.treeMu.Lock()
	defer stream.slices.treeMu.Unlock()
	if left := len(stream.slices.tree.Pending()); left > 0 {
		return fmt.Errorf("alarmd worker: %d of the Slot's input slices left unread", left)
	}
	return nil
}

func (stream *streamedExecution) slicesDiscarded() uint64 {
	if !stream.slicing() || stream.slices.tree == nil {
		return 0
	}
	return uint64(stream.slices.tree.Discarded())
}

// sliceCeilingFactor is how many times its first slice's windows a Slot's
// deadline may move: once for each slice read and each let go, at most
// 2*K_max-1 - every query's round trips when the tree is as split as it may
// be. One for a Slot read whole.
func (stream *streamedExecution) sliceCeilingFactor() uint64 {
	if !stream.slicing() || stream.slices.tree == nil {
		return 1
	}
	stream.slices.treeMu.Lock()
	defer stream.slices.treeMu.Unlock()
	return min(uint64(stream.slices.tree.Leaves()+stream.slices.tree.Discarded()), 2*inputslice.MaxLeaves-1)
}

// sliceQueryTooLong is a slice whose read the store refused as longer than
// it takes: the slice's conditions made the query so, and the Slot cannot
// be read in that slice (INPUT_SLICE_QUERY_TOO_LONG). A read of the whole
// Query Group refused so is the query's own length, and stays the query's
// rejection.
func sliceQueryTooLong(slice execution.InputSlice, completion execution.QueryExecutionCompletion) error {
	if slice.IsZero() {
		return nil
	}
	for _, query := range completion.PhysicalQueries {
		for _, attempt := range query.RouteFacts.Attempts {
			if attempt.Rejection != nil && attempt.Rejection.Class == execution.RejectionClassQueryTooLong {
				return &inputSliceQueryTooLongError{bytes: slice.ConditionBytes()}
			}
		}
	}
	return nil
}

// inputSliceQueryTooLongError is a slice whose conditions, of bytes bytes,
// made its query longer than the store takes.
type inputSliceQueryTooLongError struct{ bytes int }

func (err *inputSliceQueryTooLongError) Error() string {
	return fmt.Sprintf("alarmd worker: the store refused an input slice's query as too long (the slice's conditions are %d bytes)", err.bytes)
}

// unsliceableShareRefusal is a Slot that could not be sliced refused by its
// share: the share's refusal, its facts and its finalization as they are
// (DeterministicShareRefusal), named for why the Slot was read whole
// (INPUT_SLICE_UNSUPPORTED with the reason on the query failure line).
type unsliceableShareRefusal struct {
	unsupported execution.InputSliceUnsupportedError
	share       error
}

func (err *unsliceableShareRefusal) Error() string {
	return err.unsupported.Error() + ", read whole: " + err.share.Error()
}

func (err *unsliceableShareRefusal) Unwrap() []error {
	return []error{&err.unsupported, err.share}
}

// nameUnsliceableRefusal is err, a refusal of the input the Slot is
// reading, named for why the Slot was read whole when it could not be
// sliced and its share refused it.
func (stream *streamedExecution) nameUnsliceableRefusal(err error) error {
	var exceeded *provisionalBudgetExceededError
	if !stream.slicing() || !stream.slices.unsliceable || !errors.As(err, &exceeded) || !exceeded.share {
		return err
	}
	return &unsliceableShareRefusal{unsupported: execution.InputSliceUnsupportedError{Reason: stream.slices.unsupported}, share: err}
}

// finalSliceRefusal is err, a Slot whose slices no split separates
// (INPUT_SLICE_VALUE_CONCENTRATED, INPUT_SLICE_LEAVES_EXHAUSTED) or whose slice the store will not take
// (INPUT_SLICE_QUERY_TOO_LONG), as the deterministic refusal the scheduler
// finalizes a Slot on, the way it does one past its share: the same window
// read again splits the same way and is refused the same way, and every
// retry reads the slices landed before it again. Its code and why stay on
// the refusal (execution.ShareRefusal Reason and Detail). Any other error
// is err.
func (stream *streamedExecution) finalSliceRefusal(err error) error {
	word, sliced := InputSliceRefusal(err)
	if !sliced || word == contract.ReasonInputSliceUnsupported || !stream.slicing() {
		return err
	}
	refusal := execution.ShareRefusal{Phase: "input_slice", OwnUsedBytes: stream.slices.read,
		LimitBytes: stream.coordinator.qgShareBytes(), Reason: word}
	var concentrated *inputslice.ValueConcentratedError
	var tooLong *inputSliceQueryTooLongError
	switch {
	case errors.As(err, &concentrated):
		refusal.Detail = concentrated.Reason + " on " + concentrated.Dimension
	case errors.As(err, &tooLong):
		refusal.Detail = fmt.Sprintf("conditions of %d bytes", tooLong.bytes)
	}
	return &finalSliceRefusalError{err: err, refusal: refusal}
}

// finalSliceRefusalError is a slice refusal the scheduler finalizes on.
type finalSliceRefusalError struct {
	err     error
	refusal execution.ShareRefusal
}

func (err *finalSliceRefusalError) Error() string { return err.err.Error() }

func (err *finalSliceRefusalError) Unwrap() error { return err.err }

func (err *finalSliceRefusalError) DeterministicShareRefusal() (execution.ShareRefusal, bool) {
	return err.refusal, true
}

// sliceAttemptFacts is what this attempt read in slices, for its line when
// it fails (observability.SliceAttemptFacts): the slices it read, the
// timeouts it split and the Slots in a row cut deeper for one, the slices it
// started in, and the last slice the provider timed out, its conditions cut
// to observability.TimedOutSliceMaxBytes. None for a Slot not read in slices.
func (stream *streamedExecution) sliceAttemptFacts() *observability.SliceAttemptFacts {
	if !stream.slicing() || stream.slices.tree == nil {
		return nil
	}
	reading := stream.slices
	facts := &observability.SliceAttemptFacts{InputSlices: stream.slicesRead(),
		InputSliceTimeouts: stream.sliceTimeoutsSplit(), InputSliceTimeoutDeepening: stream.sliceTimeoutDeepening(),
		ShapeLeaves: uint64(len(reading.starting))}
	if len(reading.timedOutSlice.Conditions) != 0 {
		parts := make([]string, 0, len(reading.timedOutSlice.Conditions))
		for _, condition := range reading.timedOutSlice.Conditions {
			op := "req"
			if condition.Negated {
				op = "nreq"
			}
			parts = append(parts, condition.Dimension+" "+op+" "+condition.Pattern)
		}
		text := strings.Join(parts, "; ")
		facts.TimedOutSliceBytes = len(text)
		if len(text) > observability.TimedOutSliceMaxBytes {
			cut := observability.TimedOutSliceMaxBytes
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
			text, facts.TimedOutSliceTruncated = text[:cut], true
		}
		facts.TimedOutSlice = text
	}
	return facts
}

// sliceAttemptError is a failed attempt's error with what it read in slices
// (observability.SliceAttemptFacts); its text and its chain are the error's.
type sliceAttemptError struct {
	err   error
	facts *observability.SliceAttemptFacts
}

func (err *sliceAttemptError) Error() string { return err.err.Error() }

func (err *sliceAttemptError) Unwrap() error { return err.err }

// SliceAttemptOf is what a failed attempt of a Slot read in slices read, when
// err is its error (observability.SliceAttemptFacts); nil otherwise.
func SliceAttemptOf(err error) *observability.SliceAttemptFacts {
	var attempt *sliceAttemptError
	if errors.As(err, &attempt) {
		return attempt.facts
	}
	return nil
}
