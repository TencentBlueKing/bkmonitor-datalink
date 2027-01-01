// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

// Package linkdoutput writes a decision as the standard event the alert link
// daemon's `standard` cleaner reads.
//
// It carries facts and nothing else: which levels this object is now triggered
// or resolved at, from which data point, and what the round saw. Everything an
// alert needs on top of that -- when the alert started, whether a level
// supersedes another, when it closes, which model and instance the subject
// resolves to -- belongs to the consumer, which is why none of it is computed
// here and no state is kept for it.
//
// The field names, the action words and the value rules are the consumer's,
// copied from pkg/linkd/internal/cleaner/raw_event.go and its domain package on
// the consumer's own branch, upstream feat/linkd-dev (1e9617f2; this tree's
// pkg/linkd is an older copy and not the deployed consumer),
// rather than chosen here. Where the consumer is strict this side is strict
// before it: a null dimension, a duplicate key between the two dimension maps
// or a non-numeric value would have the whole message refused there, one
// message at a time and silently, so none of them is written.
package linkdoutput

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/i18n"
)

// The two actions this process produces, out of the consumer's three.
//
// Detector conversion emits closed only for a level written to end its alert
// closed (status_setter close: LevelAction, ActionReasonRecoveryClose); the
// control-plane closes go through the link's filter close, not a message. A
// repeated triggered is how a continuing anomaly is stated.
const (
	ActionTriggered = "triggered"
	ActionResolved  = "resolved"
)

// The platform's alert levels, which are a closed set of three
// (constants/alert.py: FATAL / WARNING / REMIND). They are spelled out here
// because the consumer reads the severity as a name rather than a number.
var builtInSeverities = map[uint32]string{1: "critical", 2: "warning", 3: "info"}

// The consumer's bounds on what one message may carry, transcribed from its
// cleaner (linkd standard: evaluations 1..32 items, severity 1..32 bytes). A
// message over either is refused whole there, silently to this side, so both
// are held here where the values are made.
const (
	// MaxEvaluations is the most decided levels one message can carry. The
	// levels of a Plan are bounded by the compiler's level budget, and the
	// configuration refuses a budget above this, so the converter's own check
	// is reached only by a decision that was never compiled.
	MaxEvaluations = 32
	// MaxSeverityBytes is the longest severity name the consumer accepts. A
	// level code longer than this is treated as a level without a code: the
	// derived name is written and the level is counted as unmapped, because
	// a name the consumer refuses whole loses the alert, and a derived name
	// it maps to its default loses only the level, visibly.
	MaxSeverityBytes = 32
)

// subjectSystems says which system owns each kind of object, in the consumer's
// spelling. The consumer resolves the instance from its own strategy and the
// dimensions; the subject is what it shows and what its display falls back on,
// so a wrong system is worse than no subject.
var subjectSystems = map[string]struct{ System, Type string }{
	contract.MonitorSubjectHost:        {"cmdb", "host"},
	contract.MonitorSubjectService:     {"cmdb", "service_instance"},
	contract.MonitorSubjectTopo:        {"cmdb", "topo_node"},
	contract.MonitorSubjectK8sPod:      {"bcs", "pod"},
	contract.MonitorSubjectK8sNode:     {"bcs", "node"},
	contract.MonitorSubjectK8sService:  {"bcs", "service"},
	contract.MonitorSubjectK8sWorkload: {"bcs", "workload"},
	contract.MonitorSubjectAPMService:  {"apm", "service"},
}

// The evaluation families this process produces. A keyword strategy on a log
// or event source is still an algorithm over a counted series here, so it is
// metric_algorithm; only absence detection is its own family.
const (
	evaluationFamilyMetricAlgorithm = "metric_algorithm"
	evaluationFamilyNoData          = "no_data"
)

// observedValueName is the key the observed value is written under in
// values. It is what this process calls the value of the strategy's
// expression; the metric it was computed from is the consumer's to name from
// the strategy.
const observedValueName = "value"

// Event is one message on the wire.
type Event struct {
	EventID  string
	AlertID  string
	TenantID string
	Payload  []byte
	// Severity and Action are the primary level's, for the sink's own
	// bookkeeping; the message itself carries every decided level.
	Severity  string
	Action    string
	SubjectKd string
}

