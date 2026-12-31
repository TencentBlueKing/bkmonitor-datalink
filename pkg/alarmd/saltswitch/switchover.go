// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package saltswitch skips a polled round whose input reads across a salt switchover of a table it reads (alarmd 016
// section 5.7): when salt is turned on, off or rekeyed for a table, VM holds each series under its old labels and its
// new ones at once for as long as a query's window, and an aggregate over both reads high or low. A round whose read
// reaches into that is not judged; it completes as its input unavailable, its state kept.
package saltswitch

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// Suffix names the strategy cache hash of the tables' salt switchovers: <prefix>.salt_switchovers, its fields
// <tenant>|<result table>, written by the strategy cache's publisher from the switchovers metadata records of each table.
const Suffix = ".salt_switchovers"

const (
	schemaField = "__schema__"
	schema      = "1"
	// reservedPrefix begins the fields the publisher reserves beside the tables' records. alarmd reads __schema__,
	// __acks__ and __data_labels__ of them and leaves the others unread: none is a table's record, read or refused as
	// one.
	reservedPrefix = "__"
	// dataLabelsField lists the data labels the publisher resolved, <tenant>|<data label> lower case, a JSON array:
	// each has a field of its own, the union of the switchovers of the tables it resolves to, where any has one, and
	// none where none has. A label it does not list is not resolved.
	dataLabelsField = "__data_labels__"
	// dataLabelsRefusedField lists the names the publisher could not resolve as data labels, <tenant>|<name> lower
	// case, a JSON array, where any: two spellings that differ only in case, a dotless label named like a dotless table,
	// a first segment empty. The query service reads a dotted name as the label's tables and the table its first two
	// segments name, and the publisher writes a dotted label it resolves under that same field, the union of both; a
	// dotted name it lists here is a label it could not resolve, held to its tenant - not a table with no switchover.
	dataLabelsRefusedField = "__data_labels_refused__"
	// acksField is "1" where metadata waits for the Leader's confirmation before it turns a table's salt off or
	// changes its key (006 design 7.2 item 3): only then may a group be split by salt.
	acksField = "__acks__"
	// vmLookbackSeconds is how far before a query's window VM may still read a series' last sample, its default
	// lookback, which a series no longer written stays visible for: the reach of a query whose own cannot be read
	// (controlplane.PromQLRead, QueryClauseReads).
	vmLookbackSeconds = 300
)

// The kinds of switchover, the closed set an entry's kind is read from: salt turned on, off, or its key changed.
const (
	KindEnable  = "enable"
	KindDisable = "disable"
	KindRekey   = "rekey"
)

// What a read of the hash came to (ReadResults): ok; absent, no hash - every deployment without salt, as normal as ok;
// schema_unsupported, a hash of another schema, the copy held kept; failed, the read failed, the copy held kept. And
// record_malformed: a table's record, or an entry of it, refused by name, said with its table.
const (
	ReadOK                = "ok"
	ReadAbsent            = "absent"
	ReadSchemaUnsupported = "schema_unsupported"
	ReadFailed            = "failed"
	RecordMalformed       = "record_malformed"
)

// ReadResults is the closed set of what a read of the hash came to.
func ReadResults() []string {
	return []string{ReadOK, ReadAbsent, ReadSchemaUnsupported, ReadFailed, RecordMalformed}
}

// How a due Plan's round was decided against the switchovers held (RoundResults): skipped, an input of it reads across
// a switchover of a table it reads; skipped_tenant, a Plan an input of which reads tables not all known - a PromQL
// selector or a query clause naming a data label - skipped for a switchover of its tenant's; unresolved, a Plan whose
// read is not all known - such tables, whose tenant has switchovers, or a PromQL expression whose reach cannot be read,
// whose tables have - that reads across none of them as far as it is known, judged. A Plan nothing is held against is
// not counted.
const (
	RoundSkipped       = "skipped"
	RoundSkippedTenant = "skipped_tenant"
	RoundUnresolved    = "unresolved"
)

// RoundResults is the closed set of how a round was decided against the switchovers.
func RoundResults() []string {
	return []string{RoundSkipped, RoundSkippedTenant, RoundUnresolved}
}

// Window is one switchover of a table, from From to To, in seconds; To is zero while it is still switching, and the
// window reaches every time after From until it is written.
type Window struct {
	Kind    string
	From    int64
	To      int64
	Applied bool
}

// Covers says the window and [start, end] share a second.
func (window Window) Covers(start, end int64) bool {
	return window.covers(start, end)
}

