// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package feed

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Shopify/sarama"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisscript"
)

// The marks every point and message of a run carries: a dimension on every
// point, which survives the clean, and the message key and a header.
const (
	RunDimension = "alarmd_feed_run"
	RunHeader    = "alarmd-feed-run"
)

// DefaultTarget is the target a series carries when it names none: the
// custom report clean rule refuses an entry without one.
const DefaultTarget = "192.0.2.1"

// FormatCustomReport is the one raw format the feed writes.
const FormatCustomReport = "custom_report"

// The bounds of a send. One message is written per tick, with one entry per
// series, at most one tick a second: the rate in messages and in bytes is
// bounded by those and by a message's size.
const (
	MinIntervalMS   = 1000
	MaxSeries       = 50
	MaxMessageBytes = 256 << 10
	MaxCallDuration = 100 * time.Second
	MaxCallMessages = 2000
	MaxRunDuration  = 30 * time.Minute
	MaxRunMessages  = 36000
	// RunRetention is how long a run's record is kept after its last write.
	RunRetention = 24 * time.Hour
	// lockTTL bounds the one send or creation that runs at a time, for a
	// process that stopped holding it. A call ends by callBudget, before
	// the lock does, and keeps the rest for closing and releasing.
	lockTTL = 2 * time.Minute
)

// The time a call takes. One request to a broker is bounded by the client's
// dial, write and read timeouts; the producer waits no longer for an
// acknowledgement, and topic creation no longer for the controller, than a
// read may take. A send stops before a tick it could not finish by
// callBudget, which is MaxCallDuration with room for opening the session
// and the last write: the channel's own bound on an exec call is 2 min.
const (
	dialTimeout     = 3 * time.Second
	writeTimeout    = 3 * time.Second
	readTimeout     = 6 * time.Second
	brokerWaitBound = 5 * time.Second
	requestBound    = dialTimeout + writeTimeout + readTimeout
	callBudget      = MaxCallDuration + 15*time.Second
)

// The refusals of a send.
const (
	// CodeTopicNotOurs: the topic is not in the registry, whatever its name.
	CodeTopicNotOurs = "topic_not_ours"
	// CodeTopicAbsent: the topic is registered and the cluster does not have
	// it: nothing is written, which on a broker creating topics on demand
	// would create it.
	CodeTopicAbsent = "topic_absent"
	// CodeLimitExceeded is followed by ":" and the bound.
	CodeLimitExceeded = "limit_exceeded"
	// CodeBusy: another send runs.
	CodeBusy = "feed_busy"
	// CodeRunUnknown: no record of the run named (never started, or kept
	// past RunRetention); CodeRunMismatch: it was started on another topic,
	// DataId or interval.
	CodeRunUnknown  = "run_unknown"
	CodeRunMismatch = "run_mismatch"
	// CodeInvalidRequest: a series, metric or rule the feed cannot write.
	CodeInvalidRequest = "invalid_request"
	// CodeCallDeadline: the call stopped before a tick it could not have
	// written within its budget; the ticks before it are written and
	// recorded, and the receipt says how many.
	CodeCallDeadline = "call_deadline"
)

// Series is a set of dimensions every metric is written under, and the
// target its entries carry (DefaultTarget when empty).
type Series struct {
	Dimensions map[string]string `json:"dimensions"`
	Target     string            `json:"target,omitempty"`
}

// Rule is how a metric's value is chosen at a tick: exactly one of a
// constant, a list taken in turn (Values[tick % len]), and a crossing every
// Every ticks (Over at ticks Every-1, 2*Every-1, ..., Base otherwise).
type Rule struct {
	Constant *float64  `json:"constant,omitempty"`
	Values   []float64 `json:"values,omitempty"`
	Cross    *Cross    `json:"cross,omitempty"`
}

// Cross is a value crossing a threshold once every Every ticks.
type Cross struct {
	Base  float64 `json:"base"`
	Over  float64 `json:"over"`
	Every int64   `json:"every"`
}

// At is the rule's value at tick.
func (r Rule) At(tick int64) float64 {
	switch {
	case r.Constant != nil:
		return *r.Constant
	case len(r.Values) > 0:
		return r.Values[tick%int64(len(r.Values))]
	case r.Cross != nil && (tick+1)%r.Cross.Every == 0:
		return r.Cross.Over
	case r.Cross != nil:
		return r.Cross.Base
	}
	return 0
}

