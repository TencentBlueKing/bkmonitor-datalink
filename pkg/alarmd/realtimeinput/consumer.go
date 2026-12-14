// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeinput

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/Shopify/sarama"
	"github.com/xdg-go/scram"

	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
)

// The SASL mechanisms a channel's Kafka cluster may name. None is PLAINTEXT.
const (
	SASLNone        = ""
	SASLSCRAMSHA256 = sarama.SASLTypeSCRAMSHA256
	SASLSCRAMSHA512 = sarama.SASLTypeSCRAMSHA512
)

// scramBrokerVersion is the protocol SCRAM needs: the client authenticates with SaslHandshake v1 and SaslAuthenticate,
// which brokers from 1.0.0 accept. A PLAINTEXT cluster is spoken to at the program's floor, which already has listing
// offsets by time (0.10.1.0).
const scramBrokerVersion = "1.0.0"

// Cluster is a channel's Kafka cluster as the values and the Secret give it, by the cluster name the channel record names;
// its credentials never come from Redis.
type Cluster struct {
	Name     string
	Brokers  []string
	SASL     string
	Username string
	Password string
}

// The outcomes of placing a partition by time. The set is closed.
const (
	// SeekAtTime: the partition holds data from the requested time; reading starts at its first message at or after it.
	SeekAtTime = "at_time"
	// SeekPastRetention: the requested time is older than what the partition keeps and data was dropped; reading starts at
	// the oldest message, and the stretch from the requested time to that message's data is a coverage gap.
	SeekPastRetention = "past_retention"
	// SeekPastEnd: nothing in the partition is at or after the requested time; reading starts at its end.
	SeekPastEnd = "past_end"
	// SeekFailed: the offsets could not be listed; the partition is not read until a later placing succeeds.
	SeekFailed = "failed"
)

// SeekResults is the closed set of seek outcomes.
func SeekResults() []string {
	return []string{SeekAtTime, SeekPastRetention, SeekPastEnd, SeekFailed}
}

// Message is one inner message read from a partition, decoded. Err is a named decode failure, with no rows.
type Message struct {
	Partition int32
	Offset    int64
	// CreateTime is the message's Kafka timestamp, for the input-to-event latency.
	CreateTime time.Time
	Rows       []Row
	Err        error
}

// Lateness is L, what a partition's watermark stays behind the latest event time it read (016 section 3.3): the pause
// a rule change makes, 11.7 s at most measured, the Databus' p99 of 2.2 s and the collector's p99 of 4.7 s, about 19 s,
// and room besides. A message of a partition may hold points that far behind the latest event time read before it.
const Lateness = 30 * time.Second

// CoverageGap is data a partition no longer holds: from the requested time to the event time of the first row read after
// it.
type CoverageGap struct {
	Partition int32
	From      time.Time
	To        time.Time
}

// PartitionProgress is how far a partition has been read: the latest event time seen, and whether the reader has reached
// the partition's high watermark, which is what lets an idle partition's watermark follow the wall clock (design 016
// section 3.3).
type PartitionProgress struct {
	MaxEventTimeMs int64
	CaughtUp       bool
	Gap            *CoverageGap
	// Carried are the coverage gaps a group read as it was taken over, beside the reader's own: what a catch-up could not
	// read for it, kept in its progress once it reads the shared reader's (016 B6). The reader itself carries none.
	Carried []CoverageGap
	// DecodeGaps are the stretches of event time messages of the partition that could not be decoded may have held
	// (016 section 5.6): from the earlier of the latest event time read before the first of them and that message's
	// Kafka timestamp, less L, to the earliest event time of the next message decoded - its timestamp where it has no
	// row - or the latest failed message's timestamp where that is later. To is zero while none has decoded since: the
	// gap is open. A gap no message will close is closed at the latest failed message's timestamp plus L: a catch-up's,
	// as it lets its partition go, and a caught-up partition's that read nothing for a minute past that. Failures in a
	// row are one gap, and one starting within or at the end of the gap before it reopens that one; a partition placed
	// again keeps its gaps. In a group's progress, the gaps of what its catch-up read are among them.
	DecodeGaps []CoverageGap
	// Ready says the partition is placed and being read; a partition whose placing failed, or that the client closed, is
	// listed and not ready until a later refresh places it.
	Ready bool
}

// The reasons the client stops reading a partition by itself. The set is closed.
const (
	// PartitionClosedOutOfRange: the partition no longer holds the offset being read (retention passed it, or the log
	// was truncated); the next refresh places it by time again.
	PartitionClosedOutOfRange = "offset_out_of_range"
	// PartitionClosedOther: the client closed the partition for another reason.
	PartitionClosedOther = "closed"
)

// PartitionClosedReasons is the closed set of the reasons a partition stops being read by itself.
func PartitionClosedReasons() []string {
	return []string{PartitionClosedOutOfRange, PartitionClosedOther}
}

// Counts are the reader's named counts.
type Counts struct {
	mu sync.Mutex
	// decoded and failed are by decoder (DecoderNames), failed then by reason.
	decoded   map[string]uint64
	failed    map[string]map[string]uint64
	seeks     map[string]uint64
	badPoints map[string]uint64
	closed    map[string]uint64
	// readers are the shared readers counted into these counts, open: their partitions' lag is read as a snapshot is
	// taken. A catch-up is not one of them: it reads what was written before on purpose.
	readers map[*Reader]struct{}
}

