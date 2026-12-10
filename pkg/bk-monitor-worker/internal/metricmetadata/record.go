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
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
)

const (
	collectorPresentUnit int64 = 1 << iota
	collectorPresentDescription
	collectorPresentInterval
	collectorPresentUsage
	collectorPresentMask = collectorPresentUnit | collectorPresentDescription | collectorPresentInterval | collectorPresentUsage

	maxRawScopeRunes = 512
)

var (
	validOriginalTypes = map[string]struct{}{
		"sum": {}, "gauge": {}, "histogram": {}, "summary": {}, "counter": {}, "avg": {}, "unknown": {},
	}
	validMetricTypes = map[string]struct{}{
		"counter": {}, "gauge": {}, "unknown": {},
	}
	validTemporalities = map[string]struct{}{
		"delta": {}, "cumulative": {},
	}
	validUsages = map[string]struct{}{
		"sum": {}, "min": {}, "max": {}, "avg": {}, "last": {},
	}
)

// ReportRecord is one validated metric metadata report ready for routing and persistence.
type ReportRecord struct {
	DataID       uint
	GroupID      uint
	TenantID     string
	BizID        int
	ScopeType    string
	Labels       string
	RawScope     string
	ScopeHash    string
	FieldName    string
	OriginalName string
	OriginalType string
	MetricType   string
	Meta         string
	Fingerprint  string
	TimestampMS  int64
	HasTimestamp bool
}

type recordKey struct {
	scopeHash string
	fieldName string
}

// flexInt64 accepts either a JSON integer or a quoted integer string (e.g. "1001").
type flexInt64 struct {
	val   int64
	set   bool
	valid bool
}

func (f *flexInt64) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	f.set = true
	if b[0] == '"' {
		if len(b) < 2 || b[len(b)-1] != '"' {
			return nil
		}
		n, err := strconv.ParseInt(string(b[1:len(b)-1]), 10, 64)
		if err == nil {
			f.val = n
			f.valid = true
		}
		return nil
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err == nil {
		f.val = n
		f.valid = true
	}
	return nil
}

// strictString distinguishes omitted/null from non-string JSON values without failing the whole batch.
type strictString struct {
	val   string
	set   bool
	valid bool
}

func (s *strictString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	s.set = true
	if b[0] != '"' {
		return nil
	}
	if err := json.Unmarshal(b, &s.val); err == nil {
		s.valid = true
	}
	return nil
}

// rawDirectRecord decodes the direct JSON array format with __-prefixed keys in one pass.
type rawDirectRecord struct {
	DataID       flexInt64    `json:"dataid"`
	BizID        flexInt64    `json:"bk_biz_id"`
	TenantID     strictString `json:"bk_tenant_id"`
	ScopeType    strictString `json:"__scope_type"`
	Scope        strictString `json:"__scope"`
	FieldName    strictString `json:"__metric"`
	OriginalName strictString `json:"__name"`
	OriginalType strictString `json:"__original_type"`
	MetricType   strictString `json:"__type"`
	Unit         strictString `json:"__unit"`
	Description  strictString `json:"__description"`
	Temporality  strictString `json:"__temporality"`
	Interval     flexInt64    `json:"__interval"`
	Usage        strictString `json:"__usage"`
	Timestamp    flexInt64    `json:"timestamp"`
}

// rawCollectorDim decodes Collector's data[].dimension object in one pass.
type rawCollectorDim struct {
	DataID       flexInt64    `json:"dataid"`
	BizID        flexInt64    `json:"bk_biz_id"`
	TenantID     strictString `json:"bk_tenant_id"`
	ScopeType    strictString `json:"scope_type"`
	Scope        strictString `json:"scope"`
	FieldName    strictString `json:"metric"`
	OriginalName strictString `json:"name"`
	OriginalType strictString `json:"original_type"`
	MetricType   strictString `json:"type"`
	Present      flexInt64    `json:"present"`
	Unit         strictString `json:"unit"`
	Description  strictString `json:"description"`
	Temporality  strictString `json:"temporality"`
	Interval     flexInt64    `json:"interval"`
	Usage        strictString `json:"usage"`
	Timestamp    flexInt64    `json:"timestamp"`
}