// covers says the window and [start, end] share a second.
func (window Window) covers(start, end int64) bool {
	to := window.To
	if to == 0 {
		to = math.MaxInt64
	}
	return start <= to && end >= window.From
}

type entry struct {
	Kind    string `json:"kind"`
	From    int64  `json:"from"`
	To      *int64 `json:"to"`
	Applied bool   `json:"applied"`
}

// parseRecord reads a table's record, the JSON list of its switchovers: the windows read, how many entries were
// refused, and whether it was a list at all. An entry whose kind is not one of the three, whose from is not positive,
// or whose to is before its from is refused by name and the rest kept; a value that is no list is refused whole.
func parseRecord(value string) ([]Window, int, bool) {
	var entries []json.RawMessage
	if err := json.Unmarshal([]byte(value), &entries); err != nil || entries == nil {
		return nil, 0, false
	}
	windows := make([]Window, 0, len(entries))
	refused := 0
	for _, raw := range entries {
		var read entry
		if err := json.Unmarshal(raw, &read); err != nil || read.From <= 0 ||
			(read.Kind != KindEnable && read.Kind != KindDisable && read.Kind != KindRekey) ||
			(read.To != nil && *read.To < read.From) {
			refused++
			continue
		}
		window := Window{Kind: read.Kind, From: read.From, Applied: read.Applied}
		if read.To != nil {
			window.To = *read.To
		}
		windows = append(windows, window)
	}
	return windows, refused, true
}

// HashReader reads a hash whole.
type HashReader interface {
	HGetAll(ctx context.Context, key string) *redis.StringStringMapCmd
}

// Reader holds the hash as last read, reading it again at most once an interval. A switchover's from is written a
// publishing round before its table's salt changes, so a copy that old still has it before any round reads across it.
type Reader struct {
	client   HashReader
	key      string
	interval time.Duration
	now      func() time.Time
	observe  func(result, table string)

	mu     sync.Mutex
	read   bool
	readAt time.Time
	tables map[string][]Window
	acks   bool
	// labels are the data labels the hash last read lists, nil where it lists none - a publisher that resolves none,
	// or a list that does not read.
	labels map[string]bool
	// refused are the names the hash lists as data labels not resolved (dataLabelsRefusedField), as the last read that
	// read the list found them, nil where it lists none.
	refused map[string]bool
	// malformed are the fields the read that made the copy refused (record_malformed), in order; copyAt when that
	// read was, and lastRead what the latest read came to (ReadResults).
	malformed []string
	copyAt    time.Time
	lastRead  string
}

// NewReader is a Reader of <prefix>.salt_switchovers; observe hears what each read came to, and each table's record
// refused, by its field.
func NewReader(client HashReader, prefix string, interval time.Duration, now func() time.Time,
	observe func(result, table string),
) *Reader {
	return &Reader{client: client, key: prefix + Suffix, interval: interval, now: now, observe: observe}
}

// Acks is whether metadata waits for the Leader's confirmation before it turns salt off or changes its key, as the
// hash last read says (__acks__); false for a hash absent or not yet read, kept as it was for one that failed to read.
// Read again where the copy is older than the interval.
func (reader *Reader) Acks(ctx context.Context) bool {
	reader.Windows(ctx)
	reader.mu.Lock()
	defer reader.mu.Unlock()
	return reader.acks
}

// Windows is the switchovers held, by <tenant>|<table>, read again where the copy is older than the interval.
func (reader *Reader) Windows(ctx context.Context) map[string][]Window {
	reader.mu.Lock()
	defer reader.mu.Unlock()
	now := reader.now()
	if reader.read && now.Sub(reader.readAt) < reader.interval {
		return reader.tables
	}
	reader.read, reader.readAt = true, now
	reader.refresh(ctx)
	return reader.tables
}

