// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// PeriodRead asks for every point a bk_monitor time series table holds of one metric in the realtime period [Start,
// Start + 60), in Unix seconds, under a tenant's scope (016 B13 section 5): what a realtime Query Group's period is
// read from the aggregation link by when its stream fell short.
type PeriodRead struct {
	TenantID       string
	SpaceScope     string
	GlobalBusiness bool
	Timezone       string
	TableID        string
	Metric         string
	// Conditions are the condition groups a series passes when it passes any one (contract.RealtimeItemV2.Conditions,
	// the groups of every item read with the metric): none reads every series of the metric. Each is asked as the
	// polled read of its item asks it (periodOperators), which is how the stream judges it.
	Conditions [][]contract.RealtimeConditionV2
	// Salts are the bk_salt values of the piece the read is for, none for a group not split by salt.
	Salts []int
	Start int64
}

// PeriodSeries is one series a period read answered: its labels as the aggregation link stores them, and its points.
type PeriodSeries struct {
	Labels map[string]string
	Points []PeriodPoint
}

// PeriodPoint is one point of a period read: its time in Unix milliseconds - the second its point fell in, at the
// end of it - and its value.
type PeriodPoint struct {
	TimeMs int64
	Value  float64
}

// PeriodAnswer is how a period read ended. Complete is an answer that came back whole: every series of it handed to the
// read's sink, the answer not partial and naming no status. Otherwise Failure names why it did not (PeriodReadFailures)
// and Err is what failed; the series handed on before it are of no answer. Series and Records are how many series,
// and rows of them, the answer handed on.
type PeriodAnswer struct {
	Complete bool
	Failure  string
	Err      error
	Series   uint64
	Records  uint64
}

// Why a period read did not answer whole (016 B13 section 8).
const (
	// PeriodReadInvalid: the read could not be asked - its conditions not ones a polled read asks.
	PeriodReadInvalid = "invalid_request"
	// PeriodReadTimeout: its deadline passed before the answer was whole, or the provider answered 504 or 408.
	PeriodReadTimeout = "timeout"
	// PeriodReadUnavailable: the request or the body failed in transport, or the provider answered an error status
	// other than a rejection or a timeout.
	PeriodReadUnavailable = "unavailable"
	// PeriodReadRejected: the provider refused the request as written (a client error other than 408 and 429).
	PeriodReadRejected = "rejected"
	// PeriodReadPartial: the answer said it is partial, or did not say whether it is.
	PeriodReadPartial = "partial"
	// PeriodReadStatus: the answer named a status in place of an answer - the table or the field not known among
	// them - which is not an answer that there is no data.
	PeriodReadStatus = "status"
	// PeriodReadLimit: a series past the client's Limits.MaxSeriesBytes, another value of the answer past its bound,
	// or the answer past Limits.MaxSeries or Limits.MaxRecords.
	PeriodReadLimit = "response_limit"
	// PeriodReadRefused: the read's sink refused a series it was handed - no room for it.
	PeriodReadRefused = "sink_refused"
	// PeriodReadMalformed: not a period read's answer.
	PeriodReadMalformed = "malformed"
)

// PeriodReadFailures is the closed set of why a period read did not answer whole.
func PeriodReadFailures() []string {
	return []string{PeriodReadInvalid, PeriodReadTimeout, PeriodReadUnavailable, PeriodReadRejected, PeriodReadPartial,
		PeriodReadStatus, PeriodReadLimit, PeriodReadRefused, PeriodReadMalformed}
}

// periodWindow is the look-back of each grid point a period read asks at: one second, so a grid point holds a value
// only when a point fell in the second before it (016 B13 section 5).
const periodWindow = "1s"

