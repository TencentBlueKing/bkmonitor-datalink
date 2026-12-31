// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package legacyoutput emits the existing Python monitor-event protocol using
// Go only. It never invokes Python or reevaluates detection rules.
package legacyoutput

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/i18n"
)

type Event struct {
	EventID   string
	Payload   json.RawMessage
	DedupeMD5 string
}

type Snapshot struct {
	StrategyID int64
	Key        string
	Value      json.RawMessage
}

type SnapshotStore interface {
	SaveBatch(context.Context, []Snapshot) error
}

type Converter struct {
	Store          SnapshotStore
	SnapshotPrefix string
	Now            func() time.Time
	Pods           PodResolver
	PluginID       string
	// Language is the language an event's name and description are written in, read as each event is converted;
	// nil is Chinese (i18n.Provider).
	Language i18n.Provider
}

type strategyConfig struct {
	ID         int64  `json:"id"`
	BusinessID int64  `json:"bk_biz_id"`
	TenantID   string `json:"bk_tenant_id"`
	UpdateTime int64  `json:"update_time"`
	Name       string `json:"name"`
	Scenario   string `json:"scenario"`
	Items      []struct {
		ID      int64  `json:"id"`
		Name    string `json:"name"`
		Queries []struct {
			MetricID string `json:"metric_id"`
			PromQL   string `json:"promql"`
			DataType string `json:"data_type_label"`
		} `json:"query_configs"`
	} `json:"items"`
}

// FrozenStrategySources are what the converter decodes the frozen strategy
// document into. The operator evidence walks them for the keys alarmd reads.
func FrozenStrategySources() []reflect.Type {
	return []reflect.Type{reflect.TypeOf(strategyConfig{}), reflect.TypeOf(targetStrategy{})}
}

type preparedStrategy struct {
	config   strategyConfig
	raw      json.RawMessage
	snapshot string
	metrics  []string
	target   *PreparedTarget
}

func (c *Converter) ConvertBatch(ctx context.Context, events []contract.TriggerEventV1) ([]Event, error) {
	if len(events) == 0 {
		return []Event{}, nil
	}
	if c.Store == nil {
		return nil, fmt.Errorf("legacy snapshot store required")
	}
	judged := c.convertAll(ctx, events)
	output := make([]Event, 0, len(events))
	for index, err := range judged.failures {
		if err != nil {
			return nil, err
		}
		output = append(output, judged.events[index])
	}
	// Validate every event before one bounded, de-duplicated snapshot write.
	if err := c.Store.SaveBatch(ctx, judged.snapshots); err != nil {
		return nil, &SnapshotStoreError{Err: fmt.Errorf("save legacy snapshots: %w", err)}
	}
	return output, nil
}

// ConvertEach converts every event on its own account: the events and the
// failures it returns are aligned with the events it was given, and an event
// the converter will not write fails alone instead of taking the batch with
// it. A strategy whose frozen configuration cannot be prepared fails each of
// its own events and no other strategy's. The snapshots of the strategies
// that converted at least one event are written once, after every event has
// been judged, so isolating a bad event costs no extra write. That write is
// the one failure that says nothing about the events; it comes back as the
// third result, a SnapshotStoreError, and so does a cancelled context.
func (c *Converter) ConvertEach(ctx context.Context, events []contract.TriggerEventV1) ([]Event, []error, error) {
	if len(events) == 0 {
		return []Event{}, []error{}, nil
	}
	if c.Store == nil {
		return nil, nil, fmt.Errorf("legacy snapshot store required")
	}
	judged := c.convertAll(ctx, events)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	used := make([]bool, len(judged.snapshots))
	for index, err := range judged.failures {
		if err == nil && judged.snapshotOf[index] >= 0 {
			used[judged.snapshotOf[index]] = true
		}
	}
	kept := make([]Snapshot, 0, len(judged.snapshots))
	for index, snapshot := range judged.snapshots {
		if used[index] {
			kept = append(kept, snapshot)
		}
	}
	if len(kept) > 0 {
		if err := c.Store.SaveBatch(ctx, kept); err != nil {
			return nil, nil, &SnapshotStoreError{Err: fmt.Errorf("save legacy snapshots: %w", err)}
		}
	}
	return judged.events, judged.failures, nil
}