func (reader *Reader) refresh(ctx context.Context) {
	values, err := reader.client.HGetAll(ctx, reader.key).Result()
	switch {
	case err != nil:
		reader.heard(ReadFailed, "")
		reader.lastRead = ReadFailed
		return
	case len(values) == 0:
		reader.heard(ReadAbsent, "")
		reader.tables, reader.acks, reader.labels, reader.refused, reader.malformed = nil, false, nil, nil, nil
		reader.copyAt, reader.lastRead = reader.readAt, ReadAbsent
		return
	case values[schemaField] != schema:
		reader.heard(ReadSchemaUnsupported, "")
		reader.lastRead = ReadSchemaUnsupported
		return
	}
	reader.acks = values[acksField] == "1"
	reader.labels = nil
	var malformed []string
	refuse := func(field string) {
		malformed = append(malformed, field)
		reader.heard(RecordMalformed, field)
	}
	if listed, found := values[dataLabelsField]; found {
		var labels []string
		if err := json.Unmarshal([]byte(listed), &labels); err != nil {
			refuse(dataLabelsField)
		} else {
			reader.labels = make(map[string]bool, len(labels))
			for _, label := range labels {
				reader.labels[label] = true
			}
		}
	}
	// The refused list is replaced by each read that has it and dropped by one without it (a publisher refusing none);
	// one that does not read keeps the list held, as a table's record does: a name refused is not let through for it.
	if listed, found := values[dataLabelsRefusedField]; !found {
		reader.refused = nil
	} else {
		var names []string
		if err := json.Unmarshal([]byte(listed), &names); err != nil {
			refuse(dataLabelsRefusedField)
		} else {
			reader.refused = make(map[string]bool, len(names))
			for _, name := range names {
				reader.refused[name] = true
			}
		}
	}
	tables := make(map[string][]Window, len(values))
	for field, value := range values {
		if strings.HasPrefix(field, reservedPrefix) {
			continue
		}
		tenant, table, named := strings.Cut(field, "|")
		if !named || tenant == "" || table == "" {
			refuse(field)
			continue
		}
		field = tenant + "|" + strings.ToLower(table)
		windows, refused, whole := parseRecord(value)
		if !whole {
			// Not read at all: the copy held of it, as a hash that does not read keeps the one held; none held, the
			// table has no switchover this process knows of, and the refusal says so.
			refuse(field)
			if held, kept := reader.tables[field]; kept {
				tables[field] = held
			}
			continue
		}
		if refused > 0 {
			refuse(field)
		}
		if len(windows) > 0 {
			tables[field] = windows
		}
	}
	reader.heard(ReadOK, "")
	sort.Strings(malformed)
	reader.tables, reader.malformed = tables, malformed
	reader.copyAt, reader.lastRead = reader.readAt, ReadOK
}

func (reader *Reader) heard(result, table string) {
	if reader.observe != nil {
		reader.observe(result, table)
	}
}

// OpenLongAfter is how long a table's switchover may stay open - its to not written - before the fleet names it (016
// section 5.7): a polled Plan reading the table is skipped every round while it is, its alerts silent, so a publisher
// that never writes the to is told from a table still switching.
const OpenLongAfter = time.Hour

// Open is a table's switchover held open: the table, by <tenant>|<table>, its kind and its from, in seconds.
type Open struct {
	Table string
	Kind  string
	From  int64
}

// Health is what the copy held says that the fleet names: each table whose switchover has been open for longer than
// OpenLongAfter, and each field the read that made the copy refused (record_malformed), both in order.
type Health struct {
	OpenLong  []Open
	Malformed []string
	// ReadAt is when the read that made the copy was, zero before any; LastRead what the latest read came to
	// (ReadResults), empty before any. A read failed, or of another schema, keeps the copy: ReadAt says how old it is.
	ReadAt   time.Time
	LastRead string
}

// Health is the copy held as the fleet names it at now, read again where it is older than the interval. A table with
// more than one switchover open is named by its earliest.
func (reader *Reader) Health(ctx context.Context, now time.Time) Health {
	windows := reader.Windows(ctx)
	reader.mu.Lock()
	defer reader.mu.Unlock()
	health := Health{Malformed: slices.Clone(reader.malformed), ReadAt: reader.copyAt, LastRead: reader.lastRead}
	before := now.Add(-OpenLongAfter).Unix()
	for table, list := range windows {
		open, found := Open{}, false
		for _, window := range list {
			if window.To == 0 && window.From < before && (!found || window.From < open.From) {
				open, found = Open{Table: table, Kind: window.Kind, From: window.From}, true
			}
		}
		if found {
			health.OpenLong = append(health.OpenLong, open)
		}
	}
	sort.Slice(health.OpenLong, func(i, j int) bool { return health.OpenLong[i].Table < health.OpenLong[j].Table })
	return health
}

// held is the switchovers held, by <tenant>|<table> (Windows), the data labels the hash lists, and the names it lists
// as data labels not resolved.
func (reader *Reader) held(ctx context.Context) (map[string][]Window, map[string]bool, map[string]bool) {
	windows := reader.Windows(ctx)
	reader.mu.Lock()
	defer reader.mu.Unlock()
	return windows, reader.labels, reader.refused
}

