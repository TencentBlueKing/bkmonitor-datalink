// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package contract

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// CloneLevelResultsV1 copies level results so that the copy shares nothing
// with them: a LevelResultV1 holds its Detect evidence by pointer, and the
// evidence holds its normalized value and ordinals by reference, so a plain
// copy of the slice is one set of evidence under two names, and writing one
// rewrites the other.
func CloneLevelResultsV1(results []LevelResultV1) []LevelResultV1 {
	if results == nil {
		return nil
	}
	cloned := make([]LevelResultV1, len(results))
	for index, result := range results {
		if result.DetectEvidence != nil {
			evidence := *result.DetectEvidence
			if evidence.NormalizedValue != nil {
				evidence.NormalizedValue = append(json.RawMessage{}, evidence.NormalizedValue...)
			}
			evidence.MatchedAlgorithmOrdinal = cloneUint32(evidence.MatchedAlgorithmOrdinal)
			evidence.MatchedGroupOrdinal = cloneUint32(evidence.MatchedGroupOrdinal)
			result.DetectEvidence = &evidence
		}
		cloned[index] = result
	}
	return cloned
}

func cloneRawValues(values map[string]json.RawMessage) map[string]json.RawMessage {
	if values == nil {
		return nil
	}
	cloned := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		if value != nil {
			value = append(json.RawMessage{}, value...)
		}
		cloned[key] = value
	}
	return cloned
}