// CountsSnapshot is a copy of the counts.
type CountsSnapshot struct {
	// Decoded and Failed are by decoder (DecoderNames), Failed then by reason (DecodeFailureReasons).
	Decoded   map[string]uint64
	Failed    map[string]map[string]uint64
	Seeks     map[string]uint64
	BadPoints map[string]uint64
	// Closed counts the partitions the client stopped reading by itself, by reason (PartitionClosedReasons).
	Closed map[string]uint64
	// LagMessages and LagSeconds are the most any partition of the shared readers is behind as the snapshot is taken
	// (016 B8 section 3): the messages from the next it reads to its high watermark, and for one behind, how long
	// before now the last message it read was written to Kafka - until one is, the time it was placed by. A partition
	// caught up is 0 either way, however quiet its topic. Lagging are the partitions furthest behind, at most
	// LaggingListed, the furthest first.
	LagMessages int64
	LagSeconds  float64
	Lagging     []PartitionLag
}

// LaggingListed is how many of the partitions furthest behind a snapshot lists.
const LaggingListed = 3

// PartitionLag is how far a partition of a shared reader is behind.
type PartitionLag struct {
	Topic     string
	Partition int32
	Messages  int64
	Seconds   float64
}

// NewCounts makes counts with every name of every closed set at zero.
func NewCounts() *Counts {
	counts := &Counts{readers: map[*Reader]struct{}{}, decoded: map[string]uint64{}, failed: map[string]map[string]uint64{},
		seeks: map[string]uint64{}, badPoints: map[string]uint64{}, closed: map[string]uint64{}}
	for _, decoder := range DecoderNames() {
		counts.decoded[decoder] = 0
		counts.failed[decoder] = map[string]uint64{}
		for _, reason := range DecodeFailureReasons() {
			counts.failed[decoder][reason] = 0
		}
	}
	for _, result := range SeekResults() {
		counts.seeks[result] = 0
	}
	for _, reason := range BadPointReasons() {
		counts.badPoints[reason] = 0
	}
	for _, reason := range PartitionClosedReasons() {
		counts.closed[reason] = 0
	}
	return counts
}

// ObservePartitionClosed counts a partition the client stopped reading by itself.
func (c *Counts) ObservePartitionClosed(reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed[reason]++
}

// ObserveDecode counts a message decoder decoded, or its named failure.
func (c *Counts) ObserveDecode(decoder string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var failure *DecodeFailure
	switch {
	case err == nil:
		c.decoded[decoder]++
	case errors.As(err, &failure):
		if c.failed[decoder] == nil {
			c.failed[decoder] = map[string]uint64{}
		}
		c.failed[decoder][failure.Reason]++
	}
}

// ObserveSeek counts a placing's outcome.
func (c *Counts) ObserveSeek(result string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seeks[result]++
}

// ObserveProjection counts a row that yields no point, by its named reason.
func (c *Counts) ObserveProjection(err error) {
	var bad *BadPoint
	if !errors.As(err, &bad) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.badPoints[bad.Reason]++
}

// track counts reader's partitions' lag into the snapshots, until untrack.
func (c *Counts) track(reader *Reader) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readers[reader] = struct{}{}
}

func (c *Counts) untrack(reader *Reader) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.readers, reader)
}

// Snapshot copies the counts, and reads the shared readers' lag at the time it is taken.
func (c *Counts) Snapshot() CountsSnapshot {
	c.mu.Lock()
	readers := make([]*Reader, 0, len(c.readers))
	for reader := range c.readers {
		readers = append(readers, reader)
	}
	c.mu.Unlock()
	// Each reader's lock is taken after the counts' is let go, one at a time: none is held waiting on another.
	now := time.Now()
	var lagging []PartitionLag
	for _, reader := range readers {
		lagging = append(lagging, reader.lag(now)...)
	}
	out := c.copied()
	sort.Slice(lagging, func(i, j int) bool {
		if lagging[i].Seconds != lagging[j].Seconds {
			return lagging[i].Seconds > lagging[j].Seconds
		}
		if lagging[i].Messages != lagging[j].Messages {
			return lagging[i].Messages > lagging[j].Messages
		}
		if lagging[i].Topic != lagging[j].Topic {
			return lagging[i].Topic < lagging[j].Topic
		}
		return lagging[i].Partition < lagging[j].Partition
	})
	for _, partition := range lagging {
		out.LagMessages = max(out.LagMessages, partition.Messages)
		out.LagSeconds = max(out.LagSeconds, partition.Seconds)
	}
	out.Lagging = lagging[:min(len(lagging), LaggingListed)]
	return out
}

// lag is how far each partition of the reader that is behind is, at now.
func (r *Reader) lag(now time.Time) []PartitionLag {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []PartitionLag
	for partition, state := range r.progress {
		if !state.ready || state.high <= state.next {
			continue
		}
		seconds := 0.0
		if !state.readAt.IsZero() {
			seconds = max(0, now.Sub(state.readAt).Seconds())
		}
		out = append(out, PartitionLag{Topic: r.topic, Partition: partition, Messages: state.high - state.next, Seconds: seconds})
	}
	return out
}