// judgedBatch is every event of a batch judged and nothing written: events
// and failures are aligned with the batch, snapshots holds one record per
// strategy that could be prepared, and snapshotOf says which of them each
// event converted against (-1 when its strategy could not be prepared).
type judgedBatch struct {
	events     []Event
	failures   []error
	snapshots  []Snapshot
	snapshotOf []int
}

func (c *Converter) convertAll(ctx context.Context, events []contract.TriggerEventV1) judgedBatch {
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	type prepared struct {
		strategy preparedStrategy
		snapshot int
		err      error
	}
	configs := map[string]prepared{}
	judged := judgedBatch{
		events: make([]Event, len(events)), failures: make([]error, len(events)),
		snapshots: make([]Snapshot, 0), snapshotOf: make([]int, len(events)),
	}
	pods := NewBatchPodResolver(c.Pods)
	// One language for the batch: the events of one write are written alike.
	language := c.Language.Current()
	for index, event := range events {
		judged.snapshotOf[index] = -1
		if event.StrategyRef != nil || event.LegacyOutput == nil || event.LegacyOutput.Configuration == nil {
			judged.failures[index] = fmt.Errorf("legacy event requires frozen context and no strategy_ref")
			continue
		}
		metadata := event.LegacyOutput.Configuration
		entry, exists := configs[metadata.StrategyKey()]
		if !exists {
			entry.snapshot = -1
			entry.strategy, entry.err = prepareStrategy(metadata, c.SnapshotPrefix)
			if entry.err != nil {
				entry.err = &StrategyConfigError{Err: entry.err}
			}
			if entry.err == nil {
				entry.snapshot = len(judged.snapshots)
				judged.snapshots = append(judged.snapshots, Snapshot{
					StrategyID: entry.strategy.config.ID, Key: entry.strategy.snapshot, Value: entry.strategy.raw,
				})
			}
			configs[metadata.StrategyKey()] = entry
		}
		if entry.err != nil {
			judged.failures[index] = entry.err
			continue
		}
		judged.snapshotOf[index] = entry.snapshot
		judged.events[index], judged.failures[index] = convertEvent(ctx, event, entry.strategy, now.Unix(), pods, c.PluginID, language)
	}
	return judged
}

// prepareStrategy reads one frozen strategy configuration into what every
// event of it converts against. A failure here is the strategy's, and every
// event of that strategy shares it.
func prepareStrategy(metadata *contract.FrozenLegacyOutput, snapshotPrefix string) (preparedStrategy, error) {
	var frozen preparedStrategy
	frozen.raw = metadata.StrategyJSON()
	if err := json.Unmarshal(frozen.raw, &frozen.config); err != nil {
		return preparedStrategy{}, err
	}
	var err error
	frozen.target, err = PrepareTarget(frozen.raw)
	if err != nil {
		return preparedStrategy{}, err
	}
	s := frozen.config
	if s.ID <= 0 || s.BusinessID == 0 || s.UpdateTime <= 0 || s.Name == "" || len(s.Items) == 0 || len(s.Items[0].Queries) == 0 {
		return preparedStrategy{}, fmt.Errorf("incomplete frozen legacy strategy")
	}
	frozen.snapshot = strings.TrimSuffix(snapshotPrefix, ".") + ".cache.strategy.snapshot." + strconv.FormatInt(s.ID, 10) + "." + strconv.FormatInt(s.UpdateTime, 10)
	if snapshotPrefix == "" {
		frozen.snapshot = strings.TrimPrefix(frozen.snapshot, ".")
	}
	seen := map[string]bool{}
	addMetric := func(value string) {
		if !seen[value] {
			seen[value] = true
			frozen.metrics = append(frozen.metrics, value)
		}
	}
	for _, item := range s.Items {
		for _, query := range item.Queries {
			addMetric(query.MetricID)
		}
	}
	for _, item := range s.Items {
		addMetric(item.Name)
	}
	for _, item := range s.Items {
		for _, query := range item.Queries {
			if query.PromQL != "" {
				addMetric(query.PromQL)
			}
		}
	}
	return frozen, nil
}

// StrategyConfigError is a refusal whose cause is the frozen strategy
// configuration itself: it cannot be read, is incomplete, or names no item
// or level the event was decided for. The strategy's owner fixes it; every
// other refusal is alarmd's own.
type StrategyConfigError struct {
	Err error
}

func (err *StrategyConfigError) Error() string { return err.Err.Error() }

