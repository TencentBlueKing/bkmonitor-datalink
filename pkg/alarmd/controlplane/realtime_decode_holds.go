// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// The hold a topic failing to decode is read by polling for (016 section 5.6): RealtimeDecodeHoldFirst, then twice
// the hold before each time the topic fails again as it is let back, at most RealtimeDecodeHoldMost.
const (
	RealtimeDecodeHoldFirst = 30 * time.Minute
	RealtimeDecodeHoldMost  = 4 * time.Hour
)

// RealtimeDecodeHoldAfter is how long a topic has failed to decode before a worker's report of it holds it (016 B17):
// its periods are judged on the query service meanwhile, and a hold rewrites the topic's Query Groups, and rewrites
// them again as it ends, which a few bad messages are not worth.
const RealtimeDecodeHoldAfter = 10 * time.Minute

// RealtimeTopicKey is a realtime topic, by cluster and name.
type RealtimeTopicKey struct {
	Cluster string
	Topic   string
}

// RealtimeDecodeReport is a topic a ready worker reports failing to decode: the latest message's reason, and when the
// first of the messages in a row was read.
type RealtimeDecodeReport struct {
	Worker string
	Reason string
	Since  time.Time
}

// RealtimeDecodeHold is a topic held to polling as failing to decode: the reason and the workers of its latest reports,
// since when it has failed, when the hold began and ends, how long it is, and how many times the topic was let back and
// failed again. LetBackAt is set while it is let back to be read in process again, the hold over.
type RealtimeDecodeHold struct {
	Cluster   string
	Topic     string
	Reason    string
	Workers   []string
	Since     time.Time
	HeldAt    time.Time
	Until     time.Time
	Hold      time.Duration
	Retries   int
	LetBackAt time.Time
}

// realtimeDecodeFailingDetail is the note's detail of a topic held: the reason, the workers reporting it, and since when.
func realtimeDecodeFailingDetail(hold RealtimeDecodeHold) string {
	return fmt.Sprintf("%s by %s since %s", hold.Reason, strings.Join(hold.Workers, ","), hold.Since.UTC().Format(time.RFC3339))
}

// RealtimeDecodeHolds is the Leader's holds of the topics failing to decode, in memory: a Leader taking the place starts
// with none, and at worst lets a topic back early once. The zero value holds none.
type RealtimeDecodeHolds struct {
	mu    sync.Mutex
	holds map[RealtimeTopicKey]*RealtimeDecodeHold
}

// Decide is the topics held at now, given the topics the ready workers report failing to decode, and the holds begun
// by it - each a topic held anew, or let back and failing again.
//
// A topic reported is held for RealtimeDecodeHoldFirst; let back and reported again before a hold has passed, it is held
// again for twice the hold before, at most RealtimeDecodeHoldMost. A topic held is no longer reported once its items
// are polled and no worker reads it: that is not taken for its recovery, and it stays held until its hold ends. Then it
// is let back; not reported again for a hold, it is forgotten, and a later report holds it for the first hold again. One
// reported still past its hold's end is held on for another hold.
func (holds *RealtimeDecodeHolds) Decide(now time.Time, reports map[RealtimeTopicKey][]RealtimeDecodeReport) (
	map[RealtimeTopicKey]RealtimeDecodeHold, []RealtimeDecodeHold) {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	if holds.holds == nil {
		holds.holds = map[RealtimeTopicKey]*RealtimeDecodeHold{}
	}
	var begun []RealtimeDecodeHold
	for key, reported := range reports {
		if len(reported) == 0 {
			continue
		}
		hold := holds.holds[key]
		switch {
		case hold == nil:
			hold = &RealtimeDecodeHold{Cluster: key.Cluster, Topic: key.Topic, Hold: RealtimeDecodeHoldFirst}
			holds.holds[key] = hold
			hold.begin(now, reported)
			begun = append(begun, hold.copied())
		case !hold.LetBackAt.IsZero():
			hold.Hold, hold.Retries = min(2*hold.Hold, RealtimeDecodeHoldMost), hold.Retries+1
			hold.begin(now, reported)
			begun = append(begun, hold.copied())
		default:
			if !now.Before(hold.Until) {
				hold.Until = now.Add(hold.Hold)
			}
			hold.reported(reported)
		}
	}
	held := map[RealtimeTopicKey]RealtimeDecodeHold{}
	for key, hold := range holds.holds {
		if len(reports[key]) == 0 {
			switch {
			case hold.LetBackAt.IsZero() && !now.Before(hold.Until):
				hold.LetBackAt = now
			case !hold.LetBackAt.IsZero() && now.Sub(hold.LetBackAt) >= hold.Hold:
				delete(holds.holds, key)
				continue
			}
		}
		if hold.LetBackAt.IsZero() {
			held[key] = hold.copied()
		}
	}
	return held, begun
}

// Holds are the topics held or let back as last decided, by cluster and topic.
func (holds *RealtimeDecodeHolds) Holds() []RealtimeDecodeHold {
	holds.mu.Lock()
	defer holds.mu.Unlock()
	out := make([]RealtimeDecodeHold, 0, len(holds.holds))
	for _, hold := range holds.holds {
		out = append(out, hold.copied())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cluster != out[j].Cluster {
			return out[i].Cluster < out[j].Cluster
		}
		return out[i].Topic < out[j].Topic
	})
	return out
}

// begin holds the topic from now for its hold, as reported.
func (hold *RealtimeDecodeHold) begin(now time.Time, reported []RealtimeDecodeReport) {
	hold.HeldAt, hold.Until, hold.LetBackAt = now, now.Add(hold.Hold), time.Time{}
	hold.Since = time.Time{}
	hold.reported(reported)
}

// reported takes the reports of the topic: the workers by name, the reason of the first of them by name, and the
// earliest time any has failed since, kept across reports while it is held.
func (hold *RealtimeDecodeHold) reported(reports []RealtimeDecodeReport) {
	sorted := append([]RealtimeDecodeReport(nil), reports...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Worker < sorted[j].Worker })
	hold.Workers, hold.Reason = make([]string, 0, len(sorted)), sorted[0].Reason
	for _, report := range sorted {
		hold.Workers = append(hold.Workers, report.Worker)
		if hold.Since.IsZero() || report.Since.Before(hold.Since) {
			hold.Since = report.Since
		}
	}
}

func (hold *RealtimeDecodeHold) copied() RealtimeDecodeHold {
	out := *hold
	out.Workers = append([]string(nil), hold.Workers...)
	return out
}
