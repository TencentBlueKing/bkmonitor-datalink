// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeruntime

import (
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
)

// Progress is how far cluster's topic has been read for queryGroup (realtimeperiod.TopicProgress): the shared reader's
// progress, but for a group taken over while it read ahead, each partition its catch-up has not read up to where the
// group registered is the catch-up's - never caught up - and every coverage gap the catch-up left the group is carried
// in beside the reader's own (016 B6 section 3). known is false while no reader reads the topic, and for a group not
// on it: one held and still reading its Plan or priming its tenant - its buckets perhaps held - has been handed none of
// the topic's points, and its period closes by the clock, never whole by the watermark of a group reading ahead.
func (runtime *Runtime) Progress(queryGroup execution.QueryGroupIdentity, cluster, topic string) (
	map[int32]realtimeinput.PartitionProgress, bool) {
	runtime.mu.Lock()
	read := runtime.topics[topicKey{cluster: cluster, topic: topic}]
	runtime.mu.Unlock()
	if read == nil {
		return nil, false
	}
	shared := read.shared.Load()
	if shared == nil {
		return nil, false
	}
	now := runtime.config.Now()
	partitions := shared.Progress(now, runtime.config.Freshness)
	for _, group := range read.groups.Load().groups {
		if group.queryGroup == queryGroup {
			return group.progress(partitions, now, runtime.config.Freshness), true
		}
	}
	return nil, false
}

// progress is the shared reader's progress as group reads it: of every partition, or of a piece of a group split by
// salt, of the partitions it reads alone (heldGroup.partitions) - one the shared reader has not placed yet listed and
// not placed, so its periods wait for it - and another's lag never holding its periods back.
func (group *heldGroup) progress(shared map[int32]realtimeinput.PartitionProgress, now time.Time, freshness time.Duration) map[int32]realtimeinput.PartitionProgress {
	out := make(map[int32]realtimeinput.PartitionProgress, len(shared))
	own := group.partitions()
	if own == nil {
		for partition, progress := range shared {
			out[partition] = progress
		}
	} else {
		for _, partition := range own {
			out[partition] = shared[partition]
		}
	}
	reads := func(partition int32) bool {
		_, read := out[partition]
		return read
	}
	carry := func(gaps map[int32][]realtimeinput.CoverageGap) {
		for partition, list := range gaps {
			if !reads(partition) {
				continue
			}
			progress := out[partition]
			progress.Carried = append(append([]realtimeinput.CoverageGap(nil), progress.Carried...), list...)
			out[partition] = progress
		}
	}
	carryDecode := func(gaps map[int32][]realtimeinput.CoverageGap) {
		for partition, list := range gaps {
			if !reads(partition) {
				continue
			}
			progress := out[partition]
			progress.DecodeGaps = append(append([]realtimeinput.CoverageGap(nil), progress.DecodeGaps...), list...)
			out[partition] = progress
		}
	}
	if caught := group.catchUp; caught != nil {
		caught.mu.Lock()
		switch {
		case caught.ended:
		case caught.stops == nil:
			// Registering: nothing the shared reader read is the group's yet.
			for partition, progress := range out {
				progress.Ready, progress.CaughtUp = false, false
				out[partition] = progress
			}
		default:
			var results map[int32]realtimeinput.CatchUpResult
			var reading map[int32]realtimeinput.PartitionProgress
			if caught.reader != nil {
				results, reading = caught.reader.CatchUp(), caught.reader.Progress(now, freshness)
			}
			for partition := range caught.stops {
				if _, finished := results[partition]; finished || !reads(partition) {
					continue
				}
				// Still read by the catch-up: behind, never caught up. Waiting its turn, the catch-up has read nothing,
				// and the partition is the zero progress - not placed.
				progress := reading[partition]
				progress.CaughtUp = false
				out[partition] = progress
			}
			carry(caught.gaps(results, reading))
			carryDecode(decodeGaps(results, reading))
		}
		caught.mu.Unlock()
	}
	group.mu.Lock()
	carry(group.carried)
	carryDecode(group.carriedDecode)
	group.mu.Unlock()
	return out
}

// gaps is what the catch-up could not read of each partition it finished: the data its partition no longer held where
// it was placed, and for a partition it failed, from the latest event time it handed over - from its start, none
// handed over - to the latest the shared reader had handed over as the group registered and L, the latest its rows could
// be dated: a row ahead of its message says no more than the message (realtimeinput.PartitionProgress). Called under its
// lock.
func (caught *catchUp) gaps(results map[int32]realtimeinput.CatchUpResult, reading map[int32]realtimeinput.PartitionProgress) map[int32][]realtimeinput.CoverageGap {
	out := map[int32][]realtimeinput.CoverageGap{}
	for partition, stop := range caught.stops {
		result, finished := results[partition]
		if !finished {
			continue
		}
		if gap := reading[partition].Gap; gap != nil {
			out[partition] = append(out[partition], *gap)
		}
		if result.Read {
			continue
		}
		from, to := caught.from, time.UnixMilli(stop.MaxEventTimeMs).Add(realtimeinput.Lateness)
		if result.ReachedMs > 0 {
			from = time.UnixMilli(result.ReachedMs)
		}
		if to.After(from) {
			out[partition] = append(out[partition], realtimeinput.CoverageGap{Partition: partition, From: from, To: to})
		}
	}
	return out
}