func (r Rule) check() error {
	set := 0
	if r.Constant != nil {
		set++
		if !finite(*r.Constant) {
			return errors.New("constant is not a finite number")
		}
	}
	if r.Values != nil {
		set++
		if len(r.Values) == 0 {
			return errors.New("values is empty")
		}
		for _, value := range r.Values {
			if !finite(value) {
				return errors.New("a value is not a finite number")
			}
		}
	}
	if r.Cross != nil {
		set++
		if r.Cross.Every < 1 || !finite(r.Cross.Base) || !finite(r.Cross.Over) {
			return errors.New("cross takes finite base and over and every of at least 1")
		}
	}
	if set != 1 {
		return errors.New("a rule is exactly one of constant, values and cross")
	}
	return nil
}

func finite(value float64) bool { return !math.IsNaN(value) && !math.IsInf(value, 0) }

// SendRequest is one feed.send call: Ticks ticks of a run, one message each,
// on a registered topic. Run empty starts a run; a run continues on the topic,
// DataId and interval it started with, and its ticks keep its anchor.
type SendRequest struct {
	Topic             string          `json:"topic"`
	DataID            int64           `json:"data_id"`
	Run               string          `json:"run,omitempty"`
	Format            string          `json:"format"`
	Series            []Series        `json:"series"`
	Metrics           map[string]Rule `json:"metrics"`
	IntervalMS        int64           `json:"interval_ms"`
	Ticks             int64           `json:"ticks"`
	EventTimeOffsetMS int64           `json:"event_time_offset_ms"`
}

// SentMessage is one message written: its tick, where it landed, the event
// time its points carry and the timestamp written on the message.
type SentMessage struct {
	Tick        int64 `json:"tick"`
	Partition   int32 `json:"partition"`
	Offset      int64 `json:"offset"`
	EventTimeMS int64 `json:"event_time_ms"`
	TimestampMS int64 `json:"timestamp_ms"`
	Bytes       int   `json:"bytes"`
}

// Segment is one call's schedule within a run: what its ticks carried.
type Segment struct {
	FromTick          int64           `json:"from_tick"`
	Ticks             int64           `json:"ticks"`
	Series            []Series        `json:"series"`
	Metrics           map[string]Rule `json:"metrics"`
	EventTimeOffsetMS int64           `json:"event_time_offset_ms"`
}

// TickRange is the ticks from From to To, both included.
type TickRange struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// RunRecord is a run as kept: where it writes, its anchor, the next tick,
// the ticks it skipped and each call's schedule. The messages are kept
// beside it.
type RunRecord struct {
	Run        string      `json:"run"`
	Topic      string      `json:"topic"`
	DataID     int64       `json:"data_id"`
	Format     string      `json:"format"`
	IntervalMS int64       `json:"interval_ms"`
	AnchorMS   int64       `json:"anchor_ms"`
	NextTick   int64       `json:"next_tick"`
	Messages   int64       `json:"messages"`
	Skipped    []TickRange `json:"skipped"`
	Segments   []Segment   `json:"segments"`
	LastSentAt *time.Time  `json:"last_sent_at,omitempty"`
}

// SendReceipt is what one call wrote: the run, the ticks it skipped before
// its first, the messages, and the tick a next call starts from.
type SendReceipt struct {
	Run      string        `json:"run"`
	Topic    string        `json:"topic"`
	Skipped  *TickRange    `json:"skipped,omitempty"`
	Sent     int           `json:"sent"`
	Messages []SentMessage `json:"messages"`
	NextTick int64         `json:"next_tick"`
	Protocol string        `json:"protocol"`
}

// acquire takes the lock one send or topic creation holds at a time, and
// the release that gives it back while it is still the caller's.
func (p *Provider) acquire(ctx context.Context) (func(), error) {
	token := randomToken()
	held, err := p.store.SetNX(ctx, p.lockKey(), token, lockTTL).Result()
	if err != nil {
		return nil, &Error{Code: CodeStoreFailed, Message: "the lock could not be taken: " + err.Error()}
	}
	if !held {
		return nil, &Error{Code: CodeBusy, Message: "another send or topic creation is running; one runs at a time"}
	}
	return func() {
		release, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = releaseLock.Run(release, p.store, []string{p.lockKey()}, token).Err()
	}, nil
}

