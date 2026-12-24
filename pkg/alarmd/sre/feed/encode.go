// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

// Package feed writes synthetic points to a test raw topic for end-to-end
// acceptance: the raw custom report a reporter sends, which a test link's
// Databus cleans into the inner topic alarmd reads.
package feed

import (
	"encoding/json"
	"fmt"
	"math"
	"time"
)

// Error is a refusal the feed names; Code is its closed reason.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// CodeInvalidEntry refuses an entry the custom report clean rule cannot read.
const CodeInvalidEntry = "invalid_entry"

// Shell is a custom report message's GSE envelope: the test DataId it is
// written under, its sequence number in the run, and its event time. The
// reporter identity around them is a fixed neutral one.
type Shell struct {
	DataID   int64
	GSEIndex int64
	Time     time.Time
}

// Entry is one custom report item: metrics by name, dimensions, its event
// time (written in milliseconds) and its target, which the custom report
// clean rule requires to be non-empty.
type Entry struct {
	Metrics    map[string]float64
	Dimensions map[string]string
	Time       time.Time
	Target     string
}

// reporter is the neutral GSE identity a feed message is sent under: the
// documentation address range and placeholder names, nothing of a real host.
var reporter = map[string]any{
	"bizid": 0, "bk_biz_id": 0, "cloudid": 0, "hostname": "demo-host-1", "node_id": "0:192.0.2.30", "type": "demo",
	"ip": "192.0.2.30", "bk_agent_id": "agent-demo-0001", "bk_host_id": 1001, "bk_cloud_id": 0,
}

// EncodeCustomReport is the raw custom report message for shell and entries:
// the GSE envelope, with the event time in seconds as time and timestamp,
// and data, one item per entry with its time in milliseconds.
func EncodeCustomReport(shell Shell, entries []Entry) ([]byte, error) {
	if len(entries) == 0 {
		return nil, &Error{Code: CodeInvalidEntry, Message: "a message carries at least one entry"}
	}
	if shell.Time.IsZero() {
		return nil, &Error{Code: CodeInvalidEntry, Message: "the message has no event time"}
	}
	items := make([]map[string]any, 0, len(entries))
	for i, entry := range entries {
		if err := readable(entry); err != nil {
			return nil, &Error{Code: CodeInvalidEntry, Message: fmt.Sprintf("entry %d: %s", i, err)}
		}
		dimensions := map[string]string{}
		for name, value := range entry.Dimensions {
			dimensions[name] = value
		}
		items = append(items, map[string]any{"metrics": entry.Metrics, "dimension": dimensions,
			"timestamp": entry.Time.UnixMilli(), "target": entry.Target})
	}
	message := make(map[string]any, len(reporter)+5)
	for name, value := range reporter {
		message[name] = value
	}
	message["dataid"], message["gseindex"] = shell.DataID, shell.GSEIndex
	message["time"], message["timestamp"] = shell.Time.Unix(), shell.Time.Unix()
	message["data"] = items
	return json.Marshal(message)
}

// readable is why the clean rule could not read entry, or nil.
func readable(entry Entry) error {
	if len(entry.Metrics) == 0 {
		return fmt.Errorf("no metric")
	}
	for name, value := range entry.Metrics {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return fmt.Errorf("metric %s is not a finite number", name)
		}
	}
	if entry.Target == "" {
		return fmt.Errorf("no target")
	}
	if entry.Time.IsZero() {
		return fmt.Errorf("no event time")
	}
	return nil
}