// decodeGaps are the decode gaps of each partition a catch-up finished, as it read it.
func decodeGaps(results map[int32]realtimeinput.CatchUpResult, reading map[int32]realtimeinput.PartitionProgress) map[int32][]realtimeinput.CoverageGap {
	out := map[int32][]realtimeinput.CoverageGap{}
	for partition := range results {
		if gaps := reading[partition].DecodeGaps; len(gaps) > 0 {
			out[partition] = append([]realtimeinput.CoverageGap(nil), gaps...)
		}
	}
	return out
}

// close closes the catch-up's reader, whatever it has read.
func (caught *catchUp) close() {
	caught.mu.Lock()
	reader := caught.reader
	caught.mu.Unlock()
	if reader != nil {
		_ = reader.Close()
	}
}

// startCatchUp runs caught on read, or has it wait its turn when read runs maxCatchUps already.
func (runtime *Runtime) startCatchUp(read *topic, caught *catchUp) {
	runtime.mu.Lock()
	if runtime.closed {
		runtime.mu.Unlock()
		return
	}
	if read.running >= maxCatchUps {
		read.waiting = append(read.waiting, caught)
		runtime.mu.Unlock()
		return
	}
	read.running++
	runtime.wg.Add(1)
	runtime.mu.Unlock()
	go runtime.runCatchUp(read, caught)
}

// runCatchUp opens caught and reads until it is done, or its group is let go of; what it could not read is carried
// into the group's progress, each gap said and counted. Its turn goes to the next waiting.
func (runtime *Runtime) runCatchUp(read *topic, caught *catchUp) {
	defer runtime.wg.Done()
	defer runtime.catchUpEnded(read)
	if caught.ctx.Err() != nil {
		runtime.endCatchUp(caught, nil, nil, CatchUpReleased)
		return
	}
	on := readersOf([]*heldGroup{caught.group})
	reader, err := runtime.config.OpenCatchUp(read.key.cluster, read.key.topic, caught.from, caught.stops,
		decoderOf(read.kind, func() *readers { return on }, runtime.sawSchema(read)), func(message realtimeinput.Message) { runtime.handleOn(read.kind, on, message) })
	if err != nil {
		// Not opened: nothing of any partition read, each from the catch-up's start.
		failed := map[int32]realtimeinput.CatchUpResult{}
		for partition := range caught.stops {
			failed[partition] = realtimeinput.CatchUpResult{}
		}
		caught.mu.Lock()
		gaps := caught.gaps(failed, nil)
		caught.mu.Unlock()
		runtime.endCatchUp(caught, gaps, nil, CatchUpFailed)
		return
	}
	caught.mu.Lock()
	caught.reader = reader
	caught.mu.Unlock()
	select {
	case <-reader.Done():
	case <-caught.ctx.Done():
		_ = reader.Close()
		runtime.endCatchUp(caught, nil, nil, CatchUpReleased)
		return
	}
	results, reading := reader.CatchUp(), reader.Progress(runtime.config.Now(), runtime.config.Freshness)
	caught.mu.Lock()
	gaps, decode := caught.gaps(results, reading), decodeGaps(results, reading)
	caught.mu.Unlock()
	result := CatchUpDone
	for partition := range caught.stops {
		if !results[partition].Read {
			result = CatchUpFailed
		}
	}
	runtime.endCatchUp(caught, gaps, decode, result)
	_ = reader.Close()
}

// endCatchUp carries gaps, and the decode gaps of what the catch-up read, into the group's progress before the catch-up
// is ended, so its progress never lacks them, and says and counts each coverage gap and the catch-up's result.
func (runtime *Runtime) endCatchUp(caught *catchUp, gaps, decode map[int32][]realtimeinput.CoverageGap, result string) {
	group := caught.group
	if len(gaps) > 0 || len(decode) > 0 {
		group.mu.Lock()
		for partition, list := range gaps {
			if group.carried == nil {
				group.carried = map[int32][]realtimeinput.CoverageGap{}
			}
			group.carried[partition] = append(group.carried[partition], list...)
		}
		for partition, list := range decode {
			if group.carriedDecode == nil {
				group.carriedDecode = map[int32][]realtimeinput.CoverageGap{}
			}
			group.carriedDecode[partition] = append(group.carriedDecode[partition], list...)
		}
		group.mu.Unlock()
	}
	caught.mu.Lock()
	caught.ended = true
	caught.mu.Unlock()
	if runtime.config.ObserveCatchUp != nil {
		runtime.config.ObserveCatchUp(result)
	}
	if runtime.config.ObserveGap != nil {
		for partition, list := range gaps {
			for _, gap := range list {
				runtime.config.ObserveGap(CoverageGapLine{QueryGroup: group.queryGroup, Partition: partition, From: gap.From, To: gap.To})
			}
		}
	}
}

// catchUpEnded gives a catch-up's turn on read to the next waiting one whose group is still held; those let go of
// meanwhile end released.
func (runtime *Runtime) catchUpEnded(read *topic) {
	var released []*catchUp
	runtime.mu.Lock()
	read.running--
	var next *catchUp
	for len(read.waiting) > 0 && next == nil {
		candidate := read.waiting[0]
		read.waiting = read.waiting[1:]
		if candidate.ctx.Err() != nil || runtime.closed {
			released = append(released, candidate)
			continue
		}
		next = candidate
	}
	if next != nil {
		read.running++
		runtime.wg.Add(1)
	}
	runtime.mu.Unlock()
	for _, caught := range released {
		runtime.endCatchUp(caught, nil, nil, CatchUpReleased)
	}
	if next != nil {
		go runtime.runCatchUp(read, next)
	}
}
