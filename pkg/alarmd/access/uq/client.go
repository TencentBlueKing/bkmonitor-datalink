// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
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
	"strings"
	"sync/atomic"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/tracing"
)

const (
	headerQuerySource = "Bk-Query-Source"
	headerTenant      = "X-Bk-Tenant-Id"
	headerSpace       = "X-Bk-Scope-Space-Uid"
	queryTSPartial    = "QUERY_TS_PARTIAL"
	// spaceTableIDFieldIsNotExists is UQ saying the table or field the query
	// names cannot be routed. It is a statement about the data, not about
	// whether the query ran.
	spaceTableIDFieldIsNotExists = "SPACE_TABLE_ID_FIELD_IS_NOT_EXISTS"
	// headerSkipSpace asks the provider to route without a space. The
	// provider reads only whether it is non-empty.
	headerSkipSpace = "X-Bk-Scope-Skip-Space"
	skipSpaceValue  = "alarmd"
)

// dataExistenceStatusCodes are the status codes that describe the data rather
// than the health of the query, and only for those may series that arrived
// alongside the code still be used.
//
// The distinction matters because UQ answers an expression, not a table. An
// expression with a fallback - `(1 - (a + b) / c) * 100 or vector(100)`, which
// is how a success-rate strategy says "no failures means 100%" - resolves to a
// series even when none of its sub-queries route anywhere, and UQ reports both:
// the constant series, and the code saying the tables were not found. Both are
// true. Treating the code as the whole answer threw away a series the strategy
// was defined to produce, and two strategies went ~34 hours without a single
// evaluation while Python evaluated them normally every cycle.
//
// The list is deliberately one entry. Everything not on it stays UNAVAILABLE,
// which is the direction that fails visibly, and a new code has to be reviewed
// in rather than default in:
//
//   - SPACE_IS_NOT_EXISTS is also an existence statement, but for a whole
//     space, and it is raised when the space router has no entry - which a
//     router that failed to load also produces. Wrong here silences every
//     strategy in the space.
//   - EXCEEDS_MAXIMUM_LIMIT / EXCEEDS_MAXIMUM_SLIMIT mean data exists and was
//     cut short. That is the opposite of empty.
//   - STORAGE_TIMEOUT / STORAGE_ERROR / QUERY_RAW_ERROR are the query failing.
//   - SPACE_TABLE_ID_FIELD_MISSING_FALLBACK is annotated in UQ as metadata
//     possibly being stale, so it is transient by construction. It is also
//     only ever logged, never set as a status, so it cannot reach here at all -
//     but it is the one that would look most like a member of this list.
//   - TABLE_ID_PROXY_IS_NOT_EXISTS is declared in UQ and never assigned.
//
// What puts the one entry on the list is not the source reading: it is a replay
// of the two strategies' own compiled queries against the deployed UQ, which
// answered with exactly this code beside a usable fallback series. The source
// reading (pkg/unify-query/metadata/const.go and the assignment sites in
// query/structured/space.go, at bkmonitor-datalink master rather than the
// deployed tag) supports only the exclusions above, where being wrong means
// keeping today's behaviour.
var dataExistenceStatusCodes = map[string]struct{}{
	spaceTableIDFieldIsNotExists: {},
}

var (
	ErrResponseBytesExceeded error = &responseLimitError{code: "RESPONSE_BYTES_EXCEEDED", class: execution.ResponseFailureLimitResponseBytes}
	ErrSeriesBytesExceeded   error = &responseLimitError{code: "SERIES_BYTES_EXCEEDED", class: execution.ResponseFailureLimitSeriesBytes}
	ErrTotalSeriesExceeded   error = &responseLimitError{code: "TOTAL_SERIES_EXCEEDED", class: execution.ResponseFailureLimitTotalSeries}
	ErrTotalRecordsExceeded  error = &responseLimitError{code: "TOTAL_RECORDS_EXCEEDED", class: execution.ResponseFailureLimitTotalRecords}
)

// Limits bound one answer's decode. There is no bound on the whole body: an
// answer is decoded series by series and handed on as it is read, so its
// size holds no memory - each series is bounded on its own (MaxSeriesBytes)
// and is charged to the retained pool by whoever keeps it. A byte bound on
// the whole body would refuse a large Query Group the pool can hold, by a
// number that guards nothing. The counts stop only an answer whose counting
// has gone wrong.
type Limits struct {
	MaxSeriesBytes int64
	MaxSeries      uint64
	MaxRecords     uint64
}

func DefaultLimits() Limits {
	return Limits{MaxSeriesBytes: 8 << 20, MaxSeries: 100_000, MaxRecords: 1_000_000}
}

func (limits Limits) validate() error {
	if limits.MaxSeriesBytes <= 0 || limits.MaxSeries == 0 || limits.MaxRecords == 0 {
		return errors.New("alarmd access uq: positive response limits are required")
	}
	return nil
}

type Client struct {
	endpoint    string
	httpClient  *http.Client
	querySource string
	limits      Limits
	now         func() time.Time
	// observeAPM hears each response read with the APM application carried
	// (WithAPMObserver); nil hears nothing.
	observeAPM func(APMCarriedResponse)
	// observeDropped hears the points every answer's normalization let go
	// (WithPointsDroppedObserver); nil hears nothing.
	observeDropped func(observability.PointDrops)
	// observeEnd hears, for every request sent, whether its end was asked a
	// step before the window's and why not (WithRequestEndObserver); nil
	// hears nothing.
	observeEnd func(string)
	// parts has a query too large for its storage read in parts (WithParts);
	// nil reads every query whole.
	parts *partsReading
}

// markReplayable lets the transport send a query again, once, when the
// pooled connection it picked turns out to have been closed by the server
// before any response began.
//
// unify-query sets no IdleTimeout, so Go closes its idle connections at the
// 3s ReadTimeout, while this client keeps them for 90s; between the server's
// close and the client noticing it, a request can pick the dead connection
// and fail with a bare EOF. Go re-sends such a request by itself only when it
// counts it as replayable, and a POST is not one unless it carries an
// Idempotency-Key or X-Idempotency-Key header (net/http, Request.isReplayable).
// A header with a nil value is never written to the wire, so the mark costs
// nothing and tells the server nothing; the transport re-sends only on a
// reused connection, and only for a failure before any response, so a fresh
// connection refused or a response that arrived is never repeated. A query is
// a read, and sending it twice is safe.
func markReplayable(request *http.Request) {
	request.Header["X-Idempotency-Key"] = nil
}

func NewClient(endpoint, querySource string, httpClient *http.Client) (*Client, error) {
	return NewClientWithLimits(endpoint, querySource, httpClient, DefaultLimits())
}

func NewClientWithLimits(endpoint, querySource string, httpClient *http.Client, limits Limits) (*Client, error) {
	if endpoint == "" || querySource == "" || httpClient == nil {
		return nil, errors.New("alarmd access uq: endpoint, query source and HTTP client are required")
	}
	if err := limits.validate(); err != nil {
		return nil, err
	}
	return &Client{endpoint: strings.TrimRight(endpoint, "/"), querySource: querySource,
		httpClient: httpClient, limits: limits, now: time.Now}, nil
}

// WithNow times the client's queries on now instead of the wall clock; nil
// keeps the wall clock.
func (client *Client) WithNow(now func() time.Time) *Client {
	if client != nil && now != nil {
		client.now = now
	}
	return client
}