type rawCollectorEnvelope struct {
	Data []struct {
		Dimension *rawCollectorDim `json:"dimension"`
		Timestamp flexInt64        `json:"timestamp"`
	} `json:"data"`
}

// rawRecordFields is the normalized input passed to buildRecord by both direct and envelope decoders.
type rawRecordFields struct {
	dataID       flexInt64
	bizID        flexInt64
	tenantID     strictString
	scopeType    strictString
	scope        strictString
	fieldName    strictString
	originalName strictString
	originalType strictString
	metricType   strictString
	unit         strictString
	description  strictString
	temporality  strictString
	interval     flexInt64
	usage        strictString
	present      *flexInt64
	ts           flexInt64
}

// DecodeMessage decodes either a direct JSON array of reports or a Collector data[].dimension envelope.
func DecodeMessage(data []byte) ([]ReportRecord, map[string]int, string, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil, "", fmt.Errorf("empty payload")
	}

	if data[0] == '{' {
		var env rawCollectorEnvelope
		if err := jsonx.Unmarshal(data, &env); err != nil {
			return nil, nil, "", err
		}
		if env.Data == nil {
			return nil, nil, "", fmt.Errorf("missing Collector data array")
		}
		records := make([]ReportRecord, 0, len(env.Data))
		var dropped map[string]int
		firstInvalid := ""
		for i := range env.Data {
			dim := env.Data[i].Dimension
			if dim == nil {
				if dropped == nil {
					dropped = make(map[string]int)
				}
				dropped["invalid"]++
				continue
			}
			ts := env.Data[i].Timestamp
			if !ts.set {
				ts = dim.Timestamp
			}
			r, err := buildRecord(&rawRecordFields{
				dataID: dim.DataID, bizID: dim.BizID, tenantID: dim.TenantID,
				scopeType: dim.ScopeType, scope: dim.Scope, fieldName: dim.FieldName,
				originalName: dim.OriginalName, originalType: dim.OriginalType, metricType: dim.MetricType,
				unit: dim.Unit, description: dim.Description, temporality: dim.Temporality,
				interval: dim.Interval, usage: dim.Usage, present: &dim.Present, ts: ts,
			})
			if err != nil {
				if dropped == nil {
					dropped = make(map[string]int)
				}
				dropped["invalid"]++
				if firstInvalid == "" {
					firstInvalid = err.Error()
				}
				continue
			}
			records = append(records, r)
		}
		return records, dropped, firstInvalid, nil
	}

	var items []rawDirectRecord
	if err := jsonx.Unmarshal(data, &items); err != nil {
		return nil, nil, "", err
	}
	if items == nil {
		return nil, nil, "", fmt.Errorf("expected a report array")
	}
	records := make([]ReportRecord, 0, len(items))
	var dropped map[string]int
	firstInvalid := ""
	for i := range items {
		it := &items[i]
		r, err := buildRecord(&rawRecordFields{
			dataID: it.DataID, bizID: it.BizID, tenantID: it.TenantID,
			scopeType: it.ScopeType, scope: it.Scope, fieldName: it.FieldName,
			originalName: it.OriginalName, originalType: it.OriginalType, metricType: it.MetricType,
			unit: it.Unit, description: it.Description, temporality: it.Temporality,
			interval: it.Interval, usage: it.Usage, ts: it.Timestamp,
		})
		if err != nil {
			if dropped == nil {
				dropped = make(map[string]int)
			}
			dropped["invalid"]++
			if firstInvalid == "" {
				firstInvalid = err.Error()
			}
			continue
		}
		records = append(records, r)
	}
	return records, dropped, firstInvalid, nil
}