// copied copies the counts.
func (c *Counts) copied() CountsSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := CountsSnapshot{Decoded: map[string]uint64{}, Failed: map[string]map[string]uint64{}, Seeks: map[string]uint64{},
		BadPoints: map[string]uint64{}, Closed: map[string]uint64{}}
	for k, v := range c.decoded {
		out.Decoded[k] = v
	}
	for decoder, failed := range c.failed {
		out.Failed[decoder] = make(map[string]uint64, len(failed))
		for k, v := range failed {
			out.Failed[decoder][k] = v
		}
	}
	for k, v := range c.seeks {
		out.Seeks[k] = v
	}
	for k, v := range c.badPoints {
		out.BadPoints[k] = v
	}
	for k, v := range c.closed {
		out.Closed[k] = v
	}
	return out
}

// ClientConfig is the sarama configuration for reading a cluster: no consumer group and no offset commits; SCRAM when the
// cluster names it.
func ClientConfig(cluster Cluster, clientID string) (*sarama.Config, error) {
	config := sarama.NewConfig()
	config.ClientID = clientID
	config.Consumer.Return.Errors = true
	config.Consumer.Offsets.AutoCommit.Enable = false
	version := enginekafka.MinimumBrokerVersion
	switch cluster.SASL {
	case SASLNone:
	case SASLSCRAMSHA256, SASLSCRAMSHA512:
		if cluster.Username == "" || cluster.Password == "" {
			return nil, fmt.Errorf("realtime input cluster %q: %s needs a user and a password", cluster.Name, cluster.SASL)
		}
		version = scramBrokerVersion
		config.Net.SASL.Enable = true
		config.Net.SASL.Handshake = true
		config.Net.SASL.Version = sarama.SASLHandshakeV1
		config.Net.SASL.Mechanism = sarama.SASLMechanism(cluster.SASL)
		config.Net.SASL.User = cluster.Username
		config.Net.SASL.Password = cluster.Password
		hash := scram.SHA512
		if cluster.SASL == SASLSCRAMSHA256 {
			hash = scram.SHA256
		}
		config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient { return &scramClient{hash: hash} }
	default:
		return nil, fmt.Errorf("realtime input cluster %q: SASL mechanism %q is not supported", cluster.Name, cluster.SASL)
	}
	parsed, err := sarama.ParseKafkaVersion(version)
	if err != nil {
		return nil, err
	}
	config.Version = parsed
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("realtime input cluster %q: %w", cluster.Name, err)
	}
	return config, nil
}

// scramClient is sarama's SCRAM client over xdg-go/scram.
type scramClient struct {
	hash         scram.HashGeneratorFcn
	conversation *scram.ClientConversation
}

func (c *scramClient) Begin(user, password, authzID string) error {
	client, err := c.hash.NewClient(user, password, authzID)
	if err != nil {
		return err
	}
	c.conversation = client.NewConversation()
	return nil
}

func (c *scramClient) Step(challenge string) (string, error) { return c.conversation.Step(challenge) }

func (c *scramClient) Done() bool { return c.conversation.Done() }

// Reader reads every partition of one inner topic, assigned rather than joined: no consumer group, no committed offsets.
// Each partition is placed by time when it is first read, so a reader that starts or takes over reads from the earliest
// open period, less the margin, which the caller's From gives.
type Reader struct {
	client   sarama.Client
	consumer sarama.Consumer
	topic    string
	from     func() time.Time
	decode   Decoder
	handle   func(Message)
	counts   *Counts

	// dispatch is held for reading by every message handed over and every partition placed, and for writing by
	// Register, so a group registers between two messages of each partition and before any placing that reads From.
	dispatch sync.RWMutex

	mu       sync.Mutex
	progress map[int32]*partitionState
	open     map[int32]sarama.PartitionConsumer
	wg       sync.WaitGroup
	closed   bool
	// stops are a catch-up's positions by partition (NewCatchUp), nil for a shared reader; results is how it read each
	// partition so far, and done is closed once every one is read or failed.
	stops   map[int32]Position
	results map[int32]CatchUpResult
	done    chan struct{}
	// failing is how the topic has failed to decode since a message of it last did; a shared reader's alone.
	failing DecodeFailing
	// want is the partitions a shared reader reads (SetPartitions), nil for every one the topic lists; dropped is the
	// consumers of the partitions it let go of as no longer wanted, whose close is not the client's.
	want    map[int32]bool
	dropped map[sarama.PartitionConsumer]bool
	// listed is how many partitions the topic listed at the last refresh, zero before one.
	listed int32
}

// ListedPartitions is how many partitions the topic listed at the reader's last refresh, whichever it reads: the
// topic's P (016 section 4). Zero before the first.
func (r *Reader) ListedPartitions() int32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listed
}