func (client *Client) Execute(ctx context.Context, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	if client == nil || sink == nil {
		return execution.ProviderCompletion{}, errors.New("alarmd access uq: initialized client and sink are required")
	}
	if err := attempt.Validate(); err != nil {
		return execution.ProviderCompletion{}, err
	}
	// A slice the query cannot be read in is refused before anything is
	// sent: read anyway, it would deliver series of other slices or none.
	if err := execution.CheckInputSlice(attempt.Slice, attempt.Spec.PlanFacts); err != nil {
		return execution.ProviderCompletion{}, err
	}
	var shares execution.EarlierSinks
	if attempt.Earlier != nil {
		var takes bool
		if shares, takes = sink.(execution.EarlierSinks); !takes {
			return execution.ProviderCompletion{}, errors.New("alarmd access uq: a query asked from earlier needs a sink for its missed rounds")
		}
	}
	callerCtx := ctx
	deadline := time.UnixMilli(attempt.DeadlineUnixMilli)
	if current, ok := ctx.Deadline(); !ok || deadline.Before(current) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	return client.execute(callerCtx, ctx, queryIdentity{Spec: attempt.Spec, AttemptNo: attempt.AttemptNo,
		// Ordinary Slot reads negotiate the shared format by default. The
		// same response may still be legacy JSON; other entry points do not
		// negotiate, nor do PromQL and polling Execute queries, nor a query
		// asking for named outputs, whose answer has its own JSON shape.
		SharedSchema: attempt.Spec.PlanFacts.PromQL == nil && attempt.Spec.PlanFacts.NamedOutputs == nil &&
			attempt.Spec.PlanFacts.Normalization.Version != "uq-polling-normalization-v1",
		Budget: queryBudget{StartUnixMilli: attempt.BudgetStartUnixMilli, ReadyAtUnixMilli: attempt.ReadyAtUnixMilli,
			DeadlineUnixMilli: attempt.DeadlineUnixMilli},
		Strategies: attempt.Strategies, NamedOutputs: namedOutputReserver(attempt.Spec, sink), Slice: attempt.Slice,
		Earlier: attempt.Earlier, EarlierSinks: shares, Primary: attempt.Primary,
		QueryGroup: attempt.Slot.QueryGroup}, sink, nil)
}

// queryIdentity carries provider-local accounting only. Diagnostic reads do
// not invent a Slot operation or a production recovery permit.
type queryIdentity struct {
	Spec         execution.PhysicalQuerySpec
	AttemptNo    uint32
	SharedSchema bool
	// Budget is the Slot query's, which a failure is timed against; zero
	// for a read that is not a Slot's, which then reports no timing.
	Budget queryBudget
	// NoAppCarry asks the provider without the APM application a query
	// would otherwise carry (carriesAPMApp).
	NoAppCarry bool
	// Strategies are the strategy ids the query serves (headerStrategy).
	Strategies []string
	// LookbackRead is the kind of the lookback's read a recheck is, named on
	// the request (lookbackUserAgent); none for a Slot's own read.
	LookbackRead execution.LookbackRead
	// NamedOutputs reserves what aligning the named outputs holds
	// (namedOutputReserver); nil reserves nothing.
	NamedOutputs execution.RetainedBytesReserver
	// Slice is the slice of the Query Group's series the request asks for
	// (withInputSlice); the zero slice asks for all of them.
	Slice execution.InputSlice
	// Earlier is the missed rounds the request asks from earlier for
	// (earlierSplit) and EarlierSinks what takes their shares; EarlierSeen,
	// while the APM application is carried, tells a share that repeats a
	// series.
	Earlier      *execution.EarlierReads
	EarlierSinks execution.EarlierSinks
	EarlierSeen  *earlierSeen
	// Primary is a formal read of the query's own points, QueryGroup's, which
	// alone says what the query is read in parts by; Part, on a request for
	// one of them, is which and what it is answered.
	Primary    bool
	QueryGroup execution.QueryGroupIdentity
	Part       *partRequest
}

// queryBudget is a Slot query's budget as its attempt carries it: where it
// began, when the window could first be read, and the deadline it ends at.
type queryBudget struct{ StartUnixMilli, ReadyAtUnixMilli, DeadlineUnixMilli int64 }

// scopeHeaders are the headers that say whose data a query reads: the
// tenant always, and then either the strategy's space or, for a global
// business Plan, the request to skip the space.
//
// Never both. The provider still applies the filters a space registers for
// a table whenever a space is named, skipped or not - a shared table's
// bk_biz_id filter among them - so a global query that also named its
// space would read the global business's own data and nothing else.
func scopeHeaders(facts execution.QueryPlanFacts) map[string]string {
	if facts.GlobalBusiness {
		return map[string]string{headerTenant: facts.TenantID, headerSkipSpace: skipSpaceValue}
	}
	return map[string]string{headerTenant: facts.TenantID, headerSpace: facts.SpaceScope}
}

// bodySpace is the space_uid the structured request body carries. The
// provider takes the body's space whenever the header names none, so a
// global business Plan leaves it empty as well as the header; the body's
// space alone would scope the query exactly as the header would.
func bodySpace(facts execution.QueryPlanFacts) string {
	return facts.RequestSpaceUID()
}

func buildWireRequest(spec execution.PhysicalQuerySpec) (string, []byte, error) {
	return buildWireRequestCarrying(spec, carriesAPMApp(spec))
}

// buildWireRequestCarrying is buildWireRequest with the APM application
// carried or not (carriesAPMApp), for the read that has to go without it.
func buildWireRequestCarrying(spec execution.PhysicalQuerySpec, carryApp bool) (string, []byte, error) {
	return buildWireRequestSliced(spec, carryApp, execution.InputSlice{})
}

// buildWireRequestSliced is buildWireRequestCarrying asking for one slice of
// the query's series: the slice's conditions go into every query clause's
// conditions on the wire (withInputSlice), and the spec they are built from,
// its digest and everything keyed by it stay the unsliced query's.
func buildWireRequestSliced(spec execution.PhysicalQuerySpec, carryApp bool, slice execution.InputSlice) (string, []byte, error) {
	return buildWireRequestFrom(spec, carryApp, slice, spec.ProviderRange.Start)
}

// buildWireRequestFrom is buildWireRequestSliced asking from start, the
// query's own start or one before it (execution.EarlierReads).
func buildWireRequestFrom(spec execution.PhysicalQuerySpec, carryApp bool, slice execution.InputSlice, start int64) (string, []byte, error) {
	return buildWireRequestMerged(spec, carryApp, slice, start, spec.PlanFacts.MetricMerge)
}

// buildWireRequestMerged is buildWireRequestFrom merged by merge, the query's
// own metric merge or, for a part of it, the ranked series alone.
func buildWireRequestMerged(spec execution.PhysicalQuerySpec, carryApp bool, slice execution.InputSlice, start int64, merge string) (string, []byte, error) {
	body, err := buildRequestCarrying(spec, carryApp)
	if err != nil {
		return "", nil, err
	}
	body.StartTime, body.MetricMerge = strconv.FormatInt(start, 10), merge
	if !slice.IsZero() {
		// The PromQL path sends one expression and no conditions; its
		// selectors are not rewritten (decision-020 batch 8, 7.3.1).
		if spec.PlanFacts.PromQL != nil {
			return "", nil, &execution.InputSliceUnsupportedError{Reason: execution.InputSliceReasonPromQL}
		}
		for index := range body.QueryList {
			if body.QueryList[index].Conditions, err = withInputSlice(body.QueryList[index].Conditions, slice); err != nil {
				return "", nil, err
			}
		}
	}
	var payload any = body
	path := "/query/ts"
	if query := spec.PlanFacts.PromQL; query != nil {
		path += "/promql"
		// No bk_biz_ids in the body. The scope travels in the space header,
		// which is the only thing the provider resolves it from; bk_biz_ids in
		// a promql body is something else entirely -- the provider appends
		// bk_biz_id IN (ids) to the expression's conditions, and a metric that
		// carries no bk_biz_id label then answers 200 with no series and no
		// status. Custom-reported and bkbase metrics carry none, so every
		// promql strategy over them read as "no data" on every round, and the
		// backend (which pops bk_biz_ids out of the body before sending) saw
		// the data the whole time.
		promQL := map[string]any{"promql": query.Expression, "match": query.Match, "start": body.StartTime, "end": body.EndTime, "step": body.Step, "timezone": body.Timezone}
		// The PromQL path takes the same three fields; the top-level promql
		// stays the legacy output, which a provider that ignores them still
		// answers alone.
		if body.ResponseContract != "" {
			promQL["response_contract"], promQL["legacy_output_ref"], promQL["output_list"] =
				body.ResponseContract, body.LegacyOutputRef, body.OutputList
		}
		payload = promQL
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", nil, fmt.Errorf("alarmd access uq: encode request: %w", err)
	}
	return path, encoded, nil
}