// ReadPeriod sends read as one structured query and hands each series of the answer to sink as it is decoded, one
// series at a time: the answer is bounded series by series by the client's Limits, as a Slot's query is, and not as
// a whole - what of it is kept is the sink's to hold, and to account for (execution.RetainedBytesReserver). A series
// sink refuses ends the read. The caller bounds it by ctx, its deadline the read's own.
func (client *Client) ReadPeriod(ctx context.Context, read PeriodRead, sink func(context.Context, PeriodSeries) error) PeriodAnswer {
	path, encoded, headers, err := buildPeriodWire(read)
	if err != nil {
		return PeriodAnswer{Failure: PeriodReadInvalid, Err: err}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.endpoint+path, bytes.NewReader(encoded))
	if err != nil {
		return PeriodAnswer{Failure: PeriodReadInvalid, Err: err}
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(headerQuerySource, client.querySource)
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	markReplayable(request)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return periodFailure(ctx, PeriodReadUnavailable, fmt.Errorf("alarmd access uq: period read: %w", err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, errorBodyRead))
		failure := PeriodReadUnavailable
		switch {
		case rejectedStatus(response.StatusCode):
			failure = PeriodReadRejected
		case timedOutStatus(response.StatusCode):
			failure = PeriodReadTimeout
		}
		return PeriodAnswer{Failure: failure, Err: fmt.Errorf("alarmd access uq: period read answered HTTP %d", response.StatusCode)}
	}
	body := &periodBody{reader: response.Body}
	answer := client.decodePeriod(ctx, body, sink)
	if answer.Complete {
		return answer
	}
	switch {
	case ctx.Err() != nil:
		answer.Failure = PeriodReadTimeout
	case body.failed != nil && answer.Failure == PeriodReadMalformed:
		// The body broke under the decoder, which read the break as a value cut short.
		answer.Failure = PeriodReadUnavailable
	}
	return answer
}

// periodFailure is a read that failed as failure, or as a timeout when ctx is done: a deadline that passed reads as a
// transport error wrapping it.
func periodFailure(ctx context.Context, failure string, err error) PeriodAnswer {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		failure = PeriodReadTimeout
	}
	return PeriodAnswer{Failure: failure, Err: err}
}

// periodBody keeps the first error a read of the body returned other than its end: a body broken in transport,
// told apart from one that is not a period read's answer.
type periodBody struct {
	reader io.Reader
	failed error
}

func (body *periodBody) Read(buffer []byte) (int, error) {
	count, err := body.reader.Read(buffer)
	if err != nil && err != io.EOF && body.failed == nil {
		body.failed = err
	}
	return count, err
}

// decodePeriod reads a period read's answer one value at a time, as a Slot's query's is read (decodeQuery): each
// series bounded by Limits.MaxSeriesBytes as it is decoded, every other value by otherValueBytes, the answer by
// Limits.MaxSeries and Limits.MaxRecords; each series handed to sink before the next is read.
func (client *Client) decodePeriod(ctx context.Context, reader io.Reader, sink func(context.Context, PeriodSeries) error) (answer PeriodAnswer) {
	window := &valueWindow{reader: reader}
	decoder := json.NewDecoder(window)
	// An overrun reads as the window's own error, whatever the decoder made of it.
	defer func() {
		if !answer.Complete && window.exceeded != nil {
			answer.Failure, answer.Err = PeriodReadLimit, window.exceeded
		}
	}()
	malformed := func(err error) PeriodAnswer {
		return PeriodAnswer{Failure: PeriodReadMalformed, Err: fmt.Errorf("alarmd access uq: decode period read: %w", err),
			Series: answer.Series, Records: answer.Records}
	}
	window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
	opening, err := decoder.Token()
	if err != nil {
		return malformed(err)
	}
	if opening != json.Delim('{') {
		return malformed(errors.New("the answer is not an object"))
	}
	var status *responseStatus
	var isPartial *bool
	for decoder.More() {
		if err := ctx.Err(); err != nil {
			return PeriodAnswer{Failure: PeriodReadTimeout, Err: err, Series: answer.Series, Records: answer.Records}
		}
		window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
		keyToken, err := decoder.Token()
		if err != nil {
			return malformed(err)
		}
		key, _ := keyToken.(string)
		window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
		switch key {
		case "series":
			start, err := decoder.Token()
			if err != nil || start != json.Delim('[') {
				return malformed(errors.New("series is not an array"))
			}
			for decoder.More() {
				window.next(decoder, client.limits.MaxSeriesBytes, ErrSeriesBytesExceeded)
				var raw json.RawMessage
				if err := decoder.Decode(&raw); err != nil {
					return malformed(err)
				}
				if int64(len(raw)) > client.limits.MaxSeriesBytes {
					// The window lets the decoder read a little past a value to see it end; the value itself is held to
					// its bound.
					return PeriodAnswer{Failure: PeriodReadLimit, Err: ErrSeriesBytesExceeded, Series: answer.Series, Records: answer.Records}
				}
				var series responseSeries
				if err := json.Unmarshal(raw, &series); err != nil {
					return malformed(err)
				}
				if answer.Series >= client.limits.MaxSeries {
					return PeriodAnswer{Failure: PeriodReadLimit, Err: ErrTotalSeriesExceeded, Series: answer.Series, Records: answer.Records}
				}
				if uint64(len(series.Values)) > client.limits.MaxRecords-answer.Records {
					return PeriodAnswer{Failure: PeriodReadLimit, Err: ErrTotalRecordsExceeded, Series: answer.Series, Records: answer.Records}
				}
				decoded, err := periodSeriesOf(series)
				if err != nil {
					return malformed(err)
				}
				if err := sink(ctx, decoded); err != nil {
					return PeriodAnswer{Failure: PeriodReadRefused, Err: fmt.Errorf("alarmd access uq: period read series refused: %w", err),
						Series: answer.Series, Records: answer.Records}
				}
				answer.Series++
				answer.Records += uint64(len(series.Values))
				window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
			}
			if _, err := decoder.Token(); err != nil {
				return malformed(err)
			}
		case "status":
			if err := decoder.Decode(&status); err != nil {
				return malformed(err)
			}
		case "is_partial":
			var value bool
			if err := decoder.Decode(&value); err != nil {
				return malformed(err)
			}
			isPartial = &value
		default:
			var ignored json.RawMessage
			if err := decoder.Decode(&ignored); err != nil {
				return malformed(err)
			}
		}
	}
	window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
	if _, err := decoder.Token(); err != nil {
		return malformed(err)
	}
	if token, err := decoder.Token(); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("trailing token %v", token)
		}
		return malformed(err)
	}
	switch {
	case isPartial == nil:
		answer.Failure, answer.Err = PeriodReadPartial, errors.New("alarmd access uq: period read answer without is_partial")
	case *isPartial:
		answer.Failure, answer.Err = PeriodReadPartial, errors.New("alarmd access uq: period read answer partial")
	case status != nil && status.Code != "":
		answer.Failure, answer.Err = PeriodReadStatus, fmt.Errorf("alarmd access uq: period read answered status %s", status.Code)
	default:
		answer.Complete = true
	}
	return answer
}