// wireEvaluation is one level's judgement. The consumer keys its lifecycle on
// the severity, so every decided level is written and an undecided one is
// left out: the consumer reads an absent level as "nothing said", never as
// resolved.
type wireEvaluation struct {
	Severity string `json:"severity"`
	Action   string `json:"action"`
	// Empty for triggered and resolved on purpose: the reason an alert
	// resolved is not a fact this process establishes, and a guess here would
	// be read as one. A level that recovered and ends closed says
	// ActionReasonRecoveryClose: that it was written to end closed is a fact.
	ActionReason string `json:"action_reason"`
}

type wireSubject struct {
	System string `json:"system"`
	Type   string `json:"type"`
	ID     string `json:"id"`
	// Name is what the consumer shows for the object. This process has no
	// display name in hand at the point of writing, so the field is absent
	// and the consumer falls back on the dimensions.
	Name string `json:"name,omitempty"`
}

// wireLabels are the three the consumer's enrichment requires as positive
// integers; a string or a zero fails its processors with invalid_field.
//
// The last is on a detection event only, never on a close: the digest of
// the event's extra_data.strategy_facts (contract.StrategyFactsV2.Digest),
// a string. The link keeps an alert's labels as its opening event wrote
// them and indexes labels.* for its search, never extra_data, so the
// filter close selects one (strategy, version, facts) bucket by it
// (package filterclose). It is absent where the event carries no facts;
// such alerts are decided one by one from their own extra_data.
type wireLabels struct {
	StrategyID          int64  `json:"strategy_id"`
	StrategyVersion     int64  `json:"strategy_version"`
	BusinessID          int64  `json:"bk_biz_id"`
	StrategyFactsDigest string `json:"strategy_facts_digest,omitempty"`
}

type wireWindow struct {
	Size      uint32 `json:"size"`
	Anomalies uint32 `json:"anomalies"`
	Required  uint32 `json:"required"`
}

// wireExtraData is kept by the consumer as an opaque object on the alert. The
// first two fields are the ones its processors read; the rest are this
// process's facts about the decision, carried for whoever reads the alert.
type wireExtraData struct {
	AnomalyBeginTime     string                     `json:"anomaly_begin_time,omitempty"`
	AdditionalDimensions map[string]json.RawMessage `json:"additional_dimensions,omitempty"`
	Window               *wireWindow                `json:"window,omitempty"`
	NoDataPeriods        json.RawMessage            `json:"no_data_periods,omitempty"`
	EventSemanticDigest  string                     `json:"event_semantic_digest,omitempty"`
	SignalType           string                     `json:"signal_type,omitempty"`
	EvaluationFamily     string                     `json:"evaluation_family"`
	Unit                 string                     `json:"unit,omitempty"`
	// DetectionSnapshot is the decision's detection snapshot, as the event
	// carries it (contract.DetectionSnapshotV1): only on the events of a
	// strategy with named outputs, absent from every other message.
	DetectionSnapshot json.RawMessage `json:"detection_snapshot,omitempty"`
	// StrategyFacts is the configuration the event was decided under
	// (contract.StrategyFactsV2: schema, metric_digest, condition_md5,
	// dimension_digest - the grouping of this event's series, the no-data
	// one for a no-data event), on every event of a Plan that has it. The link keeps an alert's
	// extra_data from its opening event, so on the alert these are the
	// facts of the revision that raised it, which the edit close compares
	// with the current revision's.
	StrategyFacts *contract.StrategyFactsV2 `json:"strategy_facts,omitempty"`
}

type wireEvent struct {
	TenantID    string                     `json:"bk_tenant_id"`
	EventID     string                     `json:"event_id"`
	AlertID     string                     `json:"alert_id"`
	Title       string                     `json:"title"`
	Content     string                     `json:"content"`
	Values      map[string]json.Number     `json:"values,omitempty"`
	Evaluations []wireEvaluation           `json:"evaluations"`
	Dimensions  map[string]json.RawMessage `json:"dimensions"`
	Subject     *wireSubject               `json:"subject,omitempty"`
	OccurredAt  string                     `json:"occurred_at"`
	ProducedAt  string                     `json:"produced_at"`
	Labels      wireLabels                 `json:"labels"`
	ExtraData   wireExtraData              `json:"extra_data"`
}