// buildWireRequestOf is attempt's request: of its slice, from its missed
// rounds on, and for a part of it that part's ranked series, not merged yet.
func buildWireRequestOf(attempt queryIdentity) (string, []byte, error) {
	slice, merge := attempt.Slice, attempt.Spec.PlanFacts.MetricMerge
	if part := attempt.Part; part != nil {
		slice, merge = part.slice, part.merge
	}
	return buildWireRequestMerged(attempt.Spec, carriesAPMApp(attempt.Spec) && !attempt.NoAppCarry, slice, attempt.Earlier.Start(attempt.Spec), merge)
}

func (client *Client) execute(callerCtx, ctx context.Context, attempt queryIdentity, sink execution.ProviderSeriesSink, scanned *DiagnosticScan) (execution.ProviderCompletion, error) {
	if scanned == nil && !attempt.NoAppCarry && carriesAPMApp(attempt.Spec) {
		return client.executeCarryingAPMApp(callerCtx, ctx, attempt, sink)
	}
	if scanned == nil {
		if cut, inParts := client.cutOf(attempt); inParts {
			return client.executeInParts(callerCtx, ctx, attempt, cut, sink)
		}
	}
	sent := client.now()
	completion, err := client.executeRequest(callerCtx, ctx, attempt, sink, scanned)
	if err == nil && refusedForSamples(completion) {
		if client.learn(attempt) {
			completion.RouteFacts.Attempts[0].AskedOtherwise = true
		}
		return completion, err
	}
	client.noteWhole(attempt, err == nil && completion.Completeness != execution.CompletenessUnavailable,
		waitedOut(completion, err, attempt.Budget, sent, client.now()))
	return completion, err
}

func (client *Client) executeRequest(callerCtx, ctx context.Context, attempt queryIdentity, sink execution.ProviderSeriesSink, scanned *DiagnosticScan) (spanResult execution.ProviderCompletion, spanErr error) {
	path, encoded, err := buildWireRequestOf(attempt)
	if err != nil {
		return execution.ProviderCompletion{}, err
	}
	if client.observeEnd != nil {
		_, outcome := requestEnd(attempt.Spec)
		client.observeEnd(outcome)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.endpoint+path, bytes.NewReader(encoded))
	if err != nil {
		return execution.ProviderCompletion{}, fmt.Errorf("alarmd access uq: build request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	if attempt.SharedSchema {
		request.Header.Set("Accept", sharedSchemaAccept)
	}
	if agent, ok := lookbackUserAgent(attempt.LookbackRead); ok {
		request.Header.Set("User-Agent", agent)
	}
	request.Header.Set(headerQuerySource, client.querySource)
	for name, value := range scopeHeaders(attempt.Spec.PlanFacts) {
		request.Header.Set(name, value)
	}
	// The attempt's span, under its Slot's when the Slot is sampled; the
	// traceparent is that span's context, or a fresh unsampled trace.
	querySpan, traceParent, traceID := tracing.StartQuery(ctx, "uq", len(attempt.Strategies), attempt.AttemptNo)
	defer func() { querySpan.End(queryOutcome(spanResult, spanErr)) }()
	request.Header.Set(headerTraceParent, traceParent)
	if strategies := strategyHeader(attempt.Strategies); strategies != "" {
		request.Header.Set(headerStrategy, strategies)
	}
	markReplayable(request)
	started := client.now()
	deadline, left := requestDeadline(ctx, time.Now())
	// The trace id is known at the send, so every failure from here names
	// it, whether or not an answer came back.
	failedRequest := func(err error) *execution.RequestFacts {
		return requestFacts(callerCtx, ctx, err, deadline, left, traceID)
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		if callerCtx.Err() != nil {
			return execution.ProviderCompletion{}, fmt.Errorf("alarmd access uq: execute request: %w", callerCtx.Err())
		}
		reason := execution.ReasonCode(contract.ReasonQueryUnavailable)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = execution.ReasonCode(contract.ReasonQueryTimeout)
		}
		completion := client.unavailableCompletion(attempt, reason, execution.TransportRouteDetail(execution.ClassifyTransportFailure(err)))
		completion.Stats.QueryMillis = uint64(client.now().Sub(started).Milliseconds())
		completion.Stats.WaitMillis = completion.Stats.QueryMillis
		completion.RouteFacts.Attempts[0].Timing = attemptTiming(attempt.Budget, attempt.beganAt(started), client.now(), 0)
		// Which deadline was on the request, which ran out, and what failed:
		// a deadline error from the transport names none of them.
		request := failedRequest(err)
		request.CompletedUnixMilli = client.now().UnixMilli()
		if reason == execution.ReasonCode(contract.ReasonQueryTimeout) {
			request.TimeoutSource = observability.QueryTimeoutSourceTransportClass
			if ctx.Err() != nil {
				request.TimeoutSource = observability.QueryTimeoutSourceDeadlinePassed
			}
		}
		completion.RouteFacts.Attempts[0].Request = request
		return completion, nil
	}
	answered := client.now()
	defer response.Body.Close()
	// Every request from here got an answer: its facts say what status it
	// was, when it came and when the attempt ended, whatever became of it.
	answeredRequest := func(err error) *execution.RequestFacts {
		request := failedRequest(err)
		request.AnswerStatus, request.AnsweredUnixMilli = response.StatusCode, answered.UnixMilli()
		request.CompletedUnixMilli = client.now().UnixMilli()
		return request
	}
	if response.StatusCode != http.StatusOK {
		// UQ error bodies can echo the request (table ids, conditions,
		// dimension values), so the body is never parsed for business state
		// nor copied into a log. What is kept is the rejection: a bounded
		// class, the provider's trace id, and the body's start sanitized
		// (providerErrorExcerpt), with the Query Group's last failure for an
		// operator to read. A client error other than 408 and 429 is the
		// provider refusing the query as written (QUERY_REJECTED); 504 and
		// 408 are the provider running out of time (QUERY_TIMEOUT); anything
		// else is the provider not answering (QUERY_UNAVAILABLE).
		body, _ := io.ReadAll(io.LimitReader(response.Body, errorBodyRead))
		rejection := providerRejection(response.StatusCode, body, traceID)
		if scanned != nil {
			scanned.Bytes, scanned.errorExcerpt = uint64(len(body)), rejection.Excerpt
		}
		reason := statusReason(response.StatusCode)
		completion := client.unavailableCompletion(attempt, reason, execution.HTTPStatusRouteDetail(response.StatusCode))
		completion.RouteFacts.Attempts[0].HTTPStatus = response.StatusCode
		completion.RouteFacts.Attempts[0].Rejection = rejection
		request := answeredRequest(nil)
		if reason == execution.ReasonCode(contract.ReasonQueryTimeout) {
			request.TimeoutSource = observability.QueryTimeoutSourceProviderStatus
		}
		completion.RouteFacts.Attempts[0].Request = request
		completion.Stats.QueryMillis = uint64(client.now().Sub(started).Milliseconds())
		completion.Stats.Answered = true
		completion.Stats.WaitMillis, completion.Stats.BodyMillis, completion.Stats.BodyMicros = answerPhases(started, answered, client.now())
		completion.RouteFacts.Attempts[0].Timing = attemptTiming(attempt.Budget, attempt.beganAt(started), client.now(), 0)
		return completion, nil
	}
	counted := &countingReader{reader: response.Body, now: client.now}
	shared, err := selectSharedDecoder(response.Header.Get("Content-Type"), attempt.SharedSchema)
	if err != nil {
		return execution.ProviderCompletion{}, &requestFailureError{err: err, request: answeredRequest(err)}
	}
	delivered := &countingSink{sink: sink}
	var completion execution.ProviderCompletion
	if shared {
		// Abort ends a read of the body the decoder's frame reader is in,
		// when the answer ends before the body does.
		completion, err = client.decodeShared(ctx, func() {
			counted.stop()
			_ = response.Body.Close()
		}, counted, attempt, delivered)
	} else {
		completion, err = client.decodeQuery(ctx, counted, attempt, delivered, scanned)
	}
	if scanned != nil {
		scanned.Bytes = counted.bytes
		scanned.Complete = err == nil
	}
	if err != nil {
		failure := client.bodyFailure(callerCtx, ctx, attempt, err, counted, delivered.series, started, answered)
		var named *bodyFailureError
		if errors.As(failure, &named) {
			named.request = answeredRequest(err)
			// Which branch filed it: a timeout before the deadline is told
			// apart from one at it by this, not by the reason. It ended
			// when bodyFailure timed it, the instant its timing ends at.
			named.request.TimeoutSource = named.timeoutSource
			named.request.CompletedUnixMilli = named.failedAt.UnixMilli()
		} else {
			failure = &requestFailureError{err: failure, request: answeredRequest(err)}
		}
		return execution.ProviderCompletion{}, failure
	}
	completion.Stats.Bytes = counted.bytes
	completion.Stats.QueryMillis = uint64(client.now().Sub(started).Milliseconds())
	completion.Stats.Answered = true
	completion.Stats.WaitMillis, completion.Stats.BodyMillis, completion.Stats.BodyMicros = answerPhases(started, answered, client.now())
	completion.Stats.ResponseCodec = "legacy_json"
	if shared {
		completion.Stats.ResponseCodec = "shared_json_v1"
	}
	completion.Stats.SharedSchemaRequested = attempt.SharedSchema
	// Every attempt the provider answered names the request it answered: one
	// whose status said it failed (the decoder's unavailable completion), and
	// one that succeeded partial or empty, which a degraded round reads. The
	// decoder leaves only the provider's message on it.
	// A full answer with data that failed nothing and said nothing carries
	// none: nothing reads it, and a success line names no request.
	degraded := completion.Completeness != execution.CompletenessFull || completion.DataState != execution.DataStateData
	for index := range completion.RouteFacts.Attempts {
		answeredAttempt := &completion.RouteFacts.Attempts[index]
		excerpt := ""
		if decoded := answeredAttempt.Request; decoded != nil {
			excerpt = decoded.Excerpt
		}
		if !degraded && excerpt == "" && answeredAttempt.Result != execution.RouteAttemptFailed && answeredAttempt.ReasonCode == "" {
			continue
		}
		request := answeredRequest(nil)
		request.Excerpt = excerpt
		answeredAttempt.Request = request
	}
	return completion, nil
}