// periodSeriesOf is one series of a period read's answer: its labels as stored, and its points - a grid point no point
// fell before left out.
func periodSeriesOf(series responseSeries) (PeriodSeries, error) {
	if len(series.GroupKeys) != len(series.GroupValues) {
		return PeriodSeries{}, errors.New("a series with unpaired labels")
	}
	labels := make(map[string]string, len(series.GroupKeys))
	for index, key := range series.GroupKeys {
		var value string
		if err := json.Unmarshal(series.GroupValues[index], &value); err != nil {
			return PeriodSeries{}, fmt.Errorf("label %q is not text", key)
		}
		labels[key] = value
	}
	columns := rowColumnsOf(series.Columns, nil)
	if columns.err != nil {
		return PeriodSeries{}, columns.err
	}
	points := make([]PeriodPoint, 0, len(series.Values))
	for _, row := range series.Values {
		if columns.timeIndex >= len(row) || columns.valueIndex >= len(row) {
			return PeriodSeries{}, errors.New("a row shorter than its columns")
		}
		timeMs, err := rowSourceTime(row[columns.timeIndex])
		if err != nil {
			return PeriodSeries{}, err
		}
		var value *float64
		if err := json.Unmarshal(row[columns.valueIndex], &value); err != nil {
			return PeriodSeries{}, fmt.Errorf("value: %w", err)
		}
		if value == nil {
			// A grid point no point fell before.
			continue
		}
		points = append(points, PeriodPoint{TimeMs: timeMs, Value: *value})
	}
	return PeriodSeries{Labels: labels, Points: points}, nil
}