func cloneUint32(value *uint32) *uint32 {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// BuildTriggerEventV1 builds the event from its input; the event shares
// nothing with the input it was built from: its level results, record
// dimensions and observed values are copies (CloneLevelResultsV1).
func BuildTriggerEventV1(input TriggerEventBuildInputV1) (*TriggerEventV1, error) {
	if input.MaxEvidenceBytes <= 0 {
		return nil, invalid("trigger_event.max_evidence_bytes", "must be positive")
	}
	results := CloneLevelResultsV1(input.LevelResults)
	sort.Slice(results, func(left, right int) bool { return results[left].LevelID < results[right].LevelID })
	if err := validateSuccessfulLevelResultsV1(results, input.RecordRef.Absent); err != nil {
		return nil, err
	}
	evidence, err := CanonicalJSONV2(results)
	if err != nil {
		return nil, err
	}
	if len(evidence) > input.MaxEvidenceBytes {
		return nil, invalid("trigger_event.level_results", "evidence exceeds admitted byte limit")
	}
	computedKind, primary, err := aggregateTriggerEventV1(results)
	if err != nil {
		return nil, err
	}
	if input.EventKind != computedKind {
		return nil, invalid("trigger_event.event_kind", "does not match successful active Level results")
	}
	semanticDigest, err := deriveEventSemanticDigestWithSnapshot(
		input.EventKind, results, input.DetectPlanFingerprint, input.TriggerStateFingerprint, input.StrategyRef,
	)
	if err != nil {
		return nil, err
	}
	eventID, err := DeriveTriggerEventIDV1(
		input.TenantID, input.BusinessID, input.PlanRef.StrategyID, input.PlanRef.StateCompatibilityHash,
		input.RecordRef.RecordID, input.EventKind, semanticDigest,
	)
	if err != nil {
		return nil, err
	}
	// The record's dimensions and the observed values are maps of raw
	// values, copied for the reason the level results are.
	recordRef, observed := input.RecordRef, input.Observed
	recordRef.Dimensions, observed.Values = cloneRawValues(recordRef.Dimensions), cloneRawValues(observed.Values)
	event := &TriggerEventV1{
		Schema: Schema{Name: TriggerEventSchemaV1, Major: 1, Minor: 0}, RequiredFeatures: []string{},
		EventID: eventID, EventSemanticDigest: semanticDigest, EventKind: input.EventKind, PrimaryLevelID: primary,
		TenantID: input.TenantID, BusinessID: input.BusinessID, PlanRef: input.PlanRef, RecordRef: recordRef,
		Observed: observed, LevelResults: results, EvaluationTime: input.EvaluationTime,
		DetectPlanFingerprint: input.DetectPlanFingerprint, TriggerStateFingerprint: input.TriggerStateFingerprint,
		Trace:     TriggerEventTraceV1{ExecutionID: input.ExecutionID},
		DedupeMD5: input.DedupeMD5,
	}
	if input.StrategyRef != nil {
		ref := *input.StrategyRef
		event.StrategyRef = &ref
		event.Schema.Minor = 1
		if event.DedupeMD5 != "" {
			event.Schema.Minor = 2
		}
	}
	if err := ValidateTriggerEventV1(event); err != nil {
		return nil, err
	}
	return event, nil
}

func DeriveEventSemanticDigestV1(eventKind string, results []LevelResultV1, detectPlanFingerprint, triggerStateFingerprint string) (string, error) {
	if eventKind != TriggerEventAbnormal && eventKind != TriggerEventRecovery {
		return "", invalid("trigger_event.event_kind", "unsupported value")
	}
	if !isSHA256Hex(detectPlanFingerprint) || !isSHA256Hex(triggerStateFingerprint) {
		return "", invalid("trigger_event", "Plan fingerprints must be 64 lowercase hexadecimal characters")
	}
	type semanticLevel struct {
		LevelID                 uint32 `json:"level_id"`
		Priority                uint32 `json:"priority"`
		Result                  string `json:"result"`
		LevelTriggerFingerprint string `json:"level_trigger_fingerprint"`
	}
	levels := make([]semanticLevel, 0, len(results))
	for _, result := range results {
		if !isSHA256Hex(result.LevelTriggerFingerprint) {
			return "", invalid("trigger_event.level_results.level_trigger_fingerprint", "must be 64 lowercase hexadecimal characters")
		}
		levels = append(levels, semanticLevel{
			LevelID: result.LevelID, Priority: result.Priority, Result: result.Result,
			LevelTriggerFingerprint: result.LevelTriggerFingerprint,
		})
	}
	return digestCanonicalV2("trigger_event.event_semantic_digest", "event-semantic-digest-v1", struct {
		EventKind               string          `json:"event_kind"`
		Levels                  []semanticLevel `json:"levels"`
		DetectPlanFingerprint   string          `json:"detect_plan_fingerprint"`
		TriggerStateFingerprint string          `json:"trigger_state_fingerprint"`
	}{eventKind, levels, detectPlanFingerprint, triggerStateFingerprint})
}

func DeriveTriggerEventIDV1(tenantID, businessID, strategyID, stateCompatibilityHash, recordID, eventKind, semanticDigest string) (string, error) {
	if tenantID == "" || !utf8.ValidString(tenantID) || !canonicalSignedDecimalPattern.MatchString(businessID) ||
		!canonicalDecimalPattern.MatchString(strategyID) || !isSHA256Hex(stateCompatibilityHash) ||
		!isSHA256Hex(recordID) || !isSHA256Hex(semanticDigest) {
		return "", invalid("trigger_event.event_id", "contains invalid identity")
	}
	if eventKind != TriggerEventAbnormal && eventKind != TriggerEventRecovery {
		return "", invalid("trigger_event.event_kind", "unsupported value")
	}
	return deriveLengthPrefixedSHA256(
		"trigger_event.event_id", "event-id-v1", []byte(tenantID), []byte(businessID), []byte(strategyID),
		[]byte(stateCompatibilityHash), []byte(recordID), []byte(eventKind), []byte(semanticDigest),
	)
}

func deriveEventSemanticDigestWithSnapshot(eventKind string, results []LevelResultV1, detect, trigger string, ref *StrategySnapshotRef) (string, error) {
	legacyDigest, err := DeriveEventSemanticDigestV1(eventKind, results, detect, trigger)
	if err != nil || ref == nil {
		return legacyDigest, err
	}
	return digestCanonicalV2("trigger_event.event_semantic_digest", "event-semantic-digest-v1.1", struct {
		ResultDigest string              `json:"result_digest"`
		StrategyRef  StrategySnapshotRef `json:"strategy_ref"`
	}{legacyDigest, *ref})
}

func ValidateTriggerEventV1(event *TriggerEventV1) error {
	if event == nil {
		return invalid("trigger_event", "must be non-null")
	}
	if event.Schema.Name != TriggerEventSchemaV1 || event.Schema.Major != 1 || event.Schema.Minor < 0 || event.Schema.Minor > 2 || event.RequiredFeatures == nil || len(event.RequiredFeatures) != 0 {
		return invalid("trigger_event.schema", "unsupported header")
	}
	if (event.Schema.Minor >= 1) != (event.StrategyRef != nil) {
		return invalid("trigger_event.strategy_ref", "required by schema 1.1 and 1.2")
	}
	if event.Schema.Minor == 2 {
		if _, err := hex.DecodeString(event.DedupeMD5); err != nil || len(event.DedupeMD5) != 32 || strings.ToLower(event.DedupeMD5) != event.DedupeMD5 {
			return invalid("trigger_event.dedupe_md5", "must be 32 lowercase hexadecimal characters")
		}
	} else if event.DedupeMD5 != "" {
		return invalid("trigger_event.dedupe_md5", "only supported in schema 1.2")
	}
	if ref := event.StrategyRef; ref != nil {
		if ref.TenantID != event.TenantID || ref.BusinessID == 0 || strconv.FormatInt(ref.BusinessID, 10) != event.BusinessID ||
			ref.StrategyID <= 0 || strconv.FormatInt(ref.StrategyID, 10) != event.PlanRef.StrategyID || ref.Revision <= 0 {
			return invalid("trigger_event.strategy_ref", "must match event identity and contain a positive immutable revision")
		}
	}
	if event.TenantID == "" || !utf8.ValidString(event.TenantID) || !canonicalSignedDecimalPattern.MatchString(event.BusinessID) ||
		!canonicalDecimalPattern.MatchString(event.PlanRef.StrategyID) || event.PlanRef.StrategyRevision == "" || !utf8.ValidString(event.PlanRef.StrategyRevision) ||
		!isSHA256Hex(event.PlanRef.StateCompatibilityHash) || !isSHA256Hex(event.EventSemanticDigest) ||
		!isSHA256Hex(event.RecordRef.RecordID) || !isSHA256Hex(event.RecordRef.DimensionIdentityDigest) ||
		!isSHA256Hex(event.DetectPlanFingerprint) || !isSHA256Hex(event.TriggerStateFingerprint) ||
		event.RecordRef.SourceTime < 0 || event.EvaluationTime < 0 || !isOpaqueASCII(event.Trace.ExecutionID) {
		return invalid("trigger_event", "contains invalid identity, fingerprint or time")
	}
	if event.RecordRef.Dimensions == nil || event.Observed.Values == nil {
		return invalid("trigger_event", "dimensions and observed values must be objects")
	}
	// The same spelling as business_id: the attribution falls back to the
	// Plan's own business, so whatever business_id admits this admits.
	if event.AttributedBusinessID != "" && (!canonicalSignedDecimalPattern.MatchString(event.AttributedBusinessID) || event.AttributedBusinessID == "0") {
		return invalid("trigger_event.attributed_business_id", "must be a canonical non-zero decimal when present")
	}
	if err := validateSuccessfulLevelResultsV1(event.LevelResults, event.RecordRef.Absent); err != nil {
		return err
	}
	for _, result := range event.LevelResults {
		if result.DecisionWindow.SourceTime != event.RecordRef.SourceTime {
			return invalid("trigger_event.level_results.decision_window.source_time", "must match record_ref.source_time")
		}
	}
	kind, primary, err := aggregateTriggerEventV1(event.LevelResults)
	if err != nil {
		return err
	}
	if kind != event.EventKind || primary != event.PrimaryLevelID {
		return invalid("trigger_event", "event kind or primary Level does not match Level results")
	}
	expectedSemanticDigest, err := deriveEventSemanticDigestWithSnapshot(
		event.EventKind, event.LevelResults, event.DetectPlanFingerprint, event.TriggerStateFingerprint, event.StrategyRef,
	)
	if err != nil {
		return err
	}
	if event.EventSemanticDigest != expectedSemanticDigest {
		return invalid("trigger_event.event_semantic_digest", "does not match canonical Level results and fingerprints")
	}
	expectedID, err := DeriveTriggerEventIDV1(
		event.TenantID, event.BusinessID, event.PlanRef.StrategyID, event.PlanRef.StateCompatibilityHash,
		event.RecordRef.RecordID, event.EventKind, event.EventSemanticDigest,
	)
	if err != nil {
		return err
	}
	if event.EventID != expectedID {
		return invalid("trigger_event.event_id", "does not match stable identity")
	}
	return nil
}

func EncodeTriggerEventV1(event *TriggerEventV1) ([]byte, error) {
	if err := ValidateTriggerEventV1(event); err != nil {
		return nil, err
	}
	return CanonicalJSONV2(event)
}

func DecodeTriggerEventV1(payload []byte) (*TriggerEventV1, error) {
	limit := len(payload)
	if limit == 0 {
		limit = 1
	}
	return DecodeTriggerEventV1WithLimits(payload, TriggerEventReaderLimitsV1{MaxPayloadBytes: limit, MaxEvidenceBytes: limit})
}

func DecodeTriggerEventV1WithLimits(payload []byte, limits TriggerEventReaderLimitsV1) (*TriggerEventV1, error) {
	if limits.MaxPayloadBytes <= 0 || limits.MaxEvidenceBytes <= 0 {
		return nil, invalid("trigger_event.reader_limits", "payload and evidence limits must be positive")
	}
	if len(payload) == 0 || len(payload) > limits.MaxPayloadBytes {
		return nil, invalid("trigger_event", "encoded bytes exceed Reader limit")
	}
	required := []string{
		"schema", "required_features", "event_id", "event_semantic_digest", "event_kind", "primary_level_id", "tenant_id",
		"business_id", "plan_ref", "record_ref", "observed", "level_results", "evaluation_time", "detect_plan_fingerprint",
		"trigger_state_fingerprint", "trace",
	}
	// Inspect only the schema before selecting the strict field set. Other
	// output contracts remain 1.0; a snapshot reference is mandatory in 1.1.
	var header struct {
		Schema Schema `json:"schema"`
	}
	if err := json.Unmarshal(payload, &header); err != nil {
		return nil, err
	}
	if header.Schema.Minor >= 1 {
		required = append(required, "strategy_ref")
	}
	if header.Schema.Minor == 2 {
		required = append(required, "dedupe_md5")
	}
	// attributed_business_id is optional in every minor: a global business
	// Plan's events carry it and no other Plan's do, and a reader must take
	// both. Present, it is never null.
	object, err := validateOutputHeaderV1(payload, "trigger_event", TriggerEventSchemaV1, required, "attributed_business_id")
	if err != nil {
		return nil, err
	}
	if raw, present := object["attributed_business_id"]; present && bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, invalid("trigger_event.attributed_business_id", "must be omitted instead of null")
	}
	if header.Schema.Minor >= 1 {
		if _, err := validateJSONObjectFields(object["strategy_ref"], "trigger_event.strategy_ref", []string{"bk_tenant_id", "strategy_bk_biz_id", "strategy_id", "strategy_revision"}, nil, false); err != nil {
			return nil, err
		}
	}
	if len(bytes.TrimSpace(object["level_results"])) > limits.MaxEvidenceBytes {
		return nil, invalid("trigger_event.level_results", "encoded evidence exceeds Reader limit")
	}
	nested := []struct {
		field    string
		raw      json.RawMessage
		required []string
		optional []string
	}{
		{"plan_ref", object["plan_ref"], []string{"strategy_id", "strategy_revision", "state_compatibility_hash"}, nil},
		{"record_ref", object["record_ref"], []string{"record_id", "source_time", "dimension_identity_digest", "dimensions"}, []string{"absent"}},
		{"observed", object["observed"], []string{"values", "unit"}, nil},
		{"trace", object["trace"], []string{"execution_id"}, nil},
	}
	for _, item := range nested {
		if _, err := validateJSONObjectFields(item.raw, "trigger_event."+item.field, item.required, item.optional, false); err != nil {
			return nil, err
		}
	}
	var rawResults []json.RawMessage
	if err := decodeJSONObject(object["level_results"], &rawResults); err != nil {
		return nil, err
	}
	for index, rawResult := range rawResults {
		path := "trigger_event.level_results[" + strconv.Itoa(index) + "]"
		resultObject, err := validateJSONObjectFields(rawResult, path, []string{"level_id", "priority", "result", "decision_window", "level_trigger_fingerprint"}, []string{"level_code", "detect_evidence"}, false)
		if err != nil {
			return nil, err
		}
		if code, ok := resultObject["level_code"]; ok && bytes.Equal(bytes.TrimSpace(code), []byte("null")) {
			return nil, invalid(path+".level_code", "must be omitted instead of null")
		}
		window, err := validateJSONObjectFields(resultObject["decision_window"], path+".decision_window", []string{"type", "version", "source_time", "trigger", "recovery", "history_completeness", "window_evidence"}, nil, false)
		if err != nil {
			return nil, err
		}
		if _, err := validateJSONObjectFields(window["trigger"], path+".decision_window.trigger", []string{"window_start", "window_end", "window_size", "required_anomalies", "observed_anomalies"}, []string{"anomaly_begin_time"}, false); err != nil {
			return nil, err
		}
		if _, err := validateJSONObjectFields(window["recovery"], path+".decision_window.recovery", []string{"enabled", "required_consecutive_windows", "observed_consecutive_misses", "oldest_window_start"}, []string{"skipped_windows", "withheld", "end", "ended_by"}, false); err != nil {
			return nil, err
		}
		if _, err := validateJSONObjectFields(window["window_evidence"], path+".decision_window.window_evidence", []string{"anomaly_timestamps_digest", "late_accepted"}, nil, false); err != nil {
			return nil, err
		}
		rawDetect, hasDetect := resultObject["detect_evidence"]
		if !hasDetect {
			// Whether it may be left out is the semantic validation's: only
			// on an event about an absent series.
			continue
		}
		detect, err := validateJSONObjectFields(rawDetect, path+".detect_evidence", []string{"detection_result", "predicate_digest", "normalized_value", "effective_time_status"}, []string{"matched_algorithm_ordinal", "matched_group_ordinal", "result_reason"}, false)
		if err != nil {
			return nil, err
		}
		for _, optional := range []string{"matched_algorithm_ordinal", "matched_group_ordinal", "result_reason"} {
			if value, ok := detect[optional]; ok && bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, invalid(path+".detect_evidence."+optional, "must be omitted instead of null")
			}
		}
	}
	var event TriggerEventV1
	if err := decodeJSONObject(payload, &event); err != nil {
		return nil, err
	}
	if err := ValidateTriggerEventV1(&event); err != nil {
		return nil, err
	}
	return &event, nil
}