// SetPartitions has a shared reader read only the partitions of want from its next refresh (RefreshPartitions) - nil
// for every partition the topic lists - letting go of the ones it reads that want leaves out, their progress with
// them, and placing the ones it adds by its time as any partition is (016 section 4: the pieces of a group split by
// salt each read the partitions their salts are written to). A catch-up reads the partitions it was given, and is not
// told.
func (r *Reader) SetPartitions(want map[int32]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if want == nil {
		r.want = nil
		return
	}
	r.want = make(map[int32]bool, len(want))
	for partition, wanted := range want {
		if wanted {
			r.want[partition] = true
		}
	}
}

// dropUnwantedLocked lets go of each partition read that the reader no longer wants: out of the reading and the
// progress, its consumer returned for closing outside the lock. r.mu is held.
func (r *Reader) dropUnwantedLocked() []sarama.PartitionConsumer {
	if r.want == nil || r.stops != nil {
		return nil
	}
	var drop []sarama.PartitionConsumer
	for partition, consumer := range r.open {
		if r.want[partition] {
			continue
		}
		delete(r.open, partition)
		delete(r.progress, partition)
		if r.dropped == nil {
			r.dropped = map[sarama.PartitionConsumer]bool{}
		}
		r.dropped[consumer] = true
		drop = append(drop, consumer)
	}
	for partition := range r.progress {
		// Listed and not read - its placing failed, or the client closed it - and no longer wanted.
		if _, reading := r.open[partition]; !reading && !r.want[partition] {
			delete(r.progress, partition)
		}
	}
	return drop
}

// The bounds past which a shared reader's topic is said to be failing to decode (016 section 5.6):
// DecodeFailingMessages messages in a row, none decoded since the first, which was read at least DecodeFailingAfter
// before - one period - so that neither one message of another shape nor a slow topic's few is taken for a topic that
// cannot be read, and a topic of one message in minutes is still said so.
const (
	DecodeFailingMessages = 3
	DecodeFailingAfter    = time.Minute
)

// DecodeFailing is how a shared reader's topic has failed to decode since a message of it last did: Failures messages
// in a row, the first read at Since, Reason the latest's (DecodeFailureReasons).
type DecodeFailing struct {
	Reason   string
	Since    time.Time
	Failures int
}

// DecodeFailing is how the topic has failed to decode since a message of it last did, and whether that is past the
// bounds at now. A catch-up never says so: it reads again what a shared reader read, and its failures are its group's
// decode gaps.
func (r *Reader) DecodeFailing(now time.Time) (DecodeFailing, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	failing := r.failing
	return failing, failing.Failures >= DecodeFailingMessages && now.Sub(failing.Since) >= DecodeFailingAfter
}

// observeFailing counts a message a shared reader read toward its topic failing to decode, or clears the count as one
// decodes. Called under the reader's lock.
func (r *Reader) observeFailing(err error) {
	if r.stops != nil {
		return
	}
	if err == nil {
		r.failing = DecodeFailing{}
		return
	}
	if r.failing.Failures == 0 {
		r.failing.Since = time.Now()
	}
	r.failing.Failures++
	var failure *DecodeFailure
	if errors.As(err, &failure) {
		r.failing.Reason = failure.Reason
	}
}

// partitionState is how far a partition has been read and what was last confirmed of its end.
type partitionState struct {
	maxEventTimeMs int64
	// readAt is the Kafka timestamp of the last message read, or until one is, the time the partition was placed by:
	// how old what the partition reads is (CountsSnapshot.LagSeconds).
	readAt time.Time
	// next is the offset the reader reads next, high the partition's high watermark as last confirmed, at confirmedAt: by a
	// fetch that returned messages, by the placing, or by a refresh listing the partition's newest offset.
	next, high  int64
	confirmedAt time.Time
	ready       bool
	gap         *CoverageGap
	// decodeGaps are the partition's DecodeGaps; while the last is open, failedAt is the latest Kafka timestamp of the
	// messages failed in it.
	decodeGaps []CoverageGap
	failedAt   time.Time
}

// decodeFailed opens a decode gap for a message of the partition that could not be decoded, written to Kafka at
// createTime: from the earlier of the latest event time read and createTime, less L - a host's clock ahead puts the
// latest event time past the message, whose period the gap still covers - or from the one there is. The gap open is
// kept instead, and the one before reopened where the new one would start within it or at its end.
func (state *partitionState) decodeFailed(partition int32, createTime time.Time) {
	from := createTime
	if state.maxEventTimeMs > 0 {
		if latest := time.UnixMilli(state.maxEventTimeMs).UTC(); from.IsZero() || latest.Before(from) {
			from = latest
		}
	}
	if !from.IsZero() {
		from = from.Add(-Lateness)
	}
	if n := len(state.decodeGaps); n > 0 {
		last := &state.decodeGaps[n-1]
		switch {
		case last.To.IsZero():
			if createTime.After(state.failedAt) {
				state.failedAt = createTime
			}
			return
		case !from.After(last.To):
			last.To, state.failedAt = time.Time{}, createTime
			return
		}
	}
	state.decodeGaps = append(state.decodeGaps, CoverageGap{Partition: partition, From: from})
	state.failedAt = createTime
}