// buildPeriodWire is a period read as the provider takes it: the structured endpoint, one clause of the metric with
// no function and no grouping - every series keeps its labels - its value at each grid point the last over the second
// before it, asked from Start to Start + 59 a second apart. A grid point t reads (t - 1, t], so the grid reads
// (Start - 1, Start + 59], which for points at whole seconds is the period; each point is the value of the second it
// fell in, in order, never one of another period (016 B13 section 5). Not aligned to the step, the grid points are
// those seconds.
func buildPeriodWire(read PeriodRead) (string, []byte, map[string]string, error) {
	if read.TableID == "" || read.Metric == "" {
		return "", nil, nil, errors.New("alarmd access uq: a period read needs a table and a metric")
	}
	conditions, err := periodConditions(read.Conditions, read.Salts)
	if err != nil {
		return "", nil, nil, err
	}
	clause := queryClause{TableID: read.TableID, FieldName: read.Metric, Driver: presenceDriver, TimeField: presenceTimeField,
		ReferenceName: "a", Functions: []queryFunction{}, TimeAggregation: timeAggregation{Function: "last_over_time", Window: periodWindow},
		Conditions: conditions}
	scope := execution.QueryPlanFacts{TenantID: read.TenantID, SpaceScope: read.SpaceScope, GlobalBusiness: read.GlobalBusiness}
	last := read.Start + int64(execution.RealtimePeriodSeconds) - 1
	body := request{QueryList: []queryClause{clause}, MetricMerge: "a", StartTime: strconv.FormatInt(read.Start, 10),
		EndTime: strconv.FormatInt(last, 10), Step: periodWindow, SpaceUID: bodySpace(scope), Timezone: read.Timezone,
		NotTimeAlign: true}
	encoded, err := json.Marshal(body)
	if err != nil {
		return "", nil, nil, fmt.Errorf("alarmd access uq: encode period read: %w", err)
	}
	return "/query/ts", encoded, scopeHeaders(scope), nil
}

// periodConditions is groups as the structured query's conditions, each group's conditions joined by and and the
// groups by or, the salt condition in every group: each condition as the polled read asks it (periodOperators); bk_salt
// by its values, matched whole. No group and no salt is no condition.
func periodConditions(groups [][]contract.RealtimeConditionV2, salts []int) (conditions, error) {
	if err := contract.ValidateRealtimeConditions(groups); err != nil {
		return conditions{}, err
	}
	var salt *conditionField
	if len(salts) > 0 {
		values := make([]string, 0, len(salts))
		for _, value := range salts {
			values = append(values, strconv.Itoa(value))
		}
		salt = &conditionField{Field: "bk_salt", Operator: "eq", Values: values}
	}
	if len(groups) == 0 {
		if salt == nil {
			return conditions{}, nil
		}
		return conditions{Fields: []conditionField{*salt}}, nil
	}
	var out conditions
	for index, group := range groups {
		if index > 0 {
			out.Connectors = append(out.Connectors, "or")
		}
		fields := make([]conditionField, 0, len(group)+1)
		for _, condition := range group {
			field, err := periodCondition(condition)
			if err != nil {
				return conditions{}, err
			}
			fields = append(fields, field)
		}
		if salt != nil {
			fields = append(fields, *salt)
		}
		for position, field := range fields {
			if position > 0 {
				out.Connectors = append(out.Connectors, "and")
			}
			out.Fields = append(out.Fields, field)
		}
	}
	return out, nil
}

// PeriodConditionOperator is the operator a period read asks a realtime condition of method by, and whether it has
// one: the polled read's (controlplane.MetricConditionOperator), held to it by the control plane's tests.
func PeriodConditionOperator(method string) (string, bool) {
	operator, known := periodOperators[method]
	return operator, known
}

func periodCondition(condition contract.RealtimeConditionV2) (conditionField, error) {
	operator, known := periodOperators[condition.Method]
	if !known {
		return conditionField{}, fmt.Errorf("alarmd access uq: realtime condition method %q on %q", condition.Method, condition.Key)
	}
	return conditionField{Field: condition.Key, Operator: operator, Values: append([]string(nil), condition.Values...)}, nil
}

// periodOperators is the operator each realtime condition method is asked by: the polled read's for the same method
// (controlplane metricConditions), so the aggregation link matches the period read's conditions as it matches the
// polled read's, and as the stream judges them (contract.RealtimeConditionV2.Pattern) - eq and neq as contains and
// ncontains, which the provider matches whole; the expressions as req and nreq, their values as written, which the
// provider joins by | and the computing platform rewrites by the joined text's anchors.
var periodOperators = map[string]string{
	contract.RealtimeConditionEq: "contains", contract.RealtimeConditionNeq: "ncontains",
	contract.RealtimeConditionInclude: "req", contract.RealtimeConditionReg: "req",
	contract.RealtimeConditionExclude: "nreq", contract.RealtimeConditionNreg: "nreq",
}