// validateSuccessfulLevelResultsV1 checks an event's level results. absent
// is the event's record being an absent series (TriggerRecordRefV1.Absent):
// then every level is a RECOVERY no data ended, with no detect evidence, and
// on every other event every level carries it.
func validateSuccessfulLevelResultsV1(results []LevelResultV1, absent bool) error {
	if len(results) == 0 {
		return invalid("trigger_event.level_results", "must contain at least one successful active Level result")
	}
	previous := uint32(0)
	for index := range results {
		result := results[index]
		if result.LevelID == 0 || result.Priority == 0 || (index > 0 && result.LevelID <= previous) {
			return invalid("trigger_event.level_results", "Level ids must be positive, sorted and unique")
		}
		if !isSHA256Hex(result.LevelTriggerFingerprint) {
			return invalid("trigger_event.level_results.level_trigger_fingerprint", "must be 64 lowercase hexadecimal characters")
		}
		switch result.Result {
		case LevelResultAbnormal, LevelResultNormal, LevelResultRecovery:
		default:
			return invalid("trigger_event.level_results.result", "only successful active three-state results are allowed")
		}
		window := result.DecisionWindow
		if window.Type != "N_OF_M_WITH_CONTINUOUS_MISS" || window.Version != 1 || window.SourceTime < 0 ||
			window.Trigger.WindowStart < 0 || window.Trigger.WindowEnd < window.Trigger.WindowStart || window.Trigger.WindowSize == 0 ||
			window.Trigger.WindowEnd != window.SourceTime ||
			window.Trigger.RequiredAnomalies == 0 ||
			window.Trigger.ObservedAnomalies > window.Trigger.WindowSize ||
			window.Recovery.OldestWindowStart < 0 || window.Recovery.OldestWindowStart > window.SourceTime ||
			!isSHA256Hex(window.WindowEvidence.AnomalyTimestampsDigest) {
			return invalid("trigger_event.level_results.decision_window", "contains invalid bounded window evidence")
		}
		if window.HistoryCompleteness != "FULL" && window.HistoryCompleteness != "WARMING" && window.HistoryCompleteness != "GAPPED" {
			return invalid("trigger_event.level_results.decision_window.history_completeness", "must be FULL, WARMING or GAPPED")
		}
		if window.Recovery.Enabled && window.Recovery.RequiredConsecutiveWindows == 0 {
			return invalid("trigger_event.level_results.decision_window.recovery", "enabled recovery requires a positive window count")
		}
		if absent {
			endedBy := window.Recovery.EndedBy
			if result.DetectEvidence != nil || result.Result != LevelResultRecovery ||
				(endedBy != RecoveryEndedByNoData && endedBy != RecoveryEndedBySeriesAbsent) ||
				window.Trigger.ObservedAnomalies >= window.Trigger.RequiredAnomalies || window.Recovery.Withheld != "" {
				return invalid("trigger_event.level_results", "an absent series' event carries only RECOVERY no data or its absence ended, with no detect evidence")
			}
			if end := window.Recovery.End; end != "" && end != RecoveryEndClose {
				return invalid("trigger_event.level_results.decision_window.recovery.end", "names no closed ending")
			}
			if endedBy == RecoveryEndedBySeriesAbsent && window.Recovery.End != RecoveryEndClose {
				return invalid("trigger_event.level_results.decision_window.recovery.end", "a series' absence ends its alert closed")
			}
			previous = result.LevelID
			continue
		}
		if result.DetectEvidence == nil {
			return invalid("trigger_event.level_results.detect_evidence", "is required on a level result about a record")
		}
		detect := *result.DetectEvidence
		if (detect.DetectionResult != "ANOMALOUS" && detect.DetectionResult != "NORMAL") ||
			!isSHA256Hex(detect.PredicateDigest) || len(detect.NormalizedValue) == 0 ||
			detect.EffectiveTimeStatus != "ACTIVE" {
			return invalid("trigger_event.level_results.detect_evidence", "contains invalid successful active Detect evidence")
		}
		if _, err := CanonicalJSONV2(detect.NormalizedValue); err != nil {
			return invalid("trigger_event.level_results.detect_evidence.normalized_value", err.Error())
		}
		triggerSatisfied := window.Trigger.ObservedAnomalies >= window.Trigger.RequiredAnomalies
		recoverySatisfied := window.Recovery.Enabled &&
			window.Recovery.ObservedConsecutiveMisses >= window.Recovery.RequiredConsecutiveWindows
		if triggerSatisfied && recoverySatisfied {
			return invalid("trigger_event.level_results.decision_window", "trigger and recovery cannot both be satisfied")
		}
		if withheld := window.Recovery.Withheld; withheld != "" && (!recoverySatisfied || !slices.Contains(RecoveryWithheldReasons, withheld)) {
			return invalid("trigger_event.level_results.decision_window.recovery.withheld", "names no closed reason, or a recovery the windows did not meet")
		}
		if end := window.Recovery.End; end != "" && (end != RecoveryEndClose || result.Result != LevelResultRecovery) {
			return invalid("trigger_event.level_results.decision_window.recovery.end", "names no closed ending, or is not on a RECOVERY")
		}
		endedByNoData := window.Recovery.EndedBy == RecoveryEndedByNoData
		// A satisfied trigger beside it is refused below, by the result it
		// expects: ABNORMAL or NORMAL, never this RECOVERY.
		if endedBy := window.Recovery.EndedBy; endedBy != "" && (!endedByNoData || window.Recovery.Withheld != "") {
			return invalid("trigger_event.level_results.decision_window.recovery.ended_by", "names no closed cause, or a recovery also withheld")
		}
		expectedResult := LevelResultNormal
		if detect.DetectionResult == "ANOMALOUS" && triggerSatisfied {
			expectedResult = LevelResultAbnormal
		} else if !triggerSatisfied && (recoverySatisfied && window.Recovery.Withheld == "" || endedByNoData) {
			expectedResult = LevelResultRecovery
		}
		if result.Result != expectedResult {
			return invalid("trigger_event.level_results.result", "does not match current Detect result and trigger/recovery window evidence")
		}
		// An incomplete window may escalate, and may close what it opened, but
		// may not call the Level normal.
		//
		// It used to permit ABNORMAL alone. That was sound in one direction --
		// anomalies counted across a hole are a lower bound, so an incomplete
		// window never over-fires -- and the cost was in the other: an alert
		// opened on an incomplete window could not close until the window was
		// FULL again, and a window that stays short holds it open for ever.
		// The cost is now measured rather than assumed: of 3305 enabled
		// strategies, 35 have a window longer than the interval between
		// releases and so never reach FULL at all, and one of them was holding
		// nine anomalous series with three missing positions out of 1469. That
		// is why decision-022 overturned it; it was a deliberate trade made
		// without those numbers.
		//
		// RECOVERY is admitted only with the evidence for it, which is checked
		// above and repeated in the condition rather than assumed: a Level
		// claiming recovery on an incomplete window and carrying no recovery
		// evidence is still refused whole. NORMAL stays refused, so the
		// monotonic half of the rule is intact -- an incomplete window cannot
		// say a Level is fine, only that what it opened is over.
		if window.HistoryCompleteness != "FULL" {
			switch {
			case result.Result == LevelResultAbnormal:
			case result.Result == LevelResultRecovery && (recoverySatisfied || endedByNoData):
			default:
				return invalid("trigger_event.level_results.result",
					"WARMING and GAPPED history permit only ABNORMAL and evidenced RECOVERY")
			}
		}
		// A recovery window starting after the record it was reached from is
		// refused with the rest of the bounded window evidence above, by the
		// same OldestWindowStart > SourceTime comparison. It is not repeated
		// here: a second copy is a branch no event can reach, and the walk's
		// own comments call that code no round runs.
		previous = result.LevelID
	}
	return nil
}