// Converter turns decisions into wire messages.
//
// It holds no clock. Every time in the message is a fact of the decision - the
// data point and the round that judged it - so converting the same decision
// twice, on a retry or a replay, writes the same bytes. The consumer asks for
// exactly that of produced_at.
type Converter struct {
	// onUnmappedSeverity is called for each level whose id had no name in
	// this build. Such an event still ships - refusing it would silence an
	// alert over a naming gap - but it arrives at the consumer under a default
	// severity, and that is the only place the gap is visible.
	onUnmappedSeverity func(level uint32)
	// Language is the language the title and the content are written in, read as each event is converted; nil is
	// Chinese (i18n.Provider).
	Language i18n.Provider
}

// labelBusiness is the business an alert is filed under: the business a
// global business Plan attributed the event to, and the Plan's own business
// for every other event. Only the label moves. The consumer matches a
// label business that differs from the strategy's when the strategy's
// business is global, and enriches from the label business; the alert id
// and the strategy reference stay the Plan's.
func labelBusiness(event *contract.TriggerEventV1) string {
	if event.AttributedBusinessID != "" {
		return event.AttributedBusinessID
	}
	return event.BusinessID
}

// NewConverter builds a converter. It takes no clock: see Converter.
func NewConverter(onUnmappedSeverity func(level uint32)) (*Converter, error) {
	return &Converter{onUnmappedSeverity: onUnmappedSeverity}, nil
}