// Skips decides which due Plans of a Slot are not read this round for a salt switchover (access.PlanSkips).
type Skips struct {
	Reader *Reader
	// Observe hears how each due Plan's round was decided (RoundResults), where anything was held against it.
	Observe func(result string)
	// Skipped hears each due Plan's round skipped, with what skipped it.
	Skipped func(Skip)
}

// Skip is a due Plan's round skipped for a switchover, as a line names it: the Plan and the round, how it was skipped
// (RoundSkipped or RoundSkippedTenant), the table whose switchover its read crosses, <tenant>|<table> - one of its
// tenant's where its tables are not all known - that switchover, and the seconds the read spans.
type Skip struct {
	Plan               execution.PlanIdentity
	EvaluationTime     execution.EvaluationTime
	Result             string
	Table              string
	Switchover         Window
	ReadStart, ReadEnd int64
}

var _ access.PlanSkips = (*Skips)(nil)

// PlanSkips is the due Plans an input of which reads across a switchover of a table it reads, each to complete
// SALT_SWITCHOVER. An input reads over its provider window - the Slot's own, or a period before it, or a day or a week
// before it for a history its algorithm compares with, so a switchover is read across again that far after it - and
// back from it as far as its query reaches (readSpans). A Plan's tables are those its inputs' queries read, a data label
// the hash lists for its tenant read as its own field, the union of its tables' switchovers (016 section 5.7); where an
// input reads tables not all known - a PromQL selector or a query clause naming a data label not listed, or a name that
// says no table - the Plan is held to every switchover of its tenant. Only a counted decision, an attempt's own, is
// heard (Observe) and said on a line (Skipped).
func (skips *Skips) PlanSkips(ctx context.Context, evaluationTime execution.EvaluationTime, frozen access.FrozenPlan,
	count bool,
) map[execution.PlanIdentity]execution.ReasonCode {
	if skips == nil || skips.Reader == nil {
		return nil
	}
	held, labels, refused := skips.Reader.held(ctx)
	if len(held) == 0 {
		return nil
	}
	// Each tenant's tables, in order, so a Plan held to its tenant is said skipped for the same table each round.
	byTenant := map[string][]string{}
	for field := range held {
		tenant, _, _ := strings.Cut(field, "|")
		byTenant[tenant] = append(byTenant[tenant], field)
	}
	for _, fields := range byTenant {
		sort.Strings(fields)
	}
	decided := map[execution.PlanIdentity]decision{}
	for _, requirement := range frozen.Requirements {
		facts := frozen.QueryFacts[requirement.LogicalQueryRef]
		read := requirement.ProviderWindow(evaluationTime)
		spans, reachKnown := readSpans(facts, read.Start, read.End)
		for _, consumer := range requirement.Consumers {
			plan := consumer.Consumer.Plan
			if result := decided[plan].result; result == RoundSkipped || result == RoundSkippedTenant {
				continue
			}
			if decided1 := decide(resolve(spans, labels, refused, plan.TenantID), reachKnown, held, byTenant[plan.TenantID],
				plan.TenantID); decided1.result != "" {
				decided[plan] = decided1
			}
		}
	}
	var skipped map[execution.PlanIdentity]execution.ReasonCode
	for plan, decided1 := range decided {
		if count && skips.Observe != nil {
			skips.Observe(decided1.result)
		}
		if decided1.result == RoundUnresolved {
			continue
		}
		if skipped == nil {
			skipped = map[execution.PlanIdentity]execution.ReasonCode{}
		}
		skipped[plan] = execution.ReasonCode(contract.ReasonSaltSwitchover)
		if count && skips.Skipped != nil {
			skips.Skipped(Skip{Plan: plan, EvaluationTime: evaluationTime, Result: decided1.result, Table: decided1.table,
				Switchover: decided1.switchover, ReadStart: decided1.read.start, ReadEnd: decided1.read.end})
		}
	}
	return skipped
}

// decision is how an input's read was decided (RoundResults) and, for one skipped, what skipped it: the table whose
// switchover it crosses, <tenant>|<table>, that switchover, and the span that crosses it.
type decision struct {
	result     string
	table      string
	switchover Window
	read       span
}

// span is a table an input reads and the seconds it reads it over, [start, end]; a table empty is tables not all
// known, the input held to every switchover of its tenant over those seconds. label is the data label a span of tables
// not known names, where it names one.
type span struct {
	table      string
	label      string
	start, end int64
}