func (err *StrategyConfigError) Unwrap() error { return err.Err }

// SnapshotStoreError is the snapshot store not taking the batch. It is the
// one failure ConvertBatch returns that says nothing about the events: every
// other error is the converter's own answer about their content, which it
// gives again on every retry, while this one is a store that may answer next
// time. The pod cache does not fail this way -- an unreachable cache takes
// Python's no-instance branch and converts -- so the store is the only
// dependency on this path. It marks RetryableOutputDependency so the sink and
// the coordinator treat it as they treat a broker that did not acknowledge.
type SnapshotStoreError struct {
	Err error
}

func (err *SnapshotStoreError) Error() string {
	if err == nil || err.Err == nil {
		return "legacy snapshot store failed"
	}
	return err.Err.Error()
}

func (err *SnapshotStoreError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Err
}

func (err *SnapshotStoreError) RetryableOutputDependency() {}

// OutputFailureKind names the failure as the snapshot store's - a Redis's,
// not the broker's - whatever wraps it on the way up (observability's
// OutputFailureSnapshotStore; the word is spelled here, not imported, to keep
// this package free of the observation types).
func (err *SnapshotStoreError) OutputFailureKind() string { return "snapshot_store" }

func convertEvent(ctx context.Context, event contract.TriggerEventV1, frozen preparedStrategy, now int64, pods PodResolver, pluginID string,
	language i18n.Language,
) (Event, error) {
	if pluginID == "" {
		pluginID = "bkmonitor"
	}
	s := frozen.config
	metadata := event.LegacyOutput.Configuration
	if strconv.FormatInt(s.ID, 10) != event.PlanRef.StrategyID || strconv.FormatInt(s.BusinessID, 10) != event.BusinessID || (s.TenantID != "" && s.TenantID != event.TenantID) {
		return Event{}, fmt.Errorf("frozen legacy strategy identity mismatch")
	}
	itemName, itemFound := "", false
	for _, item := range s.Items {
		if strconv.FormatInt(item.ID, 10) == metadata.ItemID() {
			itemName, itemFound = item.Name, true
			break
		}
	}
	// The item id and the strategy are frozen together, so an item the
	// strategy does not hold is the freeze disagreeing with itself: alarmd's.
	// An item with no name, or a level the Python protocol has no severity
	// for, is the strategy as configured.
	if !itemFound {
		return Event{}, fmt.Errorf("frozen legacy item %s is not in its frozen strategy", metadata.ItemID())
	}
	if itemName == "" {
		return Event{}, &StrategyConfigError{Err: fmt.Errorf("legacy item %s has no name", metadata.ItemID())}
	}
	if event.PrimaryLevelID < 1 || event.PrimaryLevelID > 3 {
		return Event{}, &StrategyConfigError{Err: fmt.Errorf("legacy protocol has no severity for level %d", event.PrimaryLevelID)}
	}
	// The Python protocol represents anomaly points only. Anything else
	// reaching the converter is a routing mistake, and a loud one is better
	// than a topic filled with events Python would never have produced.
	if event.EventKind != contract.TriggerEventAbnormal {
		return Event{}, fmt.Errorf("legacy protocol carries anomaly points only, got %q", event.EventKind)
	}
	times := event.LegacyOutput.AnomalyTimestamps
	if len(times) == 0 {
		return Event{}, fmt.Errorf("ABNORMAL needs actual anomaly timestamps")
	}
	for i, ts := range times {
		if ts < 0 || ts > event.RecordRef.SourceTime || (i > 0 && ts <= times[i-1]) {
			return Event{}, fmt.Errorf("invalid actual anomaly timestamps")
		}
	}
	dimensionFields := metadata.DimensionFields()
	if metadata.DynamicDimensions() {
		for field := range event.RecordRef.Dimensions {
			dimensionFields = append(dimensionFields, field)
		}
		sort.Strings(dimensionFields)
	}
	// A no-data point's identity is its group's dimensions plus the tag, and
	// nothing else (nodata.py:106-107): the record carries exactly those, so
	// its own keys are the field list. The item's identity fields are not:
	// the item aggregates by its own dimensions and no-data by its
	// agg_dimension, and hashing the item's fields -- the absent ones as null
	// -- gave an object the backend never wrote. Its recovery looks the
	// group up by that md5 (recover.py:203-221), so each alert would have
	// opened and closed every round.
	//
	// The same list decides dimension_fields on the wire, sorted as the
	// backend sorts it (nodata.py:259).
	_, noData := event.RecordRef.Dimensions[contract.NoDataDimensionTag]
	if noData {
		dimensionFields = noDataDimensionFields(event.RecordRef.Dimensions)
	}
	identity := map[string]json.RawMessage{}
	for _, field := range dimensionFields {
		value, ok := event.RecordRef.Dimensions[field]
		if !ok {
			value = json.RawMessage("null")
		}
		identity[field] = value
	}
	rawIdentity, _ := json.Marshal(identity)
	md5, err := contract.PythonValueMD5(rawIdentity)
	if err != nil {
		return Event{}, err
	}
	level := strconv.FormatUint(uint64(event.PrimaryLevelID), 10)
	anomalyID := func(ts int64) string {
		return md5 + "." + strconv.FormatInt(ts, 10) + "." + strconv.FormatInt(s.ID, 10) + "." + metadata.ItemID() + "." + level
	}
	anomalyIDs := make([]string, 0, len(times))
	for _, ts := range times {
		anomalyIDs = append(anomalyIDs, anomalyID(ts))
	}
	value := event.Observed.Values["value"]
	var description string
	if noData {
		// A no-data point has no observed value, and the backend writes none:
		// its NO_DATA_VALUE is None. Reading one here is what made every
		// synthetic record fail conversion -- the point carries its detected
		// value under its own name, and taking that for the observed value
		// would put a 1 on an alert that says there is no data.
		value = nil
		description = noDataMessage(language, itemName, event.Observed.Values[contract.NoDataPeriodFactField])
	} else {
		valueText, err := contract.PythonScalarText(value)
		if err != nil {
			return Event{}, err
		}
		description = i18n.AnomalyDescription(language, event.EventKind, s.Name, itemName, level, valueText)
	}
	projection, err := frozen.target.Project(ctx, TargetScope{TenantID: event.TenantID, BusinessID: s.BusinessID}, event.RecordRef.Dimensions, dimensionFields, pods)
	if err != nil {
		return Event{}, err
	}
	keys := make([]string, 0, len(projection.Dimensions))
	for key := range projection.Dimensions {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	tags := make([]map[string]any, 0)
	dedupeKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		tags = append(tags, map[string]any{"key": key, "value": projection.Dimensions[key]})
		dedupeKeys = append(dedupeKeys, "tags."+key)
	}
	extraKeys := make([]string, 0, len(projection.AdditionalDimensions))
	for key := range projection.AdditionalDimensions {
		extraKeys = append(extraKeys, key)
	}
	sort.Strings(extraKeys)
	for _, key := range extraKeys {
		tags = append(tags, map[string]any{"key": key, "value": projection.AdditionalDimensions[key]})
	}
	additional := projection.AdditionalDimensions
	if additional == nil {
		additional = map[string]json.RawMessage{}
	}
	// Python's adapter stamps ABNORMAL on every event it produces.
	status, anomalyTime := contract.TriggerEventAbnormal, times[0]
	name := s.Name
	if _, ok := projection.Dimensions["__NO_DATA_DIMENSION__"]; ok {
		name = i18n.NoDataName(language, name)
	}
	dedupe, err := contract.MonitorDedupeMD5(event.PlanRef.StrategyID, event.BusinessID, event.RecordRef.Dimensions, contract.MonitorOutputIdentity{DimensionFields: dimensionFields})
	if err != nil {
		return Event{}, err
	}
	observed := event.Observed.Values
	if noData {
		// The shape the backend writes for a point that does not exist: the
		// period it was checked for, and a null where the value would be. The
		// key is "loads" in the backend and is kept as it is -- a reader
		// comparing the two protocols matches on the name, and a better name
		// here would be a difference to explain rather than one to find.
		observed = map[string]json.RawMessage{
			"timestamp": json.RawMessage(strconv.FormatInt(event.RecordRef.SourceTime, 10)),
			"loads":     json.RawMessage("null"),
		}
	}
	data := map[string]any{"record_id": md5 + "." + strconv.FormatInt(event.RecordRef.SourceTime, 10), "time": event.RecordRef.SourceTime, "dimensions": event.RecordRef.Dimensions, "dimension_fields": dimensionFields, "value": value, "values": observed}
	if !noData {
		// The time the point was processed, which the backend's access stamps
		// on every record it reads (records.py:244) and the alert builder
		// decides expiry from (event.py:394-415); without it the data time
		// stands in, and an anomaly whose data is more than a minute older than
		// an alert's end is dropped as expired. Here it is the conversion's,
		// trigger_time's own value, in whole seconds where the backend's is
		// fractional. A no-data record is built by the backend itself, never
		// read by access, and carries none (nodata.py:253-261).
		data["access_time"] = now
	}
	originAlarm := map[string]any{"trigger_time": now, "data": data, "trigger": map[string]any{"level": level, "anomaly_ids": anomalyIDs}, "anomaly": map[string]any{level: map[string]any{"anomaly_id": anomalyID(event.RecordRef.SourceTime), "anomaly_message": description}}, "dimension_translation": map[string]any{}, "strategy_snapshot_key": frozen.snapshot, "alarmd_event_id": event.EventID}
	if len(event.DetectionSnapshot) > 0 {
		// A strategy with named outputs: its outputs where the platform puts
		// them, on the record's data (records.py, ref_values), and the whole
		// snapshot beside the origin alarm. Every other event's payload is
		// what it was.
		var snapshot struct {
			RefValues json.RawMessage `json:"ref_values"`
		}
		if err := json.Unmarshal(event.DetectionSnapshot, &snapshot); err != nil {
			return Event{}, fmt.Errorf("alarmd legacyoutput: decode detection snapshot: %w", err)
		}
		if len(snapshot.RefValues) > 0 {
			data["ref_values"] = snapshot.RefValues
		}
		originAlarm["detection_snapshot"] = event.DetectionSnapshot
	}
	payload := map[string]any{
		"event_id": anomalyID(event.RecordRef.SourceTime), "plugin_id": pluginID, "strategy_id": s.ID, "alert_name": name, "description": description, "severity": event.PrimaryLevelID, "tags": tags, "target_type": projection.Type, "target": projection.Target, "status": status, "metric": frozen.metrics, "category": s.Scenario, "data_type": s.Items[0].Queries[0].DataType, "dedupe_keys": dedupeKeys, "time": event.RecordRef.SourceTime, "anomaly_time": anomalyTime, "bk_ingest_time": now, "bk_clean_time": now, "bk_biz_id": s.BusinessID, "bk_tenant_id": event.TenantID,
		"extra_info": map[string]any{"additional_dimensions": additional, "origin_alarm": originAlarm},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return Event{}, err
	}
	return Event{EventID: event.EventID, Payload: raw, DedupeMD5: dedupe}, nil
}

