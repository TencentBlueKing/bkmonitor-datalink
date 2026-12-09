// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package feed

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

// MaxMessagesPerPage bounds the messages one read of a run returns.
const MaxMessagesPerPage = 100

// Point is one series' values at a tick, the dimensions as written (the
// run's mark among them).
type Point struct {
	Dimensions map[string]string  `json:"dimensions"`
	Target     string             `json:"target"`
	Metrics    map[string]float64 `json:"metrics"`
}

// MessagePoints is a written message and the points it carried, taken again
// from its call's schedule: the values are not kept point by point.
type MessagePoints struct {
	SentMessage
	Points []Point `json:"points"`
}

// RunPage is a run's record and a page of its messages, from Offset.
type RunPage struct {
	Record     RunRecord       `json:"record"`
	Total      int64           `json:"total"`
	Offset     int64           `json:"offset"`
	Messages   []MessagePoints `json:"messages"`
	NextOffset int64           `json:"next_offset,omitempty"`
}

// Run reads run's record and up to limit of its messages from offset, each
// with the points it carried.
func (p *Provider) Run(ctx context.Context, run string, offset, limit int64) (RunPage, error) {
	if limit < 1 || limit > MaxMessagesPerPage {
		limit = MaxMessagesPerPage
	}
	if offset < 0 {
		offset = 0
	}
	record, err := p.readRun(ctx, run)
	if err != nil {
		return RunPage{}, err
	}
	total, err := p.store.LLen(ctx, p.messagesKey(run)).Result()
	if err != nil {
		return RunPage{}, &Error{Code: CodeStoreFailed, Message: "the run's messages could not be read: " + err.Error()}
	}
	raw, err := p.store.LRange(ctx, p.messagesKey(run), offset, offset+limit-1).Result()
	if err != nil {
		return RunPage{}, &Error{Code: CodeStoreFailed, Message: "the run's messages could not be read: " + err.Error()}
	}
	page := RunPage{Record: record, Total: total, Offset: offset, Messages: make([]MessagePoints, 0, len(raw))}
	for _, one := range raw {
		var sent SentMessage
		if err := json.Unmarshal([]byte(one), &sent); err != nil {
			return RunPage{}, &Error{Code: CodeStoreFailed, Message: "a message record of run " + run + " is not one the feed wrote"}
		}
		segment, ok := segmentOf(record, sent.Tick)
		if !ok {
			return RunPage{}, &Error{Code: CodeStoreFailed, Message: fmt.Sprintf("run %s has no schedule for tick %d", run, sent.Tick)}
		}
		message := MessagePoints{SentMessage: sent}
		for _, entry := range pointsAt(segment.Series, segment.Metrics, sent.Tick, sent.EventTimeMS, record.Run) {
			message.Points = append(message.Points, Point{Dimensions: entry.Dimensions, Target: entry.Target, Metrics: entry.Metrics})
		}
		page.Messages = append(page.Messages, message)
	}
	if next := offset + int64(len(raw)); next < total {
		page.NextOffset = next
	}
	return page, nil
}

// segmentOf is the call whose schedule tick was written by: the last one
// starting at or before it.
func segmentOf(record RunRecord, tick int64) (Segment, bool) {
	index := sort.Search(len(record.Segments), func(i int) bool { return record.Segments[i].FromTick > tick }) - 1
	if index < 0 || tick >= record.Segments[index].FromTick+record.Segments[index].Ticks {
		return Segment{}, false
	}
	return record.Segments[index], true
}