// Convert writes one decision.
//
// A decision without a frozen strategy revision cannot be written: the alert it
// would open is identified by a key this process derives from that revision,
// and the labels name a strategy version that only exists there. The caller
// decides what to do about such a decision - this returns an error rather
// than a message with holes in it.
func (converter *Converter) Convert(event *contract.TriggerEventV1) (Event, error) {
	if converter == nil || event == nil {
		return Event{}, reject(RuleIdentityMissing, errors.New("alarmd linkdoutput: a decision is required"))
	}
	if event.StrategyRef == nil {
		return Event{}, reject(RuleIdentityMissing, errors.New("alarmd linkdoutput: a decision without a frozen strategy revision has no alert identity"))
	}
	if event.DedupeMD5 == "" {
		return Event{}, reject(RuleIdentityMissing, errors.New("alarmd linkdoutput: a decision without a series identity has no alert identity"))
	}
	action, err := actionFor(event.EventKind)
	if err != nil {
		return Event{}, reject(RuleActionUnknown, err)
	}
	primary, err := primaryLevel(event)
	if err != nil {
		return Event{}, reject(RuleLevelsInvalid, err)
	}
	if action == ActionResolved {
		// The primary Level's own ending: closed for a Level written to end
		// its alert closed (LevelAction).
		action = LevelAction(primary)
	}
	businessID, err := strconv.ParseInt(labelBusiness(event), 10, 64)
	if err != nil {
		return Event{}, reject(RuleBusinessIdentity, fmt.Errorf("alarmd linkdoutput: business identity %q: %w", labelBusiness(event), err))
	}
	evaluations, err := converter.evaluations(event)
	if err != nil {
		return Event{}, err
	}
	// The record's own dimensions, whole. The object's identity fields stay in
	// here rather than being taken out into the subject: the consumer's query
	// enrichment reads this map, and a message with the identity removed
	// would describe every object of one strategy the same way.
	dimensions := scalarDimensions(event.RecordRef.Dimensions)
	var subject *wireSubject
	var additional map[string]json.RawMessage
	if event.Subject != nil {
		subject = wireSubjectFor(event.Subject.Subject)
		additional = additionalDimensions(event.Subject.Subject.Additional, dimensions)
	}
	noData := isNoDataEvent(event.RecordRef.Dimensions)
	language := converter.Language.Current()
	message := wireEvent{
		TenantID: event.TenantID, EventID: event.EventID, AlertID: event.DedupeMD5,
		Title: title(language, event, primary, action), Content: content(language, event, primary, noData),
		Evaluations: evaluations, Dimensions: dimensions, Subject: subject,
		// The data point, and the round that judged it. Neither is the clock:
		// a replayed Slot would otherwise claim its anomaly happened now, and
		// a retried write would move a time the consumer expects to hold.
		OccurredAt: wireTime(event.RecordRef.SourceTime), ProducedAt: wireTime(event.EvaluationTime),
		Labels: wireLabels{
			StrategyID: event.StrategyRef.StrategyID,
			// The frozen revision. The consumer resolves the strategy
			// snapshot it enriches from by this together with the id.
			StrategyVersion: event.StrategyRef.Revision,
			BusinessID:      businessID,
		},
		ExtraData: wireExtraData{
			AdditionalDimensions: additional,
			Window: &wireWindow{
				Size:      primary.DecisionWindow.Trigger.WindowSize,
				Anomalies: primary.DecisionWindow.Trigger.ObservedAnomalies,
				Required:  primary.DecisionWindow.Trigger.RequiredAnomalies,
			},
			EventSemanticDigest: event.EventSemanticDigest,
			SignalType:          event.SignalType,
			EvaluationFamily:    evaluationFamilyMetricAlgorithm,
			DetectionSnapshot:   event.DetectionSnapshot,
		},
	}
	if begin := primary.DecisionWindow.Trigger.AnomalyBeginTime; begin > 0 {
		// In extra_data and not as the alert's start. It is the earliest
		// anomalous point still inside this window, so it moves as the window
		// slides; written as the alert's start it would make a long-running
		// alert look like it started again every round. The consumer takes
		// the start from the trigger it opened the alert on.
		message.ExtraData.AnomalyBeginTime = wireTime(begin)
	}
	if event.StrategyFacts != nil {
		facts := event.StrategyFacts.ForEvent(noData)
		message.ExtraData.StrategyFacts = &facts
		message.Labels.StrategyFactsDigest = facts.Digest()
	}
	if noData {
		// No value, on purpose. The synthetic point a no-data round produces
		// carries a marker rather than a measurement, and publishing it as
		// the observed value would put a number on a page whose whole subject
		// is that there was no number.
		message.ExtraData.EvaluationFamily = evaluationFamilyNoData
		// The period count only on an absence. A recovery's point carries
		// zero by construction - the group reported - and a zero in this
		// field would read as a count of zero periods without data.
		if event.EventKind != contract.TriggerEventRecovery {
			message.ExtraData.NoDataPeriods = event.Observed.Values[contract.NoDataPeriodFactField]
		}
	} else if event.ObservedByInput {
		// No unit: one would describe a single value, and each input's is in
		// the snapshot beside its value.
		message.Values = inputValues(event.Observed)
	} else {
		message.Values = observedValues(event.Observed)
		message.ExtraData.Unit = event.Observed.Unit
	}
	payload, err := json.Marshal(message)
	if err != nil {
		return Event{}, reject(RuleEncode, fmt.Errorf("alarmd linkdoutput: encode decision: %w", err))
	}
	kind := ""
	if subject != nil {
		kind = subject.Type
	}
	return Event{
		EventID: event.EventID, AlertID: event.DedupeMD5, TenantID: event.TenantID, Payload: payload,
		Severity: SeverityFor(primary), Action: action, SubjectKd: kind,
	}, nil
}

