// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cleaner

import (
	"context"
	"errors"
	"slices"
	"testing"

	"linkd/internal/domain"
	"linkd/internal/lifecycle/mailbox"
	"linkd/internal/processingerror"
)

type prefixMailboxWriter struct {
	calls   [][]string
	failure error
}

func (m *prefixMailboxWriter) EnqueueBatch(_ context.Context, events []domain.Event) ([]MailboxEnqueueResult, error) {
	ids := make([]string, len(events))
	for i, e := range events {
		ids[i] = e.EventID
	}
	m.calls = append(m.calls, ids)
	results := make([]MailboxEnqueueResult, len(events))
	if len(m.calls) == 1 {
		results[1].Err = m.failure
		for i := 2; i < len(results); i++ {
			results[i].Err = mailbox.ErrEnqueueNotAttempted
		}
	}
	return results, nil
}

func TestCleanerMailboxBatchPreservesSuccessfulPrefix(t *testing.T) {
	s := newRuntimeTestSession(nil, struct{ lane, id string }{"lane", "a1"}, struct{ lane, id string }{"lane", "a2"}, struct{ lane, id string }{"lane", "a3"})
	entries := make([]*cleanerEntry, len(s.deliveries))
	for i, d := range s.deliveries {
		entries[i] = &cleanerEntry{stored: true, delivery: d, event: domain.Event{EventID: d.Message.ID}}
	}
	w := &prefixMailboxWriter{failure: processingerror.RetryableError{Err: processingerror.HTTPStatus(503)}}
	r := &Runtime{session: s, mailboxes: w}
	first := r.finishLanePrefix(t.Context(), "lane", entries, nil)
	if entries[2].mailboxAttempts != 0 || first.settled != 1 || !errors.Is(first.err, w.failure) || !slices.Equal(s.confirmed, []string{"a1"}) {
		t.Fatalf("first=%+v confirmations=%v", first, s.confirmed)
	}
	second := r.finishLanePrefix(t.Context(), "lane", entries[1:], nil)
	if second.settled != 2 || second.err != nil || len(w.calls) != 2 || !slices.Equal(w.calls[0], []string{"a1", "a2", "a3"}) || !slices.Equal(w.calls[1], []string{"a2", "a3"}) {
		t.Fatalf("second=%+v calls=%v", second, w.calls)
	}
	if !slices.Equal(s.confirmed, []string{"a1", "a2", "a3"}) {
		t.Fatal(s.confirmed)
	}
}

func TestCleanerMailboxFailureOnlyRejectsAttemptedEntry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		attempts int
	}{
		{"ordinary", errors.New("invalid item"), 0},
		{"exhausted", processingerror.RetryableError{Err: errors.New("busy")}, processingerror.MaxAttempts - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRuntimeTestSession(nil, struct{ lane, id string }{"lane", "a"}, struct{ lane, id string }{"lane", "b"}, struct{ lane, id string }{"lane", "c"})
			entries := make([]*cleanerEntry, len(s.deliveries))
			for i, d := range s.deliveries {
				entries[i] = &cleanerEntry{stored: true, delivery: d, event: domain.Event{EventID: d.Message.ID}}
			}
			entries[1].mailboxAttempts = tc.attempts
			w := &prefixMailboxWriter{failure: tc.err}
			r := &Runtime{session: s, mailboxes: w}
			first := r.finishLanePrefix(t.Context(), "lane", entries, nil)
			if first.settled != 2 || first.err != nil || entries[1].discard == nil || !slices.Equal(s.confirmed, []string{"a", "b"}) {
				t.Fatalf("failed prefix: %+v confirmed=%v", first, s.confirmed)
			}
			second := r.finishLanePrefix(t.Context(), "lane", entries[2:], nil)
			if second.settled != 1 || second.err != nil || entries[2].discard != nil || entries[2].mailboxAttempts != 1 || len(w.calls) != 2 || !slices.Equal(w.calls[1], []string{"c"}) || !slices.Equal(s.confirmed, []string{"a", "b", "c"}) {
				t.Fatalf("tail: %+v calls=%v confirmed=%v", second, w.calls, s.confirmed)
			}
		})
	}
}