// resolve is spans with each naming a data label the publisher lists for tenant read as the label's field, which
// holds the switchovers of the tables it resolves to, and each naming a table the publisher refuses as a data label
// (dataLabelsRefusedField) read as tables not known, held to every switchover of its tenant.
func resolve(spans []span, labels, refused map[string]bool, tenant string) []span {
	var resolved []span
	for index, read := range spans {
		switch {
		case read.table == "" && read.label != "" && labels[tenant+"|"+read.label]:
			if resolved == nil {
				resolved = slices.Clone(spans)
			}
			resolved[index].table = read.label
		case read.table != "" && refused[tenant+"|"+read.table]:
			if resolved == nil {
				resolved = slices.Clone(spans)
			}
			resolved[index].table, resolved[index].label = "", read.table
		}
	}
	if resolved == nil {
		return spans
	}
	return resolved
}

// readSpans is what an input reads where its provider window is [start, end], and whether how far back it reads is
// known. A structured query reads each clause's table over the seconds that clause reaches (controlplane
// QueryClauseReads) - its selector window, or VM's lookback where that is longer, moved by its offset; a PromQL
// expression each selector's table over the seconds that selector reaches (controlplane.PromQLRead) - its range, or
// VM's lookback, moved by its offsets and the subqueries around it. A query whose reach cannot be read is read over
// the window and VM's lookback, and its reach is not known.
func readSpans(facts execution.QueryPlanFacts, start, end int64) ([]span, bool) {
	if facts.PromQL != nil {
		if reads, ok := controlplane.PromQLReads(facts.PromQL.Expression); ok {
			spans := make([]span, 0, len(reads))
			for _, read := range reads {
				from, to := read.Interval(start, end)
				spans = append(spans, span{table: read.Table, label: read.DataLabel, start: from, end: to})
			}
			return spans, true
		}
		tables, known := controlplane.PromQLTables(facts.PromQL.Expression)
		return tableSpans(tables, known, start-vmLookbackSeconds, end), false
	}
	if reads, ok := controlplane.QueryClauseReads(facts.QueryList); ok {
		spans := make([]span, 0, len(reads))
		for _, read := range reads {
			from, to := read.Interval(start, end)
			spans = append(spans, span{table: read.Table, label: read.DataLabel, start: from, end: to})
		}
		return spans, true
	}
	tables, known := tablesOf(facts)
	return tableSpans(tables, known, start-vmLookbackSeconds, end), false
}

func tableSpans(tables []string, known bool, start, end int64) []span {
	if !known {
		return []span{{start: start, end: end}}
	}
	spans := make([]span, 0, len(tables))
	for _, table := range tables {
		spans = append(spans, span{table: table, start: start, end: end})
	}
	return spans
}

// decide is how one input's read is decided against the switchovers held (RoundResults): skipped where a span of a
// table it names reads across one of that table's; skipped_tenant where a span of tables not known reads across one of
// its tenant's tables'; unresolved where it is held to switchovers - its tenant's for tables not known, its tables'
// where how far back it reads is not known - and reads across none; nothing where nothing is held against it.
func decide(spans []span, reachKnown bool, held map[string][]Window, tenantTables []string, tenant string) decision {
	unresolved := false
	for _, span := range spans {
		if span.table == "" {
			continue
		}
		field := tenant + "|" + span.table
		if switchover, crossed := readAcross(held[field], span.start, span.end); crossed {
			return decision{result: RoundSkipped, table: field, switchover: switchover, read: span}
		}
		unresolved = unresolved || !reachKnown && len(held[field]) > 0
	}
	for _, span := range spans {
		if span.table != "" || len(tenantTables) == 0 {
			continue
		}
		for _, field := range tenantTables {
			if switchover, crossed := readAcross(held[field], span.start, span.end); crossed {
				return decision{result: RoundSkippedTenant, table: field, switchover: switchover, read: span}
			}
		}
		unresolved = true
	}
	if unresolved {
		return decision{result: RoundUnresolved}
	}
	return decision{}
}

// tablesOf is the result tables a structured query's clauses read, and whether those are all it reads: none naming a
// data label, a table id without its database.
func tablesOf(facts execution.QueryPlanFacts) ([]string, bool) {
	var tables []string
	for _, clause := range facts.QueryList {
		if clause.TableID == "" {
			continue
		}
		if !strings.Contains(clause.TableID, ".") {
			return nil, false
		}
		tables = append(tables, strings.ToLower(clause.TableID))
	}
	return tables, true
}

// readAcross is the first of a table's switchovers a read over [start, end] crosses.
func readAcross(windows []Window, start, end int64) (Window, bool) {
	for _, window := range windows {
		if window.covers(start, end) {
			return window, true
		}
	}
	return Window{}, false
}