// evaluations writes one judgement per decided level, in level order.
//
// The consumer keeps one lifecycle per severity under an alert key, and it
// reads an absent level as nothing said. So a level whose result is ABNORMAL
// is triggered, one whose result is RECOVERY is resolved, and NORMAL or
// UNAVAILABLE levels are not written: writing "resolved" for a level that
// merely stayed normal would close nothing, and writing it for one this round
// could not evaluate would close an alert on no evidence.
//
// A decision has at least one decided level by construction - the aggregation
// that produced it refuses an all-NORMAL result - so an empty list here is a
// contract violation, not a message.
func (converter *Converter) evaluations(event *contract.TriggerEventV1) ([]wireEvaluation, error) {
	if staleClosed(event) {
		// The series' absence ends the alert, not a level: closed at every
		// level, in the one evaluation the link reserves for it.
		return []wireEvaluation{{Severity: SeverityAll, Action: ActionClosed, ActionReason: StaleCloseReason(event.StrategyRef.StrategyID)}}, nil
	}
	evaluations := make([]wireEvaluation, 0, len(event.LevelResults))
	seen := make(map[string]struct{}, len(event.LevelResults))
	for _, level := range event.LevelResults {
		action := LevelAction(level)
		if action == "" {
			continue
		}
		severity := SeverityFor(level)
		if !SeverityIsBuiltIn(level) && converter.onUnmappedSeverity != nil {
			converter.onUnmappedSeverity(level.LevelID)
		}
		if _, duplicate := seen[severity]; duplicate {
			// Two levels with one name would be refused whole by the
			// consumer. It cannot happen with the platform's levels, whose
			// names are distinct by construction; refusing here keeps it
			// from happening silently with a level code that repeats one.
			return nil, reject(RuleLevelsInvalid, fmt.Errorf("alarmd linkdoutput: two levels of one decision share the severity %q", severity))
		}
		seen[severity] = struct{}{}
		reason := ""
		if action == ActionClosed {
			reason = ActionReasonRecoveryClose
		}
		evaluations = append(evaluations, wireEvaluation{Severity: severity, Action: action, ActionReason: reason})
	}
	if len(evaluations) == 0 {
		return nil, reject(RuleLevelsInvalid, errors.New("alarmd linkdoutput: a decision with no decided level has nothing to say"))
	}
	if len(evaluations) > MaxEvaluations {
		// Unreachable for a compiled Plan: the level budget is held below
		// this at configuration time. Refused here so that it stays a
		// contract violation rather than a message the consumer drops.
		return nil, reject(RuleTooManyLevels, fmt.Errorf("alarmd linkdoutput: %d decided levels exceed the %d evaluations one message carries", len(evaluations), MaxEvaluations))
	}
	return evaluations, nil
}

// staleClosed is an absent series' RECOVERY its absence ended
// (contract.RecoveryEndedBySeriesAbsent): a close of its alert at every level.
func staleClosed(event *contract.TriggerEventV1) bool {
	if event.EventKind != contract.TriggerEventRecovery || !event.RecordRef.Absent || event.StrategyRef == nil {
		return false
	}
	for _, level := range event.LevelResults {
		if level.DecisionWindow.Recovery.EndedBy == contract.RecoveryEndedBySeriesAbsent {
			return true
		}
	}
	return false
}

func actionFor(kind string) (string, error) {
	switch kind {
	case contract.TriggerEventAbnormal:
		return ActionTriggered, nil
	case contract.TriggerEventRecovery:
		return ActionResolved, nil
	default:
		return "", fmt.Errorf("alarmd linkdoutput: decision kind %q has no action", kind)
	}
}

// isNoDataEvent reads the tag the absence evaluation puts in the group's
// dimensions.
//
// From the dimensions rather than from anything about the Plan: a strategy that
// detects no-data also detects thresholds, so the Plan cannot say which of the
// two this event is. The tag is on the series, which is what the event is
// about, and it is the same thing the existing alert pipeline reads.
func isNoDataEvent(dimensions map[string]json.RawMessage) bool {
	_, tagged := dimensions[contract.NoDataDimensionTag]
	return tagged
}

// scalarDimensions is the record's dimensions with the null-valued ones left
// out.
//
// A null is how this process states that a declared identity dimension was
// absent from the series, and its own fingerprint reads it that way. The
// consumer's dimension type has no null - a string, a finite number or a
// boolean, and anything else refuses the whole message - and it keys the
// alert on alert_id rather than on these, so leaving the dimension out says
// the same thing to it that the null said here: the series did not carry it.
func scalarDimensions(dimensions map[string]json.RawMessage) map[string]json.RawMessage {
	kept := make(map[string]json.RawMessage, len(dimensions))
	for name, raw := range dimensions {
		if isJSONNull(raw) {
			continue
		}
		kept[name] = raw
	}
	return kept
}