func buildRecord(in *rawRecordFields) (ReportRecord, error) {
	var r ReportRecord
	if !in.dataID.valid || in.dataID.val <= 0 || in.dataID.val > math.MaxInt32 {
		return r, fmt.Errorf("invalid dataid")
	}
	r.DataID = uint(in.dataID.val)

	if in.bizID.set {
		if !in.bizID.valid || in.bizID.val < 0 || in.bizID.val > math.MaxInt32 {
			return r, fmt.Errorf("invalid bk_biz_id")
		}
		r.BizID = int(in.bizID.val)
	}
	if in.tenantID.set {
		if !in.tenantID.valid {
			return r, fmt.Errorf("invalid bk_tenant_id")
		}
		r.TenantID = sanitizeUTF8BMP(in.tenantID.val)
	}

	checkReq := func(s strictString, maxRunes int, name string) (string, error) {
		if !s.valid {
			return "", fmt.Errorf("invalid %s", name)
		}
		v := sanitizeUTF8BMP(s.val)
		if v == "" || utf8.RuneCountInString(v) > maxRunes {
			return "", fmt.Errorf("invalid %s", name)
		}
		return v, nil
	}

	var err error
	if r.ScopeType, err = checkReq(in.scopeType, 32, "__scope_type"); err != nil {
		return r, err
	}
	if r.FieldName, err = checkReq(in.fieldName, 255, "__metric"); err != nil {
		return r, err
	}
	if r.OriginalName, err = checkReq(in.originalName, 255, "__name"); err != nil {
		return r, err
	}
	if r.OriginalType, err = checkReq(in.originalType, 16, "__original_type"); err != nil {
		return r, err
	}
	if _, ok := validOriginalTypes[r.OriginalType]; !ok {
		return r, fmt.Errorf("invalid __original_type")
	}
	if r.MetricType, err = checkReq(in.metricType, 16, "__type"); err != nil {
		return r, err
	}
	if _, ok := validMetricTypes[r.MetricType]; !ok {
		return r, fmt.Errorf("invalid __type")
	}

	if !in.scope.valid {
		return r, fmt.Errorf("invalid __scope")
	}
	rawScope := sanitizeUTF8BMP(in.scope.val)
	r.Labels, r.ScopeHash, err = decodeScope(r.ScopeType, rawScope)
	if err != nil {
		return r, err
	}
	r.RawScope = truncateRunes(rawScope, maxRawScopeRunes)

	var presentMask int64 = collectorPresentMask
	if in.present != nil {
		if !in.present.valid || in.present.val < 0 || in.present.val&^collectorPresentMask != 0 {
			return r, fmt.Errorf("invalid present mask")
		}
		presentMask = in.present.val
	}

	// Build canonical meta JSON in fixed alphabetical key order:
	// description, interval, temporality, unit, usage.
	var metaBuf bytes.Buffer
	metaBuf.WriteByte('{')
	metaCount := 0
	writeMetaKey := func(k string) {
		if metaCount > 0 {
			metaBuf.WriteByte(',')
		}
		metaBuf.WriteByte('"')
		metaBuf.WriteString(k)
		metaBuf.WriteString(`":`)
		metaCount++
	}

	if presentMask&collectorPresentDescription != 0 && in.description.set {
		if !in.description.valid {
			return r, fmt.Errorf("invalid __description")
		}
		writeMetaKey("description")
		writeJSONString(&metaBuf, sanitizeUTF8BMP(in.description.val))
	}
	if presentMask&collectorPresentInterval != 0 && in.interval.set {
		if !in.interval.valid || in.interval.val <= 0 {
			return r, fmt.Errorf("invalid interval")
		}
		writeMetaKey("interval")
		metaBuf.WriteString(strconv.FormatInt(in.interval.val, 10))
	}
	if in.temporality.set {
		if !in.temporality.valid {
			return r, fmt.Errorf("invalid __temporality")
		}
		v := sanitizeUTF8BMP(in.temporality.val)
		if v != "" {
			if _, ok := validTemporalities[v]; !ok {
				return r, fmt.Errorf("invalid __temporality")
			}
			writeMetaKey("temporality")
			writeJSONString(&metaBuf, v)
		}
	}
	if presentMask&collectorPresentUnit != 0 && in.unit.set {
		if !in.unit.valid {
			return r, fmt.Errorf("invalid __unit")
		}
		writeMetaKey("unit")
		writeJSONString(&metaBuf, sanitizeUTF8BMP(in.unit.val))
	}
	if presentMask&collectorPresentUsage != 0 && in.usage.set {
		if !in.usage.valid {
			return r, fmt.Errorf("invalid __usage")
		}
		v := sanitizeUTF8BMP(in.usage.val)
		if _, ok := validUsages[v]; !ok {
			return r, fmt.Errorf("invalid __usage")
		}
		writeMetaKey("usage")
		writeJSONString(&metaBuf, v)
	}
	metaBuf.WriteByte('}')
	r.Meta = metaBuf.String()

	// Canonical fingerprint JSON in fixed alphabetical key order:
	// meta, metric_type, original_name, original_type.
	var fpBuf bytes.Buffer
	fpBuf.Grow(len(r.Meta) + len(r.MetricType) + len(r.OriginalName) + len(r.OriginalType) + 80)
	fpBuf.WriteString(`{"meta":`)
	fpBuf.WriteString(r.Meta)
	fpBuf.WriteString(`,"metric_type":`)
	writeJSONString(&fpBuf, r.MetricType)
	fpBuf.WriteString(`,"original_name":`)
	writeJSONString(&fpBuf, r.OriginalName)
	fpBuf.WriteString(`,"original_type":`)
	writeJSONString(&fpBuf, r.OriginalType)
	fpBuf.WriteByte('}')
	sum := md5.Sum(fpBuf.Bytes())
	r.Fingerprint = hex.EncodeToString(sum[:])

	if in.ts.set {
		if !in.ts.valid {
			return r, fmt.Errorf("invalid timestamp")
		}
		r.TimestampMS = in.ts.val
		r.HasTimestamp = true
	}
	return r, nil
}