// bodyFailure names a query whose answer began and whose body did not
// arrive in full: the deadline passed while it was being read or delivered,
// or the connection under it broke. Unnamed, it read as an unclassified
// internal error with no detail, the same as a defect of alarmd's own,
// while the same timeout before the answer began was named and timed.
//
// A deadline is named for whoever held the time when it passed. Inside a
// read begun before it, alarmd was waiting on the backend: the backend's
// timeout, body=timeout. Between reads, or in a read begun after it - which
// only finds out - alarmd was still decoding or delivering what had arrived:
// delivery=timeout, alarmd's own, never the backend's. That one is category
// other, whose code the failure grammar publishes as OTHER whatever it is
// given, so it is given OTHER here: the detail is what names it.
//
// It stays an error. Series already handed on were delivered, and a
// completion cannot describe a body that stopped partway. A failure that
// names itself - a response budget, a sink's own - keeps its name, and a
// caller that gave up keeps its error, as it does before the answer.
func (client *Client) bodyFailure(callerCtx, ctx context.Context, attempt queryIdentity, err error, body *countingReader, series uint64, started, answered time.Time) error {
	var declared interface{ QueryFailure() (string, string) }
	if callerCtx.Err() != nil || errors.As(err, &declared) {
		return err
	}
	deadline, bounded := ctx.Deadline()
	passed := func(at time.Time) bool { return bounded && !at.Before(deadline) }
	broken := body.failed != nil && errors.Is(err, body.failed)
	category, code := "provider_transport", contract.ReasonQueryTimeout
	var detail, source string
	switch {
	case broken && passed(body.failedAt):
		detail, source = execution.BodyRouteDetail(execution.TransportFailureTimeout), observability.QueryTimeoutSourceDeadlinePassed
		if passed(body.failedBegan) {
			category, code, detail = observability.QueryFailureCategoryDelivery, observability.QueryFailureCodeDeliveryTimeout, execution.DeliveryTimeoutRouteDetail
			source = observability.QueryTimeoutSourceDelivery
		}
	case broken:
		// The deadline is still ahead: a timeout here is the read's own
		// error reading as one (ClassifyTransportFailure), not the deadline.
		class := execution.ClassifyTransportFailure(body.failed)
		if class != execution.TransportFailureTimeout {
			code = contract.ReasonQueryUnavailable
		} else {
			source = observability.QueryTimeoutSourceBodyReadClass
		}
		detail = execution.BodyRouteDetail(class)
	case errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded):
		category, code, detail = observability.QueryFailureCategoryDelivery, observability.QueryFailureCodeDeliveryTimeout, execution.DeliveryTimeoutRouteDetail
		source = observability.QueryTimeoutSourceDelivery
	default:
		return err
	}
	failed := client.now()
	// What was not spent waiting - for the answer to begin, or inside a read
	// of its body - was alarmd's own decoding and delivery.
	local := failed.Sub(answered) - body.waited
	return &bodyFailureError{err: err, category: category, code: code, detail: detail, timeoutSource: source, failedAt: failed,
		timing: attemptTiming(attempt.Budget, attempt.beganAt(started), failed, local),
		volume: &observability.QueryVolume{BytesRead: body.bytes, SeriesDelivered: series}}
}

// attemptTiming splits a failed Slot query's budget where its window could
// be read and where its request went out (see execution.AttemptTiming). The
// request's start is taken to the millisecond before splitting, so the
// three parts add up to the budget exactly; elapsed is on the monotonic
// clock, and local is the part of it alarmd spent on the answer itself.
// Nil for a read that is not a Slot's.
func attemptTiming(budget queryBudget, started, failed time.Time, local time.Duration) *execution.AttemptTiming {
	if budget.StartUnixMilli <= 0 || budget.DeadlineUnixMilli <= 0 {
		return nil
	}
	readable := max(budget.StartUnixMilli, budget.ReadyAtUnixMilli)
	sent := started.UnixMilli()
	return &execution.AttemptTiming{
		SettleMillis:    readable - budget.StartUnixMilli,
		StartLateMillis: sent - readable,
		BudgetMillis:    budget.DeadlineUnixMilli - sent,
		ElapsedMillis:   failed.Sub(started).Milliseconds(),
		LocalMillis:     local.Milliseconds(),
	}
}

