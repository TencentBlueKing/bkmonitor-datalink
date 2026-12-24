// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package feed

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// The raw custom report messages the capture behind the realtime input's
// inner samples sent (realtimeinput/testdata/inner/custom_report-*.bin). The
// files in realtimeinput/testdata/raw were rebuilt with that capture's own
// message builder (gse and message of rec016_inpod.py, kept outside the
// repository) at the send times its output rec-custom_report.json recorded,
// which equal each inner sample's dtEventTimeStamp; the DataId is a neutral
// one, as it routes the message and is not in the cleaned rows. The encoder,
// given that capture's inputs, writes the same messages field for field: the
// raw a test link cleans into those inner samples.
func TestTheEncodedCustomReportIsTheCapturedRawMessage(t *testing.T) {
	sent := []int64{1795756984537, 1795756986037, 1795756987537}
	for seq, ms := range sent {
		at := time.UnixMilli(ms)
		entries := []Entry{
			{Metrics: map[string]float64{"rt016_req": 10 + float64(seq)}, Dimensions: map[string]string{"service": "checkout", "region": "r1"}, Time: at, Target: "192.0.2.20"},
			{Metrics: map[string]float64{"rt016_req": 20 + float64(seq), "rt016_err": 1}, Dimensions: map[string]string{"region": "r2", "service": "cart"}, Time: at, Target: "192.0.2.21"},
			{Metrics: map[string]float64{"rt016_other": 3}, Dimensions: map[string]string{"service": "checkout"}, Time: at, Target: "192.0.2.20"},
		}
		got, err := EncodeCustomReport(Shell{DataID: 9000001, GSEIndex: int64(seq), Time: at}, entries)
		if err != nil {
			t.Fatalf("message %d: %v", seq+1, err)
		}
		golden, err := os.ReadFile(filepath.Join("..", "..", "realtimeinput", "testdata", "raw", fmt.Sprintf("custom_report-%d.json", seq+1)))
		if err != nil {
			t.Fatal(err)
		}
		var have, want any
		if err := json.Unmarshal(got, &have); err != nil {
			t.Fatalf("message %d is not JSON: %v\n%s", seq+1, err, got)
		}
		if err := json.Unmarshal(golden, &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(have, want) {
			t.Fatalf("message %d:\n got %s\nwant %s", seq+1, got, golden)
		}
	}
}

// An entry the custom report clean rule cannot read is refused by name
// rather than written: no metric, a value that is not finite, no target, no
// event time; so is a message with no entries or no event time of its own.
func TestAnEntryTheCleanRuleCannotReadIsRefused(t *testing.T) {
	at := time.UnixMilli(1795756984537)
	good := Entry{Metrics: map[string]float64{"m": 1}, Dimensions: map[string]string{"d": "v"}, Time: at, Target: "192.0.2.1"}
	refused := func(name string, shell Shell, entries []Entry) {
		t.Helper()
		_, err := EncodeCustomReport(shell, entries)
		var named *Error
		if !errors.As(err, &named) || named.Code != CodeInvalidEntry {
			t.Fatalf("%s: %v, want refused as %s", name, err, CodeInvalidEntry)
		}
	}
	for name, mutate := range map[string]func(*Entry){
		"no metric":     func(e *Entry) { e.Metrics = nil },
		"not finite":    func(e *Entry) { e.Metrics = map[string]float64{"m": math.Inf(1)} },
		"not a number":  func(e *Entry) { e.Metrics = map[string]float64{"m": math.NaN()} },
		"no target":     func(e *Entry) { e.Target = "" },
		"no event time": func(e *Entry) { e.Time = time.Time{} },
	} {
		entry := good
		mutate(&entry)
		refused(name, Shell{DataID: 9000001, Time: at}, []Entry{entry})
	}
	refused("no entries", Shell{DataID: 9000001, Time: at}, nil)
	refused("no message time", Shell{DataID: 9000001}, []Entry{good})
	if _, err := EncodeCustomReport(Shell{DataID: 9000001, Time: at}, []Entry{good}); err != nil {
		t.Fatalf("a readable entry: %v", err)
	}
}

// An entry without dimensions is written with an empty dimension object, not
// null: the clean rule iterates the object.
func TestAnEntryWithoutDimensionsIsWrittenWithAnEmptyObject(t *testing.T) {
	at := time.UnixMilli(1795756984537)
	raw, err := EncodeCustomReport(Shell{DataID: 9000001, Time: at}, []Entry{{Metrics: map[string]float64{"m": 1}, Time: at, Target: "192.0.2.1"}})
	if err != nil {
		t.Fatal(err)
	}
	var message struct {
		Data []struct {
			Dimension json.RawMessage `json:"dimension"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &message); err != nil || len(message.Data) != 1 || string(message.Data[0].Dimension) != "{}" {
		t.Fatalf("dimension = %+v (%v), want {}\n%s", message.Data, err, raw)
	}
}