// noDataMessage is the alert text for a group that has stopped reporting.
//
// The wording is the backend's, so the two protocols say the same thing about
// the same silence. What is deliberately not said is the backend's second
// clause, "and the data is N periods late": there it is derived from the last
// data point's own timestamp against the round that noticed, and here a Slot is
// evaluated only after its readiness, so a point that arrived inside that
// window is not late. The wait alarmd already did is exactly the lateness the
// backend would be reporting, and printing it would name a condition this
// system does not have.
func noDataMessage(language i18n.Language, itemName string, periods json.RawMessage) string {
	count := int64(1)
	if len(periods) != 0 {
		if parsed, err := strconv.ParseInt(string(periods), 10, 64); err == nil && parsed > 0 {
			count = parsed
		}
	}
	return i18n.NoDataDescription(language, itemName, count)
}

// noDataDimensionFields is a no-data point's field list: every key its
// record carries, the tag included, sorted as the backend sorts it. See
// convertEvent for why the item's own identity fields are not used.
func noDataDimensionFields(dimensions map[string]json.RawMessage) []string {
	fields := make([]string, 0, len(dimensions))
	for field := range dimensions {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	return fields
}

// NoDataDedupeMD5 is the key a no-data event's message is written under,
// the md5 Python's alert builder files the alert by: computed the way
// convertEvent computes it, from the record alone, so a reader of what was
// sent can name the alert without the frozen strategy in hand.
func NoDataDedupeMD5(event *contract.TriggerEventV1) (string, error) {
	return contract.MonitorDedupeMD5(event.PlanRef.StrategyID, event.BusinessID, event.RecordRef.Dimensions,
		contract.MonitorOutputIdentity{DimensionFields: noDataDimensionFields(event.RecordRef.Dimensions)})
}