// writeJSONString writes a JSON-encoded string without HTML escaping (matching encoding/json SetEscapeHTML(false)).
func writeJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				start := i
				i++
				for i < len(s) && s[i] >= 0x20 && s[i] < utf8.RuneSelf && s[i] != '"' && s[i] != '\\' {
					i++
				}
				buf.WriteString(s[start:i])
				continue
			}
			switch b {
			case '"', '\\':
				buf.WriteByte('\\')
				buf.WriteByte(b)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				buf.WriteString(`\u00`)
				const hexDigits = "0123456789abcdef"
				buf.WriteByte(hexDigits[b>>4])
				buf.WriteByte(hexDigits[b&0xf])
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == '\u2028' {
			buf.WriteString(`\u2028`)
		} else if r == '\u2029' {
			buf.WriteString(`\u2029`)
		} else {
			buf.WriteString(s[i : i+size])
		}
		i += size
	}
	buf.WriteByte('"')
}

// decodeScope decodes __scope into canonical labels JSON and scope_hash = MD5(scope_type + sorted k:v joined by ||).
func decodeScope(kind, raw string) (string, string, error) {
	if kind == "APM" {
		sep := strings.IndexByte(raw, '-')
		if sep < 0 || strings.IndexByte(raw[sep+1:], '-') >= 0 {
			return "", "", fmt.Errorf("APM scope must contain one unescaped separator")
		}
		serviceName, err := unescapeAPMPart(raw[:sep])
		if err != nil {
			return "", "", err
		}
		scopeName, err := unescapeAPMPart(raw[sep+1:])
		if err != nil {
			return "", "", err
		}
		if serviceName == "" {
			return "", "", fmt.Errorf("empty scope label %q", "service_name")
		}
		if scopeName == "" {
			return "", "", fmt.Errorf("empty scope label %q", "scope_name")
		}
		if strings.Contains(serviceName, "||") || strings.Contains(scopeName, "||") {
			return "", "", fmt.Errorf("invalid scope delimiter")
		}
		var buf bytes.Buffer
		buf.WriteString(`{"scope_name":`)
		writeJSONString(&buf, scopeName)
		buf.WriteString(`,"service_name":`)
		writeJSONString(&buf, serviceName)
		buf.WriteByte('}')
		return buf.String(), md5Hex("APMscope_name:" + scopeName + "||service_name:" + serviceName), nil
	}
	if kind == "DEFAULT" && raw == "" {
		return "{}", md5Hex("DEFAULT"), nil
	}
	if raw == "" {
		return "", "", fmt.Errorf("empty scope label %q", "scope")
	}
	if strings.Contains(raw, "||") {
		return "", "", fmt.Errorf("invalid scope delimiter")
	}
	var buf bytes.Buffer
	buf.WriteString(`{"scope":`)
	writeJSONString(&buf, raw)
	buf.WriteByte('}')
	return buf.String(), md5Hex(kind + "scope:" + raw), nil
}