// releaseLock deletes the lock if it is still the holder's.
var releaseLock = redisscript.New("feed_lock_release", `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

func (p *Provider) lockKey() string               { return p.prefix + "feed.lock" }
func (p *Provider) runKey(run string) string      { return p.prefix + "feed.run:" + run }
func (p *Provider) messagesKey(run string) string { return p.prefix + "feed.run:" + run + ":messages" }

func limit(bound, message string) error {
	return &Error{Code: CodeLimitExceeded + ":" + bound, Message: message}
}

// checkSend refuses a request the feed would not write, before anything is
// read or held.
func checkSend(request SendRequest) error {
	if !strings.HasPrefix(request.Topic, TopicPrefix) {
		return &Error{Code: CodeTopicNameRefused, Message: "the feed writes only topics named " + TopicPrefix + "<suffix>"}
	}
	if request.Format != FormatCustomReport {
		return &Error{Code: CodeInvalidRequest, Message: "format is " + FormatCustomReport}
	}
	if request.IntervalMS < MinIntervalMS {
		return &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("interval_ms is at least %d", MinIntervalMS)}
	}
	if request.Ticks < 1 {
		return &Error{Code: CodeInvalidRequest, Message: "ticks is at least 1"}
	}
	if len(request.Series) == 0 || len(request.Metrics) == 0 {
		return &Error{Code: CodeInvalidRequest, Message: "a send names at least one series and one metric"}
	}
	if len(request.Series) > MaxSeries {
		return limit("series", fmt.Sprintf("a send writes at most %d series", MaxSeries))
	}
	if request.Ticks > MaxCallMessages {
		return limit("call_messages", fmt.Sprintf("a call writes at most %d messages", MaxCallMessages))
	}
	if time.Duration(request.Ticks*request.IntervalMS)*time.Millisecond > MaxCallDuration {
		return limit("call_duration", fmt.Sprintf("a call's ticks span at most %s", MaxCallDuration))
	}
	for i, series := range request.Series {
		for name := range series.Dimensions {
			if name == "" {
				return &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("series %d has a dimension with no name", i)}
			}
			if name == RunDimension {
				return &Error{Code: CodeInvalidRequest, Message: fmt.Sprintf("series %d uses %s, the dimension the feed marks its points with", i, RunDimension)}
			}
		}
	}
	for name, rule := range request.Metrics {
		if name == "" {
			return &Error{Code: CodeInvalidRequest, Message: "a metric has no name"}
		}
		if err := rule.check(); err != nil {
			return &Error{Code: CodeInvalidRequest, Message: "metric " + name + ": " + err.Error()}
		}
	}
	return nil
}

// Send writes request's ticks, each at its planned time, anchor + tick x
// interval: a run's ticks keep the anchor of its first call. A tick whose
// planned time passed more than an interval before the call is not written
// late: the ticks from the run's next one to the one due now are recorded as
// skipped. Each message is recorded as it is written; a failure stops the
// call, and what was written stays recorded.
func (p *Provider) Send(ctx context.Context, request SendRequest) (SendReceipt, error) {
	if err := checkSend(request); err != nil {
		return SendReceipt{}, err
	}
	deadline := p.now().Add(callBudget)
	ctx, cancel := context.WithTimeout(ctx, callBudget)
	defer cancel()
	release, err := p.acquire(ctx)
	if err != nil {
		return SendReceipt{}, err
	}
	defer release()
	entries, err := p.entries(ctx)
	if err != nil {
		return SendReceipt{}, err
	}
	state := ""
	for _, entry := range entries {
		if entry.Name == request.Topic {
			state = entry.State
		}
	}
	if state == "" {
		return SendReceipt{}, &Error{Code: CodeTopicNotOurs, Message: "the feed writes only the topics feed.topic_create registered"}
	}
	if state != TopicReady {
		return SendReceipt{}, &Error{Code: CodeTopicNotReady, Message: "the topic is registered " + state + "; " + StuckGuidance}
	}
	record, err := p.runFor(ctx, request)
	if err != nil {
		return SendReceipt{}, err
	}
	nowMS := p.now().UnixMilli()
	first := record.NextTick
	if due := (nowMS - record.AnchorMS) / record.IntervalMS; due > first {
		first = due
	}
	last := first + request.Ticks - 1
	if time.Duration((last+1)*record.IntervalMS)*time.Millisecond > MaxRunDuration {
		return SendReceipt{}, limit("run_duration", fmt.Sprintf("a run's ticks span at most %s from its anchor", MaxRunDuration))
	}
	if record.Messages+request.Ticks > MaxRunMessages {
		return SendReceipt{}, limit("run_messages", fmt.Sprintf("a run writes at most %d messages", MaxRunMessages))
	}
	session, err := p.open()
	if err != nil {
		return SendReceipt{}, err
	}
	defer session.close()
	onCluster, err := session.topics()
	if err != nil {
		return SendReceipt{}, err
	}
	if !onCluster[request.Topic] {
		return SendReceipt{}, &Error{Code: CodeTopicAbsent, Message: "the cluster does not have the registered topic " + request.Topic}
	}
	producer, err := sarama.NewSyncProducerFromClient(session.client)
	if err != nil {
		return SendReceipt{}, &Error{Code: CodeKafkaFailed, Message: "no producer on the cluster: " + err.Error()}
	}
	defer func() { _ = producer.Close() }()

	receipt := SendReceipt{Run: record.Run, Topic: record.Topic, Messages: []SentMessage{}, NextTick: first, Protocol: session.protocol}
	defer func() {
		if record.LastSentAt != nil {
			p.markSent(request.Topic, *record.LastSentAt)
		}
	}()
	if first > record.NextTick {
		skipped := TickRange{From: record.NextTick, To: first - 1}
		receipt.Skipped = &skipped
		record.Skipped = append(record.Skipped, skipped)
	}
	record.Segments = append(record.Segments, Segment{FromTick: first, Ticks: request.Ticks, Series: request.Series,
		Metrics: request.Metrics, EventTimeOffsetMS: request.EventTimeOffsetMS})
	record.NextTick = first
	if err := p.saveRun(ctx, record); err != nil {
		return receipt, err
	}
	for tick := first; tick <= last; tick++ {
		planned := record.AnchorMS + tick*record.IntervalMS
		if wait := time.Duration(planned-p.now().UnixMilli()) * time.Millisecond; wait > 0 {
			if err := p.sleep(ctx, wait); err != nil {
				return receipt, &Error{Code: CodeCallDeadline, Message: fmt.Sprintf("the call ended before tick %d, %d written: %v", tick, receipt.Sent, err)}
			}
		}
		if p.now().Add(requestBound).After(deadline) {
			return receipt, &Error{Code: CodeCallDeadline, Message: fmt.Sprintf("stopped before tick %d, %d written: a write may take %s and the call's %s budget ends sooner; continue the run with the next call",
				tick, receipt.Sent, requestBound, callBudget)}
		}
		eventMS := planned + request.EventTimeOffsetMS
		raw, err := EncodeCustomReport(Shell{DataID: record.DataID, GSEIndex: tick, Time: time.UnixMilli(eventMS)},
			pointsAt(request.Series, request.Metrics, tick, eventMS, record.Run))
		if err != nil {
			return receipt, err
		}
		if len(raw) > MaxMessageBytes {
			return receipt, limit("message_bytes", fmt.Sprintf("tick %d encodes to %d bytes; a message is at most %d", tick, len(raw), MaxMessageBytes))
		}
		stamp := p.now().Truncate(time.Millisecond)
		partition, offset, err := producer.SendMessage(&sarama.ProducerMessage{Topic: record.Topic, Key: sarama.StringEncoder(record.Run),
			Value: sarama.ByteEncoder(raw), Headers: []sarama.RecordHeader{{Key: []byte(RunHeader), Value: []byte(record.Run)}}, Timestamp: stamp})
		if err != nil {
			return receipt, &Error{Code: CodeKafkaFailed, Message: fmt.Sprintf("tick %d was not written: %v", tick, err)}
		}
		sent := SentMessage{Tick: tick, Partition: partition, Offset: offset, EventTimeMS: eventMS, TimestampMS: stamp.UnixMilli(), Bytes: len(raw)}
		receipt.Messages = append(receipt.Messages, sent)
		receipt.Sent++
		record.NextTick, record.Messages = tick+1, record.Messages+1
		at := stamp.UTC()
		record.LastSentAt = &at
		receipt.NextTick = record.NextTick
		if err := p.recordMessage(ctx, record, sent); err != nil {
			return receipt, err
		}
	}
	return receipt, nil
}

// runFor is the run a request continues, or a new one anchored now.
func (p *Provider) runFor(ctx context.Context, request SendRequest) (RunRecord, error) {
	if request.Run == "" {
		id, err := uuid.NewV7()
		if err != nil {
			return RunRecord{}, err
		}
		return RunRecord{Run: id.String(), Topic: request.Topic, DataID: request.DataID, Format: request.Format,
			IntervalMS: request.IntervalMS, AnchorMS: p.now().UnixMilli(), Skipped: []TickRange{}}, nil
	}
	record, err := p.readRun(ctx, request.Run)
	if err != nil {
		return RunRecord{}, err
	}
	if record.Topic != request.Topic || record.DataID != request.DataID || record.IntervalMS != request.IntervalMS || record.Format != request.Format {
		return RunRecord{}, &Error{Code: CodeRunMismatch, Message: fmt.Sprintf("run %s writes topic %s, DataId %d, every %d ms, as %s", record.Run,
			record.Topic, record.DataID, record.IntervalMS, record.Format)}
	}
	return record, nil
}

func (p *Provider) readRun(ctx context.Context, run string) (RunRecord, error) {
	raw, err := p.store.Get(ctx, p.runKey(run)).Result()
	if errors.Is(err, redis.Nil) {
		return RunRecord{}, &Error{Code: CodeRunUnknown, Message: "no record of run " + run}
	}
	if err != nil {
		return RunRecord{}, &Error{Code: CodeStoreFailed, Message: "the run could not be read: " + err.Error()}
	}
	var record RunRecord
	if err := json.Unmarshal([]byte(raw), &record); err != nil || record.Run != run {
		return RunRecord{}, &Error{Code: CodeStoreFailed, Message: "the record of run " + run + " is not one the feed wrote"}
	}
	return record, nil
}

func (p *Provider) saveRun(ctx context.Context, record RunRecord) error {
	encoded, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := p.store.Set(ctx, p.runKey(record.Run), encoded, RunRetention).Err(); err != nil {
		return &Error{Code: CodeStoreFailed, Message: "the run could not be recorded: " + err.Error()}
	}
	return nil
}

// recordMessage keeps a written message beside its run and the run's progress.
func (p *Provider) recordMessage(ctx context.Context, record RunRecord, sent SentMessage) error {
	encoded, err := json.Marshal(sent)
	if err != nil {
		return err
	}
	if err := p.store.RPush(ctx, p.messagesKey(record.Run), encoded).Err(); err != nil {
		return &Error{Code: CodeStoreFailed, Message: fmt.Sprintf("tick %d was written and not recorded: %v", sent.Tick, err)}
	}
	if err := p.store.Expire(ctx, p.messagesKey(record.Run), RunRetention).Err(); err != nil {
		return &Error{Code: CodeStoreFailed, Message: fmt.Sprintf("tick %d was written and its record not kept: %v", sent.Tick, err)}
	}
	return p.saveRun(ctx, record)
}

// pointsAt is the entries of tick: one per series, every metric's value at
// the tick, the run's mark among the dimensions.
func pointsAt(series []Series, metrics map[string]Rule, tick, eventMS int64, run string) []Entry {
	at := time.UnixMilli(eventMS)
	out := make([]Entry, 0, len(series))
	for _, one := range series {
		dimensions := make(map[string]string, len(one.Dimensions)+1)
		for name, value := range one.Dimensions {
			dimensions[name] = value
		}
		dimensions[RunDimension] = run
		values := make(map[string]float64, len(metrics))
		for name, rule := range metrics {
			values[name] = rule.At(tick)
		}
		target := one.Target
		if target == "" {
			target = DefaultTarget
		}
		out = append(out, Entry{Metrics: values, Dimensions: dimensions, Time: at, Target: target})
	}
	return out
}

func randomToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// markSent writes when a send last wrote topic into its registry entry. It is
// a reading aid: a failure to write it is not the send's.
func (p *Provider) markSent(topic string, at time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := p.store.HGet(ctx, p.registryKey(), topic).Result()
	if err != nil {
		return
	}
	var entry Topic
	if json.Unmarshal([]byte(raw), &entry) != nil || entry.Name != topic {
		return
	}
	entry.LastSentAt = &at
	if encoded, err := json.Marshal(entry); err == nil {
		_ = p.store.HSet(ctx, p.registryKey(), topic, encoded).Err()
	}
}