func (client *Client) unavailableCompletion(attempt queryIdentity, reason execution.ReasonCode, detail string) execution.ProviderCompletion {
	return execution.ProviderCompletion{
		Ref:           providerResultRef(attempt),
		PhysicalQuery: attempt.Spec.Digest,
		Completeness:  execution.CompletenessUnavailable,
		DataState:     execution.DataStateUnknown,
		RouteFacts: execution.ProviderRouteFacts{
			ProviderRouteRef: attempt.Spec.PlanFacts.ProviderRouteRef,
			Attempts: []execution.RouteAttemptFact{{
				AttemptNo: attempt.AttemptNo, Endpoint: client.endpoint,
				Result: execution.RouteAttemptFailed, ReasonCode: reason, Detail: detail,
			}},
			// What the query asked for, from the request sent: the
			// provider's status names no table.
			RequestTargets: execution.RequestTargetsOf(attempt.Spec.PlanFacts),
		},
	}
}

func providerResultRef(attempt queryIdentity) execution.ProviderResultRef {
	return execution.ProviderResultRef(string(attempt.Spec.Digest) + ":" + strconv.FormatUint(uint64(attempt.AttemptNo), 10))
}

// countingSink counts the series a query's answer handed on before it ended,
// so a query that failed partway says how much it had delivered.
type countingSink struct {
	sink   execution.ProviderSeriesSink
	series uint64
}

func (counting *countingSink) ConsumeProviderSeries(ctx context.Context, batch execution.ProviderSeriesBatch) error {
	err := counting.sink.ConsumeProviderSeries(ctx, batch)
	if err == nil {
		counting.series += batch.Delivery.Series
	}
	return err
}

type countingReader struct {
	reader io.Reader
	bytes  uint64

	// The reads are timed: the time spent inside them is the time spent
	// waiting on the backend for the body. failed is the first error a read
	// returned other than the body's end, and failedBegan and failedAt are
	// when that read began and returned.
	now         func() time.Time
	waited      time.Duration
	failed      error
	failedBegan time.Time
	failedAt    time.Time
	// stopped is set when the decoder stopped reading the answer itself
	// (decodeShared's abort), so the read the closed body ends is not
	// counted as how the answer failed.
	stopped atomic.Bool
}

type boundedReader struct {
	reader  io.Reader
	maximum int64
	read    int64
}

func (reader *boundedReader) Read(buffer []byte) (int, error) {
	remaining := reader.maximum - reader.read
	if remaining < 0 {
		return 0, ErrResponseBytesExceeded
	}
	if int64(len(buffer)) > remaining+1 {
		buffer = buffer[:remaining+1]
	}
	count, err := reader.reader.Read(buffer)
	if reader.read+int64(count) > reader.maximum {
		reader.read += int64(count)
		return 0, ErrResponseBytesExceeded
	}
	reader.read += int64(count)
	return count, err
}

// valueWindow bounds what the decoder may buffer for the value it reads
// next, in place of a bound on the whole body: the decoder holds one value
// at a time, so one value's bound is what an answer of any length holds.
// The window is measured from where the decoder has consumed to
// (json.Decoder.InputOffset), not from what this reader handed it - the
// decoder reads ahead, and a window from the handed count would let it pull
// what it read ahead on top of the next value's bound. An overrun answers
// with the window's own named error rather than io.EOF, which would read as
// an answer cut short.
type valueWindow struct {
	reader   io.Reader
	read     int64
	end      int64
	over     error
	exceeded error
}

// valueWindowSlack is what the decoder may need past a value's own bytes to
// know it ended: separators and whitespace.
const valueWindowSlack = 4 << 10

// otherValueBytes bounds a key, a delimiter, and every top-level value that
// is not a series: status, result_table_id, an answer's own fields, and
// anything the decoder skips.
const otherValueBytes = 1 << 20

// next lets the decoder read a value of up to limit bytes from where it has
// consumed to; past it, the read answers over.
func (window *valueWindow) next(decoder *json.Decoder, limit int64, over error) {
	window.end, window.over = decoder.InputOffset()+limit+valueWindowSlack, over
}

func (window *valueWindow) Read(buffer []byte) (int, error) {
	if window.exceeded != nil {
		return 0, window.exceeded
	}
	remaining := window.end - window.read
	if remaining <= 0 {
		window.exceeded = window.over
		return 0, window.exceeded
	}
	if int64(len(buffer)) > remaining {
		buffer = buffer[:remaining]
	}
	count, err := window.reader.Read(buffer)
	window.read += int64(count)
	return count, err
}

func (reader *countingReader) Read(buffer []byte) (int, error) {
	began := reader.now()
	count, err := reader.reader.Read(buffer)
	returned := reader.now()
	reader.waited += returned.Sub(began)
	reader.bytes += uint64(count)
	if err != nil && err != io.EOF && reader.failed == nil && !reader.stopped.Load() {
		reader.failed, reader.failedBegan, reader.failedAt = err, began, returned
	}
	return count, err
}

// stop marks every read from now on as one the decoder ended, not the
// backend: a read the closed body ends is no failure of the answer's.
func (reader *countingReader) stop() { reader.stopped.Store(true) }

func buildRequestCarrying(spec execution.PhysicalQuerySpec, carryApp bool) (request, error) {
	if err := spec.Validate(); err != nil {
		return request{}, err
	}
	queries := make([]queryClause, 0, len(spec.PlanFacts.QueryList))
	for _, source := range spec.PlanFacts.QueryList {
		if carryApp {
			source = withAPMApp(source)
		}
		functions, err := mapFunctions(source.Functions)
		if err != nil {
			return request{}, err
		}
		timeAggregation, err := mapTimeAggregation(source.TimeAggregation)
		if err != nil {
			return request{}, err
		}
		queryConditions, err := mapConditions(source.Conditions)
		if err != nil {
			return request{}, err
		}
		offsetForward, err := parseQueryBool("offset_forward", source.OffsetForward)
		if err != nil {
			return request{}, err
		}
		queries = append(queries, queryClause{
			DataSource: source.DataSource, TableID: source.TableID, FieldName: source.FieldName,
			Driver: source.Driver, TimeField: source.TimeField, IsRegexp: source.IsRegexp,
			ReferenceName: source.ReferenceName, Functions: functions, TimeAggregation: timeAggregation,
			Dimensions: append([]string(nil), source.Dimensions...),
			Conditions: queryConditions,
			Offset:     source.Offset, OffsetForward: offsetForward,
			KeepColumns: append([]string(nil), source.KeepColumns...), QueryString: source.QueryString,
		})
	}
	body := request{TSDBMap: spec.PlanFacts.TSDBMap, QueryList: queries, MetricMerge: spec.PlanFacts.MetricMerge,
		StartTime: strconv.FormatInt(spec.ProviderRange.Start, 10), EndTime: strconv.FormatInt(requestEndOf(spec), 10),
		Step: durationString(spec.PlanFacts.RequestStepMillis()), SpaceUID: bodySpace(spec.PlanFacts),
		DownSampleRange: string(spec.PlanFacts.DownSampleRange), Timezone: spec.PlanFacts.Timezone,
		NotTimeAlign: spec.PlanFacts.NotTimeAlign}
	if outputs := spec.PlanFacts.NamedOutputs; outputs != nil {
		// metric_merge stays: the provider requires it, and compares the
		// legacy output's expression to it.
		body.ResponseContract, body.LegacyOutputRef = execution.NamedOutputsContract, outputs.LegacyRef
		body.OutputList = make([]outputListEntry, 0, len(outputs.Outputs))
		for _, output := range outputs.Outputs {
			body.OutputList = append(body.OutputList, outputListEntry{ReferenceName: output.Ref, Expression: output.Expression})
		}
	}
	return body, nil
}