// decoded closes the open decode gap of a message decoded, written to Kafka at createTime: at first, the earliest event
// time of its rows, or createTime where it has none (a message of no row the reader reads), or the latest failed
// message's Kafka timestamp where that is later - never before the gap's start. A message with neither closes none.
func (state *partitionState) decoded(first int64, createTime time.Time) {
	n := len(state.decodeGaps)
	if n == 0 || !state.decodeGaps[n-1].To.IsZero() {
		return
	}
	var to time.Time
	switch {
	case first > 0:
		to = time.UnixMilli(first).UTC()
	case !createTime.IsZero():
		to = createTime.UTC()
	default:
		return
	}
	last := &state.decodeGaps[n-1]
	if state.failedAt.After(to) {
		to = state.failedAt.UTC()
	}
	if to.Before(last.From) {
		to = last.From
	}
	last.To = to
}

// sealDecodeGap closes the open decode gap where no message to come will: at the latest failed message's Kafka
// timestamp plus L, the latest event time its rows could have - the latest event time read plus L where the messages had
// no timestamp - never before the gap's start. One with neither is kept open.
func (state *partitionState) sealDecodeGap() {
	n := len(state.decodeGaps)
	if n == 0 || !state.decodeGaps[n-1].To.IsZero() {
		return
	}
	at := state.failedAt
	if at.IsZero() && state.maxEventTimeMs > 0 {
		at = time.UnixMilli(state.maxEventTimeMs)
	}
	if at.IsZero() {
		return
	}
	last := &state.decodeGaps[n-1]
	last.To = at.Add(Lateness).UTC()
	if last.To.Before(last.From) {
		last.To = last.From
	}
}

// decodeQuiet is how long past the latest failed message's timestamp plus L a caught-up partition reads no message
// before its open decode gap is closed (sealDecodeGap): a partition one message failed on and then quiet, short of
// DecodeFailingMessages, would else read each period after it partial.
const decodeQuiet = time.Minute