func unescapeAPMPart(s string) (string, error) {
	if strings.IndexByte(s, '%') < 0 {
		return s, nil
	}
	var out strings.Builder
	out.Grow(len(s))
	for pos := 0; pos < len(s); pos++ {
		if s[pos] != '%' {
			out.WriteByte(s[pos])
			continue
		}
		if pos+2 >= len(s) {
			return "", fmt.Errorf("invalid scope escape")
		}
		switch s[pos+1 : pos+3] {
		case "2D":
			out.WriteByte('-')
		case "25":
			out.WriteByte('%')
		default:
			return "", fmt.Errorf("invalid scope escape")
		}
		pos += 2
	}
	return out.String(), nil
}

// keepLast deduplicates records per (scope_hash, field_name), preferring newer timestamps
// when both are present, or otherwise the last record in arrival order.
func keepLast(records []ReportRecord) ([]ReportRecord, int) {
	if len(records) <= 1 {
		return records, 0
	}
	idx := make(map[recordKey]int, len(records))
	out := make([]ReportRecord, 0, len(records))
	stale := 0
	for _, r := range records {
		k := recordKey{scopeHash: r.ScopeHash, fieldName: r.FieldName}
		if pos, ok := idx[k]; ok {
			cur := out[pos]
			if r.HasTimestamp && cur.HasTimestamp && r.TimestampMS < cur.TimestampMS {
				stale++
				continue
			}
			out[pos] = r
			continue
		}
		idx[k] = len(out)
		out = append(out, r)
	}
	return out, stale
}

// encodeIDs encodes a positive, unique, ascending uint32 slice in little-endian format.
func encodeIDs(ids []uint32) ([]byte, error) {
	b := make([]byte, len(ids)*4)
	for i, id := range ids {
		if id == 0 || (i > 0 && id <= ids[i-1]) {
			return nil, fmt.Errorf("value IDs must be positive, unique and sorted")
		}
		binary.LittleEndian.PutUint32(b[i*4:], id)
	}
	return b, nil
}

// decodeIDs decodes and validates a little-endian uint32 blob.
func decodeIDs(b []byte, count int) ([]uint32, error) {
	if len(b)%4 != 0 || count < 0 || len(b)/4 != count {
		return nil, fmt.Errorf("invalid value ID blob length/count")
	}
	ids := make([]uint32, count)
	for i := range ids {
		ids[i] = binary.LittleEndian.Uint32(b[i*4:])
		if ids[i] == 0 || (i > 0 && ids[i] <= ids[i-1]) {
			return nil, fmt.Errorf("value IDs must be positive, unique and sorted")
		}
	}
	return ids, nil
}

func sanitizeUTF8BMP(s string) string {
	// Fast path: pure ASCII or BMP-only UTF-8 needs zero allocation.
	needsSanitize := false
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r > 0xffff {
			needsSanitize = true
			break
		}
		i += size
	}
	if !needsSanitize {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r > 0xffff {
			return utf8.RuneError
		}
		return r
	}, s)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}