func mapConditions(source execution.QueryConditions) (conditions, error) {
	fields := make([]conditionField, 0, len(source.Fields))
	for _, field := range source.Fields {
		wildcard, err := parseQueryBool("is_wildcard", field.Wildcard)
		if err != nil {
			return conditions{}, err
		}
		prefix, err := parseQueryBool("is_prefix", field.Prefix)
		if err != nil {
			return conditions{}, err
		}
		suffix, err := parseQueryBool("is_suffix", field.Suffix)
		if err != nil {
			return conditions{}, err
		}
		values := make([]string, 0, len(field.Values))
		for _, value := range field.Values {
			text, scalarErr := scalarText(value)
			if scalarErr != nil {
				return conditions{}, scalarErr
			}
			values = append(values, text)
		}
		fields = append(fields, conditionField{Field: field.Field, Operator: field.Operator, Values: values,
			Wildcard: wildcard, Prefix: prefix, Suffix: suffix})
	}
	return conditions{Fields: fields, Connectors: append([]string(nil), source.Connectors...)}, nil
}

func parseQueryBool(field, value string) (bool, error) {
	switch value {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, fmt.Errorf("alarmd access uq: %s must be true or false", field)
	}
}

func mapFunctions(source []execution.QueryFunction) ([]queryFunction, error) {
	result := make([]queryFunction, 0, len(source))
	for _, item := range source {
		mapped, err := mapFunction(item)
		if err != nil {
			return nil, err
		}
		result = append(result, mapped)
	}
	return result, nil
}

func mapTimeAggregation(source execution.QueryFunction) (timeAggregation, error) {
	if source.Method == "" {
		return timeAggregation{}, nil
	}
	arguments := make([]any, 0, len(source.Arguments))
	for _, argument := range source.Arguments {
		value, err := scalarValue(argument)
		if err != nil {
			return timeAggregation{}, err
		}
		arguments = append(arguments, value)
	}
	position := source.Position
	return timeAggregation{Function: source.Method, Window: source.Window, Position: &position,
		VArgsList: arguments, Subquery: source.Subquery, Step: source.Step}, nil
}

func mapFunction(source execution.QueryFunction) (queryFunction, error) {
	arguments := make([]any, 0, len(source.Arguments))
	for _, argument := range source.Arguments {
		value, err := scalarValue(argument)
		if err != nil {
			return queryFunction{}, err
		}
		arguments = append(arguments, value)
	}
	return queryFunction{Method: source.Method, Field: source.Field, Without: source.Without,
		Dimensions: append([]string(nil), source.Dimensions...), Position: source.Position,
		VArgsList: arguments, Window: source.Window, Subquery: source.Subquery, Step: source.Step}, nil
}

func scalarValue(value execution.QueryScalar) (any, error) {
	if err := value.Validate(); err != nil {
		return nil, err
	}
	switch value.Kind {
	case execution.QueryScalarString:
		return value.StringValue, nil
	case execution.QueryScalarNumber:
		return json.Number(value.NumberValue), nil
	case execution.QueryScalarBoolean:
		return value.BoolValue, nil
	default:
		return nil, errors.New("alarmd access uq: unsupported query scalar")
	}
}

func scalarText(value execution.QueryScalar) (string, error) {
	mapped, err := scalarValue(value)
	if err != nil {
		return "", err
	}
	return fmt.Sprint(mapped), nil
}

func durationString(milliseconds int64) string {
	if milliseconds%1000 == 0 {
		return strconv.FormatInt(milliseconds/1000, 10) + "s"
	}
	return strconv.FormatInt(milliseconds, 10) + "ms"
}

func (client *Client) decode(ctx context.Context, reader io.Reader, attempt execution.QueryAttempt, sink execution.ProviderSeriesSink) (execution.ProviderCompletion, error) {
	return client.decodeQuery(ctx, reader, queryIdentity{Spec: attempt.Spec, AttemptNo: attempt.AttemptNo,
		NamedOutputs: namedOutputReserver(attempt.Spec, sink)}, sink, nil)
}