// additionalDimensions is what the projection worked out that the record did
// not carry, minus anything the record did carry after all: the consumer
// refuses a key present in both maps, and the record's own value is the one
// that must win because the dimensions are what the record said.
func additionalDimensions(additional map[string]json.RawMessage, dimensions map[string]json.RawMessage) map[string]json.RawMessage {
	if len(additional) == 0 {
		return nil
	}
	kept := make(map[string]json.RawMessage, len(additional))
	for name, raw := range additional {
		if isJSONNull(raw) {
			continue
		}
		if _, carried := dimensions[name]; carried {
			continue
		}
		kept[name] = raw
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

func isJSONNull(raw json.RawMessage) bool {
	return len(raw) == 0 || strings.TrimSpace(string(raw)) == "null"
}

// observedValues is the measurement the decision was made on, as the flat
// numeric snapshot the consumer accepts.
//
// Only a finite number is a value there; a decision of one query over several
// values has no single observed value, and picking one would state a
// measurement the strategy did not make. The values are all in the content
// either way, which is where a reader sees them. Nothing is written when there
// is nothing to say: the consumer reads an absent map as empty.
func observedValues(observed contract.TriggerObservedV1) map[string]json.Number {
	number, ok := finiteNumber(soleObservedValue(observed))
	if !ok {
		return nil
	}
	return map[string]json.Number{observedValueName: number}
}

// inputValues is the decision of an item detected over several inputs as
// the consumer's values (015 F1 section 7): each input's own value under its
// reference, and none under "value", so that a reader comparing one value
// with every input's threshold finds none and words the decision from the
// content. An input referenced as "value" is therefore left out, as is one
// whose value is not a finite number; its value is in the content and the
// snapshot either way. Nothing is written when no input is left.
func inputValues(observed contract.TriggerObservedV1) map[string]json.Number {
	values := make(map[string]json.Number, len(observed.Values))
	for ref, raw := range observed.Values {
		if ref == observedValueName {
			continue
		}
		if number, ok := finiteNumber(raw); ok {
			values[ref] = number
		}
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

// finiteNumber is a value as the consumer's values hold one: a finite number
// token, written as the record carried it. Read through a float64 an integer
// above 2^53 or a long decimal would come out as a different number than the
// one the strategy decided on.
func finiteNumber(value json.RawMessage) (json.Number, bool) {
	raw := bytes.TrimSpace(value)
	// A JSON string decodes into a json.Number when its text is a number;
	// only a number token is a value here.
	if len(raw) == 0 || raw[0] == '"' {
		return "", false
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return "", false
	}
	if parsed, err := strconv.ParseFloat(number.String(), 64); err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
		return "", false
	}
	return number, true
}

// soleObservedValue is the observation's value when there is exactly one, and
// nothing when there is not.
func soleObservedValue(observed contract.TriggerObservedV1) json.RawMessage {
	if len(observed.Values) != 1 {
		return nil
	}
	for _, value := range observed.Values {
		return value
	}
	return nil
}

// LevelAction is what the consumer is told about one level: triggered for
// ABNORMAL, resolved for RECOVERY - closed, with ActionReasonRecoveryClose,
// for a level written to end its alert closed (status_setter close) - and
// nothing ("") for a level that decided nothing this round. See evaluations
// for why the last is left out; whoever models what the consumer does with a
// message reads it through this too.
func LevelAction(level contract.LevelResultV1) string {
	switch level.Result {
	case contract.LevelResultAbnormal:
		return ActionTriggered
	case contract.LevelResultRecovery:
		if level.DecisionWindow.Recovery.End == contract.RecoveryEndClose {
			return ActionClosed
		}
		return ActionResolved
	}
	return ""
}

// ActionReasonRecoveryClose is the action_reason of a level that recovered
// and ends its alert closed, as its owner wrote: the platform's close, not a
// control-plane close (CloseReason*), and not a recovery the consumer would
// count as one.
const ActionReasonRecoveryClose = "recovery_close"

// primaryLevel returns the level the event was aggregated to. The aggregation
// already happened - lowest priority among the levels that agree with the
// event's kind, then lowest level id - so this only has to find it again.
func primaryLevel(event *contract.TriggerEventV1) (contract.LevelResultV1, error) {
	for _, level := range event.LevelResults {
		if level.LevelID == event.PrimaryLevelID {
			return level, nil
		}
	}
	return contract.LevelResultV1{}, fmt.Errorf(
		"alarmd linkdoutput: primary level %d is absent from the decision", event.PrimaryLevelID,
	)
}

// SeverityFor names the level for the consumer.
//
// The three built-in levels are the platform's whole set today and their names
// do not change. A level outside them is not rejected: levels are stated in the
// strategy snapshot and the platform may extend them, so the snapshot's own
// identifier is used when it has one the consumer can carry, and otherwise an
// identifier derived from the level. Neither case invents a business meaning -
// a consumer that does not recognise the name maps it or falls back on its own
// terms.
func SeverityFor(level contract.LevelResultV1) string {
	if name, builtIn := builtInSeverities[level.LevelID]; builtIn {
		return name
	}
	if levelCodeCarriable(level.LevelCode) {
		return level.LevelCode
	}
	return "level_" + strconv.FormatUint(uint64(level.LevelID), 10)
}

// levelCodeCarriable reports whether a snapshot's level code can be written
// as the severity: present, and within the consumer's length bound.
func levelCodeCarriable(code string) bool {
	return code != "" && len(code) <= MaxSeverityBytes
}

// SeverityIsBuiltIn reports whether a level had a name of its own rather than
// one derived from its number. A derived name is the signal that the platform
// grew a level this build has no mapping for, or named one in a way the
// consumer cannot carry, which is worth counting: the consumer will fall back
// to its default severity and the alert arrives at the wrong level, quietly.
func SeverityIsBuiltIn(level contract.LevelResultV1) bool {
	_, builtIn := builtInSeverities[level.LevelID]
	return builtIn || levelCodeCarriable(level.LevelCode)
}

// positiveHostID is a host id as the consumer accepts one: a positive int64
// that reads back to the same text (linkd's positiveIntegerIdentity).
func positiveHostID(id string) bool {
	value, err := strconv.ParseInt(id, 10, 64)
	return err == nil && value > 0 && strconv.FormatInt(value, 10) == id
}

// wireSubjectFor writes the object in the consumer's spelling.
//
// Every type the projection can produce has a spelling in subjectSystems -
// the test walks contract.MonitorSubjectTypes() through the table - so the
// unknown branch is the empty type: a record with no object, which is a real
// answer (custom reporting with no target dimensions has none), and no
// subject says so. Inventing one would attach the alert to something.
//
// A host is a subject only by its host id. The consumer reads a cmdb/host
// subject as one and refuses anything else as an invalid id, without falling
// back to the address and cloud it would otherwise resolve the host from; a
// host placed by "<ip>|<cloud>" therefore writes no subject, and the record's
// dimensions, which carry the address and cloud whole, name it.
func wireSubjectFor(subject contract.MonitorSubject) *wireSubject {
	naming, known := subjectSystems[subject.Type]
	if !known || subject.ID == "" {
		return nil
	}
	if subject.Type == contract.MonitorSubjectHost && !positiveHostID(subject.ID) {
		return nil
	}
	return &wireSubject{System: naming.System, Type: naming.Type, ID: subject.ID}
}

func wireTime(epochSeconds int64) string {
	return time.Unix(epochSeconds, 0).UTC().Format(time.RFC3339)
}

// title and content are a plain statement of the decision. They are a starting
// point the consumer enriches with the strategy and the resource, so they name
// only what this process established, and never guess a metric's meaning.
func title(language i18n.Language, event *contract.TriggerEventV1, primary contract.LevelResultV1, action string) string {
	return i18n.Title(language, event.StrategyRef.StrategyID, primary.LevelID, action)
}

func content(language i18n.Language, event *contract.TriggerEventV1, primary contract.LevelResultV1, noData bool) string {
	window := primary.DecisionWindow.Trigger
	if noData {
		// A recovery is the group reporting again, which is what this point
		// observed; its period count is zero by construction and saying "no
		// data for 0 periods" would describe the opposite of the decision.
		// The envelope only goes out while the consumer holds an open alert
		// on the series, so "again" is the case it is sent in.
		if event.EventKind == contract.TriggerEventRecovery {
			return i18n.DataAgainContent(language, wireTime(event.RecordRef.SourceTime))
		}
		return i18n.NoDataContent(language, noDataPeriods(event.Observed), wireTime(event.RecordRef.SourceTime))
	}
	// A level that no data ended says so, in the words the platform's own
	// recovery check uses (recover.py:191-197): the point it was decided on
	// is the zero that is no observation, and the window line would read as
	// an ordinary recovery.
	if event.EventKind == contract.TriggerEventRecovery && primary.DecisionWindow.Recovery.EndedBy == contract.RecoveryEndedByNoData {
		return i18n.NoDataEndContent(language, primary.DecisionWindow.Recovery.End == contract.RecoveryEndClose)
	}
	if staleClosed(event) {
		return i18n.StaleCloseContent(language)
	}
	values := renderedValues(event.Observed)
	if inputs := renderedInputs(language, event.DetectionSnapshot); inputs != "" {
		values = inputs
	}
	if values == "" {
		values = i18n.NoValue(language)
	}
	return i18n.WindowContent(language, values, wireTime(event.RecordRef.SourceTime), window.ObservedAnomalies, window.WindowSize)
}

// noDataPeriods is how many periods the group has been silent, as the absence
// evaluation counted it and carried it on the point; "" when it carried none.
// It is not recomputed here from anything: this process would have to know the
// period and the clock to do that, and the number would then disagree with the
// one that was detected on.
func noDataPeriods(observed contract.TriggerObservedV1) string {
	if raw, carried := observed.Values[contract.NoDataPeriodFactField]; carried {
		return string(raw)
	}
	return ""
}

// renderedInputs is the decided record of an item detected over several
// inputs as its content words it (015 F1 section 7): each input as its shown
// name, its value and unit, in the order the item lists them, joined by 且.
// Read off the event's snapshot, which alone carries the names; "" for an
// event of one query, or one whose snapshot was dropped - its values are
// then named by their references.
func renderedInputs(language i18n.Language, snapshot json.RawMessage) string {
	if len(snapshot) == 0 {
		return ""
	}
	var decoded contract.DetectionSnapshotV1
	if err := json.Unmarshal(snapshot, &decoded); err != nil || decoded.Version != contract.DetectionSnapshotVersionMultiDetect ||
		len(decoded.Inputs) == 0 || len(decoded.Levels) == 0 {
		return ""
	}
	parts := make([]string, 0, len(decoded.Inputs))
	for _, algorithm := range decoded.Levels[0].Algorithms {
		input, found := decoded.Inputs[algorithm.InputRef]
		if !found || input.State != "SUCCESS" {
			return ""
		}
		parts = append(parts, input.DisplayName+"="+trimmedDecimal(string(input.Value))+unitSuffix(input.Unit))
	}
	return i18n.InputsJoined(language, parts)
}

// unitSuffix is how the content writes the unit a judged value is in (a
// platform unit id): percent as %, a unit of no scale as nothing, any other
// by its id.
func unitSuffix(unit string) string {
	switch unit {
	case "percent":
		return "%"
	case "", "none", "short":
		return ""
	}
	return " " + unit
}

// trimmedDecimal is a judged value as a reader reads it: the snapshot holds
// it at the threshold's precision, 86.000000, and the content says 86.
// A value rounded to zero from below reads as 0, not -0.
func trimmedDecimal(value string) string {
	if !strings.Contains(value, ".") || strings.ContainsAny(value, "eE") {
		return value
	}
	trimmed := strings.TrimSuffix(strings.TrimRight(value, "0"), ".")
	if trimmed == "-0" {
		return "0"
	}
	return trimmed
}

func renderedValues(observed contract.TriggerObservedV1) string {
	names := make([]string, 0, len(observed.Values))
	for name := range observed.Values {
		names = append(names, name)
	}
	sort.Strings(names)
	rendered := ""
	for _, name := range names {
		if rendered != "" {
			rendered += ", "
		}
		rendered += name + "=" + string(observed.Values[name])
		if observed.Unit != "" {
			rendered += observed.Unit
		}
	}
	return rendered
}