// ForgetGaps is gaps less those that ended at or before before, in order; an open one is kept. gaps is reused.
func ForgetGaps(gaps []CoverageGap, before time.Time) []CoverageGap {
	kept := gaps[:0]
	for _, gap := range gaps {
		if gap.To.IsZero() || gap.To.After(before) {
			kept = append(kept, gap)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// The decoders a realtime topic's messages are read by, the decoder its decode counts are kept under (016 section
// 5.6): inner for an inner topic's, of either plugin source, basereport for a host basic table's.
const (
	DecoderInner      = "inner"
	DecoderBasereport = "basereport"
)

// DecoderNames is the closed set of the decoders' names.
func DecoderNames() []string { return []string{DecoderInner, DecoderBasereport} }

// Decoder decodes one message of a topic into its rows, counted under its Name: InnerDecoder for an inner topic's,
// DecodeBasereport over the fields read for a host basic table's.
type Decoder struct {
	Name   string
	Decode func(value []byte) ([]Row, error)
}

// InnerDecoder decodes an inner topic's messages.
var InnerDecoder = Decoder{Name: DecoderInner, Decode: DecodeInner}

// NewReader opens a client on the cluster and reads every partition the topic has now, each message decoded as an
// inner message. handle is called from one goroutine per partition.
func NewReader(cluster Cluster, clientID, topic string, from func() time.Time, handle func(Message), counts *Counts) (*Reader, error) {
	return newReader(cluster, clientID, topic, from, InnerDecoder, handle, counts, nil)
}

// NewReaderDecoding is NewReader with each message decoded by decode.
func NewReaderDecoding(cluster Cluster, clientID, topic string, from func() time.Time, decode Decoder, handle func(Message),
	counts *Counts) (*Reader, error) {
	return newReader(cluster, clientID, topic, from, decode, handle, counts, nil)
}

func newReader(cluster Cluster, clientID, topic string, from func() time.Time, decode Decoder, handle func(Message), counts *Counts,
	stops map[int32]Position) (*Reader, error) {
	if decode.Decode == nil {
		decode = InnerDecoder
	}
	config, err := ClientConfig(cluster, clientID)
	if err != nil {
		return nil, err
	}
	client, err := sarama.NewClient(cluster.Brokers, config)
	if err != nil {
		return nil, fmt.Errorf("realtime input cluster %q: %w", cluster.Name, err)
	}
	consumer, err := sarama.NewConsumerFromClient(client)
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	reader := &Reader{client: client, consumer: consumer, topic: topic, from: from, decode: decode, handle: handle, counts: counts,
		progress: map[int32]*partitionState{}, open: map[int32]sarama.PartitionConsumer{}, stops: stops,
		results: map[int32]CatchUpResult{}, done: make(chan struct{})}
	if err := reader.RefreshPartitions(); err != nil {
		_ = reader.Close()
		return nil, err
	}
	if stops == nil && counts != nil {
		counts.track(reader)
	}
	return reader, nil
}

// RefreshPartitions reads the topic's partitions from the cluster's metadata, which the channel record does not carry
// (bindings are widened in place), and starts reading any it is not reading yet, each placed by time. A partition whose
// placing failed, or that the client closed, is placed again. A partition being read has its end confirmed: its newest
// offset is listed, which is what keeps an idle partition caught up.
func (r *Reader) RefreshPartitions() error {
	if err := r.client.RefreshMetadata(r.topic); err != nil {
		return fmt.Errorf("realtime input topic %q metadata: %w", r.topic, err)
	}
	partitions, err := r.client.Partitions(r.topic)
	if err != nil {
		return fmt.Errorf("realtime input topic %q partitions: %w", r.topic, err)
	}
	sort.Slice(partitions, func(i, j int) bool { return partitions[i] < partitions[j] })
	r.mu.Lock()
	r.listed = int32(len(partitions))
	drop := r.dropUnwantedLocked()
	want := r.want
	r.mu.Unlock()
	for _, consumer := range drop {
		consumer.AsyncClose()
	}
	if r.stops != nil {
		// A catch-up reads the partitions it was given, each placed once: one the topic no longer lists is failed.
		listed := make(map[int32]bool, len(partitions))
		for _, partition := range partitions {
			listed[partition] = true
		}
		r.mu.Lock()
		for partition := range r.stops {
			if !listed[partition] {
				r.finishLocked(partition, false)
			}
		}
		r.mu.Unlock()
	}
	for _, partition := range partitions {
		r.mu.Lock()
		_, reading := r.open[partition]
		closed := r.closed
		_, given := r.stops[partition]
		_, finished := r.results[partition]
		r.mu.Unlock()
		if r.stops != nil && (!given || finished) {
			continue
		}
		if r.stops == nil && want != nil && !want[partition] {
			continue
		}
		if closed {
			return nil
		}
		if reading {
			r.confirmEnd(partition)
			continue
		}
		r.startPartition(partition)
	}
	return nil
}

// confirmEnd lists a read partition's newest offset and keeps it, with the time, as its confirmed end.
func (r *Reader) confirmEnd(partition int32) {
	newest, err := r.client.GetOffset(r.topic, partition, sarama.OffsetNewest)
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if state := r.progress[partition]; state != nil && state.ready {
		state.high, state.confirmedAt = newest, time.Now()
	}
}

func (r *Reader) startPartition(partition int32) {
	// Held from From until the partition is in the reading, so a group Register adds is in the time it is placed by.
	r.dispatch.RLock()
	defer r.dispatch.RUnlock()
	from := r.from()
	offset, gapFrom, newest, result := r.place(partition, from)
	// A catch-up partition placed at its position or past it has nothing to read: the shared reader hands over from there.
	atStop := r.stops != nil && result != SeekFailed && offset >= r.stops[partition].Next
	var consumer sarama.PartitionConsumer
	if result != SeekFailed && !atStop {
		var err error
		if consumer, err = r.consumer.ConsumePartition(r.topic, partition, offset); err != nil {
			consumer, result = nil, SeekFailed
		}
	}
	// One count per placing, whichever step failed.
	r.counts.ObserveSeek(result)
	r.mu.Lock()
	if r.closed {
		// Close took the reader's partitions already; this one was opened after it and is closed here.
		r.mu.Unlock()
		if consumer != nil {
			go func() {
				for range consumer.Messages() {
				}
			}()
			_ = consumer.Close()
		}
		return
	}
	state := &partitionState{}
	if previous := r.progress[partition]; previous != nil {
		// Placed again: what it read stays read, its decode gaps with it - placed past a message that failed, the
		// partition reads it no more, and nothing else says the periods it covers were partial.
		state.maxEventTimeMs, state.decodeGaps, state.failedAt = previous.maxEventTimeMs, previous.decodeGaps, previous.failedAt
	}
	if consumer != nil {
		state.ready, state.next, state.high, state.confirmedAt, state.readAt = true, offset, newest, time.Now(), from
		if result == SeekPastRetention {
			state.gap = &CoverageGap{Partition: partition, From: gapFrom}
		}
		r.open[partition] = consumer
		r.wg.Add(1)
	}
	// A partition whose placing failed is listed, not ready: a watermark over every partition waits for it.
	r.progress[partition] = state
	if r.stops != nil && consumer == nil {
		// Read at once at its position, or failed: a catch-up places a partition once.
		r.finishLocked(partition, atStop)
	}
	r.mu.Unlock()
	if consumer != nil {
		go r.supervise(partition, consumer)
	}
}

// supervise reads a partition until its consumer closes, then, unless the reader closed it, takes it out of the reading
// so the next refresh places it by time again, and counts why the client closed it.
func (r *Reader) supervise(partition int32, consumer sarama.PartitionConsumer) {
	defer r.wg.Done()
	reasons := make(chan string, 1)
	go func() {
		reason := ""
		for err := range consumer.Errors() {
			// sarama retries a partition's fetches itself; an offset out of range it does not retry, and closes the partition.
			if errors.Is(err.Err, sarama.ErrOffsetOutOfRange) {
				reason = PartitionClosedOutOfRange
			}
		}
		reasons <- reason
	}()
	r.read(partition, consumer)
	reason := <-reasons
	r.mu.Lock()
	// A catch-up that let the partition go at its position closed it itself, and a shared reader one it no longer
	// wanted.
	ours := r.closed || r.results[partition].Read || r.dropped[consumer]
	delete(r.dropped, consumer)
	if !ours && r.open[partition] == consumer {
		delete(r.open, partition)
		if state := r.progress[partition]; state != nil {
			state.ready = false
		}
	}
	if !ours && r.stops != nil {
		r.finishLocked(partition, false)
	}
	r.mu.Unlock()
	if !ours {
		if reason == "" {
			reason = PartitionClosedOther
		}
		r.counts.ObservePartitionClosed(reason)
	}
}

// place finds where to start reading a partition for a time: the first message at or after it; the oldest one when the
// time is older than what the partition keeps and data was dropped (a coverage gap from the time on); the end when nothing
// is at or after it.
func (r *Reader) place(partition int32, from time.Time) (int64, time.Time, int64, string) {
	atTime, err := r.client.GetOffset(r.topic, partition, from.UnixMilli())
	if err != nil {
		return 0, time.Time{}, 0, SeekFailed
	}
	newest, err := r.client.GetOffset(r.topic, partition, sarama.OffsetNewest)
	if err != nil {
		return 0, time.Time{}, 0, SeekFailed
	}
	if atTime < 0 || atTime >= newest {
		return newest, time.Time{}, newest, SeekPastEnd
	}
	oldest, err := r.client.GetOffset(r.topic, partition, sarama.OffsetOldest)
	if err != nil {
		return 0, time.Time{}, 0, SeekFailed
	}
	if atTime == oldest && oldest > 0 {
		return oldest, from, newest, SeekPastRetention
	}
	return atTime, time.Time{}, newest, SeekAtTime
}

func (r *Reader) read(partition int32, consumer sarama.PartitionConsumer) {
	stop, catchUp := r.stops[partition]
	reached := false
	for message := range consumer.Messages() {
		if reached {
			// Let go of at its position: what the client had fetched beyond it is the shared reader's.
			continue
		}
		if catchUp && message.Offset >= stop.Next {
			reached = true
			r.letGo(partition, consumer)
			continue
		}
		rows, err := r.decode.Decode(message.Value)
		r.counts.ObserveDecode(r.decode.Name, err)
		// Handed over first, counted in the progress after, both under the dispatch a group registers against: a
		// watermark taken while the rows are on their way to their buckets passes none of them, nor follows the wall
		// clock past them as caught up, so the period of a message's earlier rows does not close by a later row of the
		// same message before the earlier ones are filed.
		r.dispatch.RLock()
		r.handle(Message{Partition: partition, Offset: message.Offset, CreateTime: message.Timestamp, Rows: rows, Err: err})
		r.mu.Lock()
		state := r.progress[partition]
		if state == nil {
			// Let go of as no longer wanted (SetPartitions) while the message was handed over: nothing to count it in.
			r.mu.Unlock()
			r.dispatch.RUnlock()
			continue
		}
		for _, row := range rows {
			if row.EventTimeMs != nil && *row.EventTimeMs > state.maxEventTimeMs {
				state.maxEventTimeMs = *row.EventTimeMs
			}
		}
		if state.gap != nil && state.gap.To.IsZero() {
			if first := minEventTime(rows); first > 0 {
				state.gap.To = time.UnixMilli(first).UTC()
			}
		}
		if err != nil {
			state.decodeFailed(partition, message.Timestamp)
		} else {
			state.decoded(minEventTime(rows), message.Timestamp)
		}
		r.observeFailing(err)
		// The fetch that returned the message also says the partition's high watermark.
		state.next, state.high, state.confirmedAt = message.Offset+1, consumer.HighWaterMarkOffset(), time.Now()
		if !message.Timestamp.IsZero() {
			state.readAt = message.Timestamp
		}
		r.mu.Unlock()
		r.dispatch.RUnlock()
		if catchUp && message.Offset+1 >= stop.Next {
			// The next message is at the position: an idle partition is read here, not when a message past it comes.
			reached = true
			r.letGo(partition, consumer)
		}
	}
}

// letGo ends a catch-up partition at its position: read, out of the reading, its consumer closed.
func (r *Reader) letGo(partition int32, consumer sarama.PartitionConsumer) {
	r.mu.Lock()
	r.finishLocked(partition, true)
	if r.open[partition] == consumer {
		delete(r.open, partition)
	}
	r.mu.Unlock()
	consumer.AsyncClose()
}

// finishLocked records how a catch-up read a partition, once, with the latest event time it handed over, and closes done
// once every partition it was given is read or failed. r.mu is held.
func (r *Reader) finishLocked(partition int32, read bool) {
	if _, finished := r.results[partition]; finished || r.stops == nil {
		return
	}
	result := CatchUpResult{Read: read}
	if state := r.progress[partition]; state != nil {
		result.ReachedMs = state.maxEventTimeMs
		// The catch-up reads the partition no more, and nothing closes its gap after: the failed message's rows, of event
		// times up to its timestamp plus L, are within it closed there. The shared reader may never have read that
		// message - placed at the position, it has not - and keeps gaps only of what it read.
		state.sealDecodeGap()
	}
	r.results[partition] = result
	if len(r.results) == len(r.stops) {
		close(r.done)
	}
}

func minEventTime(rows []Row) int64 {
	var first int64
	for _, row := range rows {
		if row.EventTimeMs != nil && (first == 0 || *row.EventTimeMs < first) {
			first = *row.EventTimeMs
		}
	}
	return first
}

// Progress copies each partition's progress at now: a partition is caught up when the reader has reached a high
// watermark confirmed within freshness. A caught-up partition's open decode gap is closed here once nothing was read for
// a minute past its latest failed message's timestamp plus L.
func (r *Reader) Progress(now time.Time, freshness time.Duration) map[int32]PartitionProgress {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[int32]PartitionProgress, len(r.progress))
	for partition, state := range r.progress {
		copied := PartitionProgress{MaxEventTimeMs: state.maxEventTimeMs, Ready: state.ready,
			CaughtUp: state.ready && state.next >= state.high && !state.confirmedAt.IsZero() && now.Sub(state.confirmedAt) <= freshness}
		if copied.CaughtUp && !state.failedAt.IsZero() && now.Sub(state.failedAt) >= Lateness+decodeQuiet {
			// Caught up, nothing read since the latest message failed: no message is on its way to close the gap.
			state.sealDecodeGap()
		}
		if state.gap != nil {
			gap := *state.gap
			copied.Gap = &gap
		}
		copied.DecodeGaps = slices.Clone(state.decodeGaps)
		out[partition] = copied
	}
	return out
}

// ForgetDecodeGaps lets go of each partition's decode gaps that ended at or before before: none is within a period
// starting at or after it. An open one is kept.
func (r *Reader) ForgetDecodeGaps(before time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, state := range r.progress {
		state.decodeGaps = ForgetGaps(state.decodeGaps, before)
	}
}

// Position is where a partition of a shared reader dispatches next as a group is registered on it (Register): the offset
// of its next message, and the latest event time it has handed over. A group taken over is caught up to it (NewCatchUp).
type Position struct {
	Next           int64
	MaxEventTimeMs int64
}

// Register runs add while no message of the reader is being handed over and no partition is being placed, and returns
// where each placed partition dispatches next: every message before its Next was handed over before add ran, every one
// from it on is handed over after. A partition not placed then - one appearing later, or placed again after the client
// closed it - is not in it on purpose: it is placed by From, read as it is placed and so after add, which From answers
// with the group add registered. A partition being placed as Register is called is waited for, and is in it. handle
// must not call Register: Register waits for every handle in progress to return.
func (r *Reader) Register(add func()) map[int32]Position {
	r.dispatch.Lock()
	defer r.dispatch.Unlock()
	add()
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[int32]Position, len(r.progress))
	for partition, state := range r.progress {
		if state.ready {
			out[partition] = Position{Next: state.next, MaxEventTimeMs: state.maxEventTimeMs}
		}
	}
	return out
}

// CatchUpResult is how a catch-up read a partition: Read once it reached the partition's position; failed otherwise,
// its placing failed or the client closed it, with ReachedMs the latest event time it handed over (zero for none).
type CatchUpResult struct {
	Read      bool
	ReachedMs int64
}

// NewCatchUp reads each partition of stops from the time from up to its position, for a group taken over while the
// topic's shared reader reads ahead of it (016 B6), and lets the partition go there: the message at the position is the
// shared reader's to hand over. A partition placed at its position or past it is read at once. A partition whose placing
// fails, or that the client closes, is failed, not placed again: what it did not read is a coverage gap.
func NewCatchUp(cluster Cluster, clientID, topic string, from time.Time, stops map[int32]Position, handle func(Message),
	counts *Counts) (*Reader, error) {
	return NewCatchUpDecoding(cluster, clientID, topic, from, stops, InnerDecoder, handle, counts)
}

// NewCatchUpDecoding is NewCatchUp with each message decoded by decode.
func NewCatchUpDecoding(cluster Cluster, clientID, topic string, from time.Time, stops map[int32]Position, decode Decoder,
	handle func(Message), counts *Counts) (*Reader, error) {
	given := make(map[int32]Position, len(stops))
	for partition, position := range stops {
		given[partition] = position
	}
	reader, err := newReader(cluster, clientID, topic, func() time.Time { return from }, decode, handle, counts, given)
	if err == nil && len(given) == 0 {
		close(reader.done)
	}
	return reader, err
}

// Done is closed once a catch-up has read or failed every partition it was given; a shared reader's never is.
func (r *Reader) Done() <-chan struct{} { return r.done }

// CatchUp is how a catch-up has read each partition it was given, by partition: only those read or failed so far.
func (r *Reader) CatchUp() map[int32]CatchUpResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[int32]CatchUpResult, len(r.results))
	for partition, result := range r.results {
		out[partition] = result
	}
	return out
}

// Close stops reading and closes the client. Nothing is committed: there is nothing to commit.
func (r *Reader) Close() error {
	if r.counts != nil {
		r.counts.untrack(r)
	}
	r.mu.Lock()
	r.closed = true
	open := r.open
	r.open = map[int32]sarama.PartitionConsumer{}
	r.mu.Unlock()
	for _, consumer := range open {
		consumer.AsyncClose()
	}
	r.wg.Wait()
	var errs []error
	if r.consumer != nil {
		errs = append(errs, r.consumer.Close())
	}
	errs = append(errs, r.client.Close())
	return errors.Join(errs...)
}