func (client *Client) decodeQuery(ctx context.Context, reader io.Reader, attempt queryIdentity, sink execution.ProviderSeriesSink, scanned *DiagnosticScan) (completion execution.ProviderCompletion, err error) {
	session := client.newSeriesDecoder(attempt, sink, scanned)
	// Last, once the completion is what it will be: the alignment keeps
	// reserved only the table the completion carries.
	defer func() { session.named.settle(completion, err) }()
	defer session.limitCompletion(&completion, &err)
	window := &valueWindow{reader: reader}
	defer session.settle(ctx, &err)
	// A path that replaced the read's error with its own words is told the
	// overrun it met, so it completes as the limit it is - before settle,
	// whose own failure handing a series on stays the reason it gives.
	defer func() {
		if err != nil && window.exceeded != nil {
			err = window.exceeded
		}
	}()
	decoder := json.NewDecoder(window)
	decoder.UseNumber()
	session.window = window
	window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
	opening, err := decoder.Token()
	if err != nil {
		return completion, err
	}
	if opening != json.Delim('{') {
		return completion, errors.New("alarmd access uq: response must be an object")
	}
	var status *responseStatus
	var isPartial *bool
	var resultTableIDs []string
	session.receivedAt = client.now().Unix()
	for decoder.More() {
		if err := ctx.Err(); err != nil {
			return completion, err
		}
		window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
		keyToken, err := decoder.Token()
		if err != nil {
			return completion, fmt.Errorf("alarmd access uq: decode field: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return completion, errors.New("alarmd access uq: response field name is invalid")
		}
		window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
		switch key {
		case "series":
			start, err := decoder.Token()
			if err != nil || start != json.Delim('[') {
				return completion, errors.New("alarmd access uq: series must be an array")
			}
			for decoder.More() {
				window.next(decoder, client.limits.MaxSeriesBytes, ErrSeriesBytesExceeded)
				var raw json.RawMessage
				if err := decoder.Decode(&raw); err != nil {
					return completion, fmt.Errorf("alarmd access uq: decode series payload: %w", err)
				}
				if int64(len(raw)) > client.limits.MaxSeriesBytes {
					return completion, ErrSeriesBytesExceeded
				}
				var series responseSeries
				if err := json.Unmarshal(raw, &series); err != nil {
					return completion, fmt.Errorf("alarmd access uq: decode series: %w", err)
				}
				if err := session.accept(ctx, series, uint64(len(raw))); err != nil {
					return completion, err
				}
				window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
			}
			if _, err := decoder.Token(); err != nil {
				return completion, err
			}
		case "status":
			if err := decoder.Decode(&status); err != nil {
				return completion, err
			}
			if scanned != nil && status != nil {
				scanned.statusCode = status.Code
			}
		case "is_partial":
			var value bool
			if err := decoder.Decode(&value); err != nil {
				return completion, err
			}
			isPartial = &value
		case "result_table_id":
			if err := decoder.Decode(&resultTableIDs); err != nil {
				return completion, err
			}
		case "contract_version", "outputs":
			if session.named == nil {
				// Only a query that asked for named outputs reads them.
				var ignored json.RawMessage
				if err := decoder.Decode(&ignored); err != nil {
					return completion, err
				}
				continue
			}
			if key == "outputs" {
				if err := session.acceptOutputs(ctx, decoder); err != nil {
					return completion, err
				}
				continue
			}
			if err := decoder.Decode(&session.named.contract); err != nil {
				return completion, fmt.Errorf("alarmd access uq: decode contract version: %w", err)
			}
		default:
			var ignored json.RawMessage
			if err := decoder.Decode(&ignored); err != nil {
				return completion, err
			}
		}
	}
	window.next(decoder, otherValueBytes, ErrResponseBytesExceeded)
	if _, err := decoder.Token(); err != nil {
		return completion, err
	}
	if token, err := decoder.Token(); err != io.EOF {
		if err != nil {
			return completion, fmt.Errorf("alarmd access uq: decode trailing payload: %w", err)
		}
		return completion, fmt.Errorf("alarmd access uq: unexpected trailing token %v", token)
	}
	if session.named != nil {
		return session.finishNamed(ctx, status, isPartial, resultTableIDs)
	}
	return session.finish(ctx, status, isPartial, resultTableIDs)
}

// usableDespiteStatus reports whether a response carrying code should still be
// read for the series it delivered.
//
// Both halves are required. Without a delivered series there is nothing to
// keep and the answer really is "this does not exist", which UNAVAILABLE
// already states correctly - so a query that returned nothing behaves exactly
// as before. Without the code check, "some sub-queries failed but one
// succeeded" would be read the same way as "the expression answered by
// itself", and those need opposite handling.
//
// What keeps those two apart is an ordering in UQ, not the codes being
// mutually exclusive: SetStatus holds one slot and the last writer wins
// (metadata/status.go), the routing statuses are written while the query is
// being built, and the multi-route partial status is written after the fan-out
// finishes (tsdb/prometheus/querier.go - it even keeps the earlier message and
// replaces only the code). So a response that really did lose a route reports
// QUERY_TS_PARTIAL as its final code and never reaches this list, while an
// existence code surviving as the final code means no route reported a partial
// failure and the series came from the expression itself.
//
// is_partial is a second, independent guard: it comes back from the storage
// instance rather than from the status slot, and a true value still completes
// the query as PARTIAL further down whatever the code says.
func usableDespiteStatus(code string, delivery execution.SeriesDelivery) bool {
	if delivery.Series == 0 {
		return false
	}
	_, known := dataExistenceStatusCodes[code]
	return known
}

// responseContractUnavailable completes a decoded 200 response that violated
// the wire contract (missing is_partial) or reported a deterministic backend
// status as UNAVAILABLE with a bounded detail. DataState and Delivery describe
// series already streamed to the sink so the completion conserves them.
func (client *Client) responseContractUnavailable(
	attempt queryIdentity,
	reason execution.ReasonCode,
	detail string,
	dataState execution.DataState,
	delivery execution.SeriesDelivery,
	resultTableIDs []string,
	stats execution.ProviderStats,
) execution.ProviderCompletion {
	completion := client.unavailableCompletion(attempt, reason, detail)
	completion.DataState = dataState
	completion.Delivery = delivery
	completion.RouteFacts.ResultTableIDs = append([]string(nil), resultTableIDs...)
	completion.Stats = stats
	return completion
}

// nullDimension is the JSON value bound to a declared identity dimension that
// the provider series does not carry.
var nullDimension = json.RawMessage("null")

// normalizeSeries converts one UQ series into an immutable canonical batch. It
// also returns how many declared identity fields were absent from the series
// group keys and were bound to null.
//
// Python (alarm_backends/service/access/data/records.py, dimension extraction
// in both the module-level and the record-level helper) does
// dimensions[field] = raw_data.get(field): an absent dimension becomes None,
// the record continues and the dimensions md5 includes that None. Mirroring
// it here means a series that lacks the field and a series that carries an
// explicit null for it have the same identity digest, exactly as in Python
// where None is the value in both cases. Series that carry the field keep
// their previous identity unchanged.
func normalizeSeries(spec execution.PhysicalQuerySpec, ref execution.ProviderResultRef, source responseSeries, receivedAt int64) (execution.ProviderSeriesBatch, uint64, error) {
	batch, facts, _, err := normalizeSeriesKeeping(spec, ref, source, receivedAt, false)
	return batch, facts.nullIdentityFields, err
}

// normalizedFacts is what normalizing one series counted beside its batch:
// the identity fields bound to null, and the points let go.
type normalizedFacts struct {
	nullIdentityFields uint64
	dropped            observability.PointDrops
}

// normalizeSeriesKeeping is normalizeSeries, and with keepIDs the record ids
// it derived, in the Dataset's order: a named-outputs query keeps them for
// its legacy points (noteDelivered) from this derivation, as the Dataset
// keeps none.
func normalizeSeriesKeeping(spec execution.PhysicalQuerySpec, ref execution.ProviderResultRef, source responseSeries, receivedAt int64, keepIDs bool) (execution.ProviderSeriesBatch, normalizedFacts, []string, error) {
	var none normalizedFacts
	if len(source.Columns) == 0 || len(source.Columns) != len(source.Types) || (spec.PlanFacts.Normalization.Version != "uq-polling-normalization-v1" && len(source.GroupKeys) != len(source.GroupValues)) {
		return execution.ProviderSeriesBatch{}, none, nil, errors.New("alarmd access uq: invalid series schema")
	}
	dimensions := make(map[string]json.RawMessage, len(source.GroupKeys))
	for index, key := range source.GroupKeys {
		key = stripTableSuffix(key)
		if alias, ok := spec.PlanFacts.Normalization.DimensionAliases[key]; ok {
			key = alias
		}
		if _, exists := dimensions[key]; exists {
			return execution.ProviderSeriesBatch{}, none, nil, errors.New("alarmd access uq: duplicate normalized group key")
		}
		encoded := nullDimension
		if index < len(source.GroupValues) {
			encoded = source.GroupValues[index]
		}
		var scalar any
		if err := json.Unmarshal(encoded, &scalar); err != nil {
			return execution.ProviderSeriesBatch{}, none, nil, err
		}
		switch scalar.(type) {
		case nil, string, float64, bool:
		default:
			return execution.ProviderSeriesBatch{}, none, nil, errors.New("alarmd access uq: nonscalar group value")
		}
		dimensions[key] = encoded
	}
	// The identity is the one every provider of the group derives
	// (execution.DeriveSeriesIdentity). It keeps the canonical encoding of
	// its fields: every record carries the same fields, and the series'
	// delivery digest takes their encoding from here rather than making it
	// again.
	seriesIdentity, err := execution.DeriveSeriesIdentity(spec.PlanFacts, dimensions)
	if err != nil {
		return execution.ProviderSeriesBatch{}, none, nil, err
	}
	identityFields, identity, nullIdentityFields := seriesIdentity.Fields, seriesIdentity.Encoding, seriesIdentity.NullFields
	dimensionDigest := identity.Digest
	var dropped observability.PointDrops
	records := make([]contract.CanonicalRecordV2, 0, len(source.Values))
	lastTime := int64(-1)
	// Once a series (014 next9 ⑤ R, T): which columns are the time and the
	// value, and the record id deriver of the series - its version and
	// series hashed once, each point continuing from them with its time, the
	// ids DeriveRecordIDV2 gives. Each refusal is the one a row would have
	// met, met at the first row.
	columns := rowColumnsOf(source.Columns, spec.PlanFacts.QueryList)
	deriver, deriverErr := contract.NewRecordIDDeriverV2(dimensionDigest)
	for _, row := range source.Values {
		if len(row) != len(source.Columns) {
			return execution.ProviderSeriesBatch{}, none, nil, errors.New("alarmd access uq: row width differs from columns")
		}
		timestamp, value, err := columns.facts(row)
		if err != nil {
			return execution.ProviderSeriesBatch{}, none, nil, err
		}
		sourceTime, err := spec.PlanFacts.Normalization.NormalizeSourceTime(timestamp)
		if err != nil {
			return execution.ProviderSeriesBatch{}, none, nil, err
		}
		if sourceTime <= lastTime {
			return execution.ProviderSeriesBatch{}, none, nil, errors.New("alarmd access uq: source order contract broken")
		}
		lastTime = sourceTime
		// A point outside the range the query accepts is not this window's:
		// let go, and counted by the side it fell on - never silently.
		if sourceTime < spec.AcceptedRange.Start {
			dropped.OutsideRangeBefore++
			continue
		}
		if sourceTime >= spec.AcceptedRange.End {
			dropped.OutsideRangeAfter++
			continue
		}
		if spec.PlanFacts.NotTimeAlign && !onRequestGrid(spec, sourceTime) {
			return execution.ProviderSeriesBatch{}, none, nil, errOffRequestGrid
		}
		if deriverErr != nil {
			return execution.ProviderSeriesBatch{}, none, nil, deriverErr
		}
		recordID, err := deriver.Derive(sourceTime)
		if err != nil {
			return execution.ProviderSeriesBatch{}, none, nil, err
		}
		records = append(records, contract.CanonicalRecordV2{RecordID: recordID, SourceTime: sourceTime,
			BusinessID:        spec.PlanFacts.BusinessID,
			DimensionIdentity: contract.DimensionIdentityV2{Fields: identityFields, Digest: dimensionDigest},
			Values:            map[string]json.RawMessage{spec.PlanFacts.Normalization.CanonicalValueField: value},
			Dimensions:        dimensions, ReceivedTime: receivedAt})
	}
	// Every id was derived just above from the series digest and the
	// point's time, so the Dataset keeps none and derives them again only
	// for the window that reads the series.
	dataset := execution.NewDatasetOfDerivedRecordIDs(records)
	digest, err := contract.DeriveSeriesRecordsDigestV2("alarmd-provider-series-delivery-v1", records, identity)
	if err != nil {
		return execution.ProviderSeriesBatch{}, none, nil, err
	}
	var recordIDs []string
	if keepIDs {
		recordIDs = make([]string, len(records))
		for index := range records {
			recordIDs[index] = records[index].RecordID
		}
	}
	return execution.ProviderSeriesBatch{PhysicalQuery: spec.Digest, CompletionRef: ref, Dataset: dataset,
		Delivery: execution.SeriesDelivery{PhysicalQuery: spec.Digest, QueryRevision: spec.PlanFacts.QueryRevision,
			Series: 1, Records: uint64(len(records)), Digest: digest}}, normalizedFacts{nullIdentityFields: nullIdentityFields, dropped: dropped}, recordIDs, nil
}

// rowColumns is which of a series' columns are its time and its value, found
// once for its rows: the last time column, the first value column, else the
// first column a query names; err when either is missing, a row's refusal.
type rowColumns struct {
	timeIndex, valueIndex int
	err                   error
}

func rowColumnsOf(columns []string, queries []execution.QueryClause) rowColumns {
	timeIndex, valueIndex := -1, -1
	for index, name := range columns {
		switch name {
		case "_time", "_time_":
			timeIndex = index
		case "_result", "_result_", "_value", "_value_":
			if valueIndex < 0 {
				valueIndex = index
			}
		}
	}
	if valueIndex < 0 {
		for _, query := range queries {
			for index, name := range columns {
				if name == query.ReferenceName {
					valueIndex = index
					break
				}
			}
			if valueIndex >= 0 {
				break
			}
		}
	}
	if timeIndex < 0 || valueIndex < 0 {
		return rowColumns{err: errors.New("alarmd access uq: time or result column is missing")}
	}
	return rowColumns{timeIndex: timeIndex, valueIndex: valueIndex}
}

// facts is a row's source time and its value's canonical form.
func (columns rowColumns) facts(row []json.RawMessage) (int64, json.RawMessage, error) {
	if columns.err != nil {
		return 0, nil, columns.err
	}
	timeValue, err := rowSourceTime(row[columns.timeIndex])
	if err != nil {
		return 0, nil, err
	}
	canonicalValue, err := contract.CanonicalScalarV2(row[columns.valueIndex])
	if err != nil {
		return 0, nil, err
	}
	return timeValue, json.RawMessage(canonicalValue), nil
}

// rowSourceTime is a row's time as a json.Number decoded and read as an
// int64 gives it, each refusal by the same error. A bare decimal integer
// token - a minus, then zero or digits not led by zero, JSON whitespace
// around - is read byte by byte; any other writing is decoded as before: a
// quoted number, an escape, a fraction, an exponent, null.
func rowSourceTime(raw json.RawMessage) (int64, error) {
	if token, ok := bareDecimalToken(raw); ok {
		value, err := strconv.ParseInt(token, 10, 64)
		if err != nil {
			return 0, errors.New("alarmd access uq: non-integer source time")
		}
		return value, nil
	}
	var timestamp json.Number
	if err := json.Unmarshal(raw, &timestamp); err != nil {
		return 0, errors.New("alarmd access uq: invalid source time")
	}
	timeValue, err := timestamp.Int64()
	if err != nil {
		return 0, errors.New("alarmd access uq: non-integer source time")
	}
	return timeValue, nil
}

// bareDecimalToken is raw's integer token when raw is one and nothing else
// but JSON whitespace: the JSON grammar's integer, -0 among them.
func bareDecimalToken(raw []byte) (string, bool) {
	start, end := 0, len(raw)
	for start < end && isJSONSpace(raw[start]) {
		start++
	}
	for end > start && isJSONSpace(raw[end-1]) {
		end--
	}
	digits := start
	if digits < end && raw[digits] == '-' {
		digits++
	}
	if digits == end {
		return "", false
	}
	if raw[digits] == '0' {
		if digits+1 != end {
			return "", false
		}
		return string(raw[start:end]), true
	}
	for index := digits; index < end; index++ {
		if raw[index] < '0' || raw[index] > '9' {
			return "", false
		}
	}
	return string(raw[start:end]), true
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func stripTableSuffix(value string) string {
	index := strings.LastIndex(value, "_table")
	if index < 0 || index+6 == len(value) {
		return value
	}
	for _, char := range value[index+6:] {
		if char < '0' || char > '9' {
			return value
		}
	}
	return value[:index]
}

// errOffRequestGrid is a series of an unaligned query - a Plan detected more
// often than it aggregates - with a point that is not where its request's
// buckets are: the storage bucketed on its own grid, the aggregation
// interval's from the epoch, whatever start it was asked for.
var errOffRequestGrid = errors.New("alarmd access uq: unaligned query answered off its request's grid")

// onRequestGrid says whether an unaligned query's point sits where its
// request's buckets start: the accepted range's start plus a whole number of
// request steps.
func onRequestGrid(spec execution.PhysicalQuerySpec, sourceTime int64) bool {
	step := spec.PlanFacts.RequestStepMillis() / 1000
	if step <= 0 {
		return true
	}
	return (sourceTime-spec.AcceptedRange.Start)%step == 0
}

// answerPhases splits a query answered at answered - its response's headers
// in - into the wait before them, the provider's, and the body after, read
// and decoded, alarmd's.
func answerPhases(started, answered, done time.Time) (wait, body, bodyMicros uint64) {
	return uint64(answered.Sub(started).Milliseconds()), uint64(done.Sub(answered).Milliseconds()), uint64(done.Sub(answered).Microseconds())
}
