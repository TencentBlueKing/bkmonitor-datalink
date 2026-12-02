// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package metricmetadata

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodeMessageArrayAndCollectorEnvelope(t *testing.T) {
	direct := `[
		{
			"dataid": 1001,
			"__scope_type": "APM",
			"__scope": "checkout-http%2Dclient%25v1",
			"__name": "duration_seconds",
			"__metric": "duration_seconds_sum",
			"__original_type": "histogram",
			"__type": "counter",
			"__description": null,
			"__unit": "s",
			"__temporality": "cumulative",
			"__interval": 60000,
			"__usage": "sum"
		},
		{
			"dataid": 0,
			"__scope_type": "APM",
			"__scope": "bad"
		}
	]`
	records, dropped, firstInvalid, err := DecodeMessage([]byte(direct))
	if err != nil {
		t.Fatalf("DecodeMessage direct error: %v", err)
	}
	if len(records) != 1 || dropped["invalid"] != 1 || firstInvalid == "" {
		t.Fatalf("records=%d dropped=%v firstInvalid=%q", len(records), dropped, firstInvalid)
	}
	r := records[0]
	if r.DataID != 1001 || r.FieldName != "duration_seconds_sum" || r.OriginalName != "duration_seconds" {
		t.Fatalf("unexpected record: %+v", r)
	}
	wantLabels := `{"scope_name":"http-client%v1","service_name":"checkout"}`
	if r.Labels != wantLabels {
		t.Fatalf("labels=%s, want %s", r.Labels, wantLabels)
	}
	wantMeta := `{"interval":60000,"temporality":"cumulative","unit":"s","usage":"sum"}`
	if r.Meta != wantMeta {
		t.Fatalf("meta=%s, want %s", r.Meta, wantMeta)
	}

	// Collector data[].dimension envelope with present mask (unit=1, usage=8 -> 9).
	envelope := `{
		"data": [{
			"timestamp": 1700000000000,
			"dimension": {
				"dataid": "1001",
				"scope_type": "DEFAULT",
				"scope": "",
				"name": "cpu",
				"metric": "cpu_total",
				"original_type": "counter",
				"type": "counter",
				"present": 9,
				"unit": "1",
				"description": "ignored_because_mask_unset",
				"usage": "sum"
			}
		}]
	}`
	records, dropped, _, err = DecodeMessage([]byte(envelope))
	if err != nil || len(records) != 1 || len(dropped) != 0 {
		t.Fatalf("envelope decode failed: records=%d dropped=%v err=%v", len(records), dropped, err)
	}
	if records[0].Labels != "{}" || records[0].Meta != `{"unit":"1","usage":"sum"}` || !records[0].HasTimestamp || records[0].TimestampMS != 1700000000000 {
		t.Fatalf("unexpected envelope record: %+v", records[0])
	}
}

func TestDecodeScopeAndSanitize(t *testing.T) {
	labels, hash, err := decodeScope("APM", "checkout-http")
	if err != nil {
		t.Fatal(err)
	}
	if labels != `{"scope_name":"http","service_name":"checkout"}` {
		t.Fatalf("labels=%s", labels)
	}
	if hash != md5Hex("APMscope_name:http||service_name:checkout") {
		t.Fatalf("unexpected hash=%s", hash)
	}

	if _, _, err := decodeScope("APM", "no-sep-extra-sep"); err == nil {
		t.Fatal("expected error for multiple separators")
	}
	if _, _, err := decodeScope("APM", "svc-bad%ZZ"); err == nil {
		t.Fatal("expected error for invalid escape")
	}

	// 4-byte UTF-8 rune replaced with U+FFFD.
	got := sanitizeUTF8BMP("a😀b")
	if got != "a\uFFFDb" {
		t.Fatalf("sanitizeUTF8BMP = %q", got)
	}
	if s := truncateRunes(strings.Repeat("x", 600), maxRawScopeRunes); len(s) != maxRawScopeRunes {
		t.Fatalf("truncateRunes len = %d", len(s))
	}
}

func TestEncodeDecodeIDs(t *testing.T) {
	ids := []uint32{1, 42, 1000}
	blob, err := encodeIDs(ids)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeIDs(blob, len(ids))
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) != len(ids) || decoded[0] != 1 || decoded[1] != 42 || decoded[2] != 1000 {
		t.Fatalf("decoded=%v", decoded)
	}
	if _, err := encodeIDs([]uint32{2, 2}); err == nil {
		t.Fatal("expected duplicate ID error")
	}
	if _, err := decodeIDs([]byte{1, 2, 3}, 1); err == nil {
		t.Fatal("expected corrupt blob error")
	}
}

func TestKeepLast(t *testing.T) {
	in := []ReportRecord{
		{ScopeHash: "s1", FieldName: "m1", Fingerprint: "fp1", HasTimestamp: true, TimestampMS: 200},
		{ScopeHash: "s1", FieldName: "m1", Fingerprint: "fp_old", HasTimestamp: true, TimestampMS: 100},
		{ScopeHash: "s1", FieldName: "m1", Fingerprint: "fp_new", HasTimestamp: true, TimestampMS: 300},
		{ScopeHash: "s1", FieldName: "m2", Fingerprint: "fp2"},
	}
	out, stale := keepLast(in)
	if stale != 1 || len(out) != 2 || out[0].Fingerprint != "fp_new" || out[1].Fingerprint != "fp2" {
		t.Fatalf("out=%+v stale=%d", out, stale)
	}
}

func TestFingerprintMatchesStdJSONSpecialChars(t *testing.T) {
	desc := "a<b>c&d\"e\\f\ng\th\u2028"
	rawPayload, err := json.Marshal([]map[string]any{{
		"dataid":          1001,
		"__scope_type":    "APM",
		"__scope":         "svc-http",
		"__name":          "req<latency>&\"1\"",
		"__metric":        "req_latency",
		"__original_type": "histogram",
		"__type":          "counter",
		"__description":   desc,
		"__unit":          "ms",
		"__interval":      60000,
		"__temporality":   "cumulative",
		"__usage":         "sum",
	}})
	if err != nil {
		t.Fatal(err)
	}
	recs, _, _, err := DecodeMessage(rawPayload)
	if err != nil || len(recs) != 1 {
		t.Fatalf("DecodeMessage failed: len=%d err=%v", len(recs), err)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{
		"original_name": "req<latency>&\"1\"",
		"original_type": "histogram",
		"metric_type":   "counter",
		"meta": map[string]any{
			"description": desc,
			"interval":    int64(60000),
			"temporality": "cumulative",
			"unit":        "ms",
			"usage":       "sum",
		},
	})
	sum := md5.Sum(bytes.TrimSpace(buf.Bytes()))
	wantFP := hex.EncodeToString(sum[:])
	if recs[0].Fingerprint != wantFP {
		t.Fatalf("fingerprint=%s, want %s (meta=%s)", recs[0].Fingerprint, wantFP, recs[0].Meta)
	}
}