func aggregateTriggerEventV1(results []LevelResultV1) (string, uint32, error) {
	kind := ""
	for _, result := range results {
		if result.Result == LevelResultAbnormal {
			kind = TriggerEventAbnormal
			break
		}
		if result.Result == LevelResultRecovery {
			kind = TriggerEventRecovery
		}
	}
	if kind == "" {
		return "", 0, invalid("trigger_event.level_results", "all NORMAL results do not produce an event")
	}
	primary := uint32(0)
	primaryPriority := ^uint32(0)
	for _, result := range results {
		if result.Result != kind {
			continue
		}
		if result.Priority < primaryPriority || (result.Priority == primaryPriority && (primary == 0 || result.LevelID < primary)) {
			primary = result.LevelID
			primaryPriority = result.Priority
		}
	}
	return kind, primary, nil
}

func validateOutputHeaderV1(payload []byte, field, schemaName string, required []string, optional ...string) (map[string]json.RawMessage, error) {
	object, err := validateJSONObjectFields(payload, field, required, optional, false)
	if err != nil {
		return nil, err
	}
	if _, err := validateSchemaRawV2(object["schema"], field+".schema", schemaName, 1); err != nil {
		return nil, err
	}
	if err := validateRequiredFeaturesRawV2(object["required_features"], field+".required_features"); err != nil {
		return nil, err
	}
	return object, nil
}
