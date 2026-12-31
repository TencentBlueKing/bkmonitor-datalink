// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const legacyUQNormalizationVersion = "uq-threshold-normalization-v1"

var timeShiftPattern = regexp.MustCompile(`^([+-]?)([0-9]*\.?[0-9]+)([smhdw])$`)

// QueryPlanCompileError retains the stable control-plane disposition without
// exposing the Legacy DTO to downstream packages.
type QueryPlanCompileError struct {
	Disposition Disposition
	Reason      string
	Err         error
	// FieldPath is where in the item the refusal happened, relative to the
	// item ("query_configs[1]"), when the refusal is about one field. The
	// catalog prefixes the item's own path. Empty when it is not about one.
	FieldPath string
}

func (failure *QueryPlanCompileError) Error() string {
	if failure == nil {
		return "alarmd controlplane: query plan compilation failed"
	}
	if failure.Err != nil {
		return fmt.Sprintf("alarmd controlplane: %s: %v", failure.Reason, failure.Err)
	}
	return "alarmd controlplane: " + failure.Reason
}

func (failure *QueryPlanCompileError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.Err
}

type LegacyPrimaryQueryCompiler struct {
	providerRoute execution.ProviderRouteRef
	timezone      string
	runtimeFacts  LegacyQueryRuntimeFacts
	identity      string
}

type LegacyRuntimeFilterFact struct {
	FieldName string
	Values    []string
}

// LegacyQueryRuntimeFacts freezes the effective Python settings which are not
// present in a cached strategy document. A nil slice or pointer means that the
// fact was not observed; an explicitly empty slice is a valid observed value.
type LegacyQueryRuntimeFacts struct {
	AccessBKData          *bool
	BKDataCMDBLevelTables []string
	SystemDiskFilter      LegacyRuntimeFilterFact
	SystemNetworkFilter   LegacyRuntimeFilterFact
}

func NewLegacyPrimaryQueryCompiler(providerRoute execution.ProviderRouteRef, timezone string, runtimeFacts LegacyQueryRuntimeFacts) (*LegacyPrimaryQueryCompiler, error) {
	if providerRoute == "" || timezone == "" {
		return nil, errors.New("alarmd controlplane: provider route and timezone are required")
	}
	runtimeFacts.BKDataCMDBLevelTables = cloneStringsPreservingNil(runtimeFacts.BKDataCMDBLevelTables)
	runtimeFacts.SystemDiskFilter.Values = cloneStringsPreservingNil(runtimeFacts.SystemDiskFilter.Values)
	runtimeFacts.SystemNetworkFilter.Values = cloneStringsPreservingNil(runtimeFacts.SystemNetworkFilter.Values)
	if runtimeFacts.AccessBKData != nil {
		accessBKData := *runtimeFacts.AccessBKData
		runtimeFacts.AccessBKData = &accessBKData
	}
	identity, err := contract.DeriveCanonicalDigestV2(legacyCompilerClosureDomain, legacyCompilerClosure{
		ProviderRoute: providerRoute, Timezone: timezone, RuntimeFacts: runtimeFacts,
	})
	if err != nil {
		return nil, err
	}
	return &LegacyPrimaryQueryCompiler{providerRoute: providerRoute, timezone: timezone, runtimeFacts: runtimeFacts, identity: identity}, nil
}

// legacyCompilerClosureDomain names the digest of everything a legacy
// compiler closes over besides the strategy document and the wire protocol.
// The digest lives in one process's CandidateCache and nowhere else: it is
// never persisted and nothing compares it across processes or builds, so
// changing what it covers costs one full compile round, not a migration.
const legacyCompilerClosureDomain = "alarmd-legacy-compiler-closure-v1"

type legacyCompilerClosure struct {
	ProviderRoute execution.ProviderRouteRef
	Timezone      string
	RuntimeFacts  LegacyQueryRuntimeFacts
}

// Identity is the digest of what this compiler closes over. Two compilers
// with the same identity produce the same plan from the same document
// under the same protocol, which is what lets a round reuse what an
// earlier round compiled.
func (compiler *LegacyPrimaryQueryCompiler) Identity() string {
	if compiler == nil {
		return ""
	}
	return compiler.identity
}

// SettingsBoundLegacyCompiler is the legacy compiler over runtime facts that
// can change while the process runs: the platform's settings, which the
// deployment used to state and the platform now publishes. A round takes one
// compiler frozen over the facts as they are when the round opens, so every
// strategy in a Catalog is compiled by the same facts; a change of facts
// between rounds is a change of the compiler's identity, which empties the
// candidate cache and recompiles every strategy under the new facts.
//
// Outside a round it compiles nothing: a caller that wants a plan takes the
// round's compiler from CompilerForRound, so a plan can never be compiled by
// facts that no round froze.
type SettingsBoundLegacyCompiler struct {
	providerRoute execution.ProviderRouteRef
	timezone      string
	facts         func() LegacyQueryRuntimeFacts
}

func NewSettingsBoundLegacyCompiler(providerRoute execution.ProviderRouteRef, timezone string, facts func() LegacyQueryRuntimeFacts) (*SettingsBoundLegacyCompiler, error) {
	if facts == nil {
		return nil, errors.New("alarmd controlplane: a settings-bound compiler needs its facts source")
	}
	// The first round's compiler is built here as well, so a provider route
	// or timezone the constructor refuses is refused at assembly rather than
	// on the first refresh.
	if _, err := NewLegacyPrimaryQueryCompiler(providerRoute, timezone, facts()); err != nil {
		return nil, err
	}
	return &SettingsBoundLegacyCompiler{providerRoute: providerRoute, timezone: timezone, facts: facts}, nil
}

// CompilerForRound freezes the facts as they are now into one compiler and
// reports its identity.
func (bound *SettingsBoundLegacyCompiler) CompilerForRound() (PrimaryQueryCompiler, string, error) {
	if bound == nil || bound.facts == nil {
		return nil, "", errors.New("alarmd controlplane: settings-bound compiler is not assembled")
	}
	compiler, err := NewLegacyPrimaryQueryCompiler(bound.providerRoute, bound.timezone, bound.facts())
	if err != nil {
		return nil, "", err
	}
	return compiler, compiler.Identity(), nil
}

var errCompileOutsideRound = errors.New("alarmd controlplane: a settings-bound compiler compiles only inside a round; take the round's compiler from CompilerForRound")

func (*SettingsBoundLegacyCompiler) CompilePrimaryQuery(context.Context, PrimaryQuerySource) (execution.QueryPlanFacts, error) {
	return execution.QueryPlanFacts{}, errCompileOutsideRound
}

func cloneStringsPreservingNil(values []string) []string {
	if values == nil {
		return nil
	}
	return append([]string{}, values...)
}

type legacyQueryConfig struct {
	// appliedFallbacks collects the agg_method fallbacks compiling this config
	// ran, for the compile that decoded it; nil writes none.
	appliedFallbacks *[]aggMethodFallback `json:"-"`
	AlertName        string               `json:"alert_name"`
	IndexSetID       json.RawMessage      `json:"index_set_id"`
	PromQL           string               `json:"promql"`
	CustomEventName  string               `json:"custom_event_name"`
	DataSourceLabel  string               `json:"data_source_label"`
	DataTypeLabel    string               `json:"data_type_label"`
	MetricID         string               `json:"metric_id"`
	MetricField      string               `json:"metric_field"`
	Alias            string               `json:"alias"`
	// ExpressionMode is "promql" on each query of a multi-PromQL expression
	// (multiPromQLExpression), absent on every other query.
	ExpressionMode string            `json:"expression_mode"`
	Values         []string          `json:"values"`
	AggDimensions  []string          `json:"agg_dimension"`
	AggMethod      string            `json:"agg_method"`
	AggConditions  []legacyCondition `json:"agg_condition"`
	AggInterval    int64             `json:"agg_interval"`
	ResultTableID  string            `json:"result_table_id"`
	TimeField      string            `json:"time_field"`
	QueryString    string            `json:"query_string"`
	Functions      []legacyFunction  `json:"functions"`
	DataLabel      string            `json:"data_label"`
	FilterDict     json.RawMessage   `json:"filter_dict"`
}

type legacyCondition struct {
	Connector string          `json:"condition"`
	Key       string          `json:"key"`
	Method    string          `json:"method"`
	Value     json.RawMessage `json:"value"`
}

type legacyFunction struct {
	ID     string                `json:"id"`
	Params []legacyFunctionParam `json:"params"`
}

type legacyFunctionParam struct {
	ID    string          `json:"id"`
	Value json.RawMessage `json:"value"`
}

type legacyMetric struct {
	Field  string
	Method string
	Alias  string
}

func (compiler *LegacyPrimaryQueryCompiler) CompilePrimaryQuery(_ context.Context, source PrimaryQuerySource) (execution.QueryPlanFacts, error) {
	facts, _, err := compiler.compilePrimaryQueryNoted(source)
	return facts, err
}

// aggMethodNotingCompiler is a compiler that says which agg_method fallbacks
// the query it compiled ran (aggMethodFallbackOf). The catalog notes the Plan
// from this, not from the document, so a note is never written for a
// fallback the compile did not take - a PromQL config's leftover agg_method,
// which the PromQL path never reads, among them.
type aggMethodNotingCompiler interface {
	compilePrimaryQueryNoted(PrimaryQuerySource) (execution.QueryPlanFacts, []aggMethodFallback, error)
}

func (compiler *LegacyPrimaryQueryCompiler) compilePrimaryQueryNoted(source PrimaryQuerySource) (execution.QueryPlanFacts, []aggMethodFallback, error) {
	var configs []legacyQueryConfig
	var applied []aggMethodFallback
	facts, err := compiler.compilePrimaryQueryConfigs(source, &configs, &applied)
	if err != nil {
		return execution.QueryPlanFacts{}, nil, err
	}
	outputs, err := namedOutputsOf(source.QueryOutputConfig, configs, facts)
	if err != nil {
		return execution.QueryPlanFacts{}, nil, err
	}
	if outputs == nil {
		return facts, applied, nil
	}
	facts.NamedOutputs, facts.QueryRevision = outputs, ""
	facts, err = execution.BuildQueryPlanFacts(facts)
	return facts, applied, err
}

// compilePrimaryQueryConfigs is the item's query without its named outputs;
// decoded is set to the query configs it read, and applied collects the
// agg_method fallbacks the compile ran.
func (compiler *LegacyPrimaryQueryCompiler) compilePrimaryQueryConfigs(source PrimaryQuerySource, decoded *[]legacyQueryConfig, applied *[]aggMethodFallback) (execution.QueryPlanFacts, error) {
	if compiler == nil || compiler.providerRoute == "" || compiler.timezone == "" {
		return execution.QueryPlanFacts{}, queryConfigRejected("QUERY_COMPILER_UNINITIALIZED", nil)
	}
	if err := source.Identity.validate(); err != nil || source.StrategyID == "" || source.ItemID == "" || source.QueryMD5 == "" || len(source.QueryConfigs) == 0 {
		return execution.QueryPlanFacts{}, queryConfigRejected("QUERY_SOURCE_INCOMPLETE", err)
	}
	configs := make([]legacyQueryConfig, 0, len(source.QueryConfigs))
	for index, raw := range source.QueryConfigs {
		config, err := decodeLegacyQueryConfig(raw)
		if err != nil {
			// Which config and what was wrong with it travel with the word:
			// a strategy refused as QUERY_CONFIG_INVALID alone left a reader
			// with a document of a few hundred keys and a word.
			return execution.QueryPlanFacts{}, atQueryConfig(queryConfigRejected("QUERY_CONFIG_INVALID", err), index)
		}
		if err := configSourceUnsupported(config); err != nil {
			return execution.QueryPlanFacts{}, atQueryConfig(err, index)
		}
		config.AggDimensions = canonicalDimensionStrings(config.AggDimensions)
		// Python alarm Access does not pass cached query_config.filter_dict to
		// TimeSeriesDataSource.init_by_query_config. Only the runtime filters
		// below participate in the effective UQ request.
		config.appliedFallbacks = applied
		configs = append(configs, config)
	}
	*decoded = configs

	if len(configs) == 1 && configs[0].DataSourceLabel == "prometheus" {
		return compiler.compilePromQL(source, configs[0])
	}
	if multiPromQLExpression(configs) {
		return compiler.compileMultiPromQL(source, configs)
	}
	queryList := make([]execution.QueryClause, 0, len(configs))
	aliases := map[string]string{}
	sourceSemantics := make([]string, 0, len(configs))
	identitySet := make(map[string]struct{})
	stepSeconds := int64(0)
	for _, config := range configs {
		if config.DataSourceLabel == "prometheus" {
			if allPrometheus(configs) {
				// Several PromQL queries without expression_mode: the retired
				// form, read by the platform as independent queries whose
				// records are concatenated and whose expression never runs.
				// Not migrated and not converted - as an expression the
				// ignored expression would start running, and as one "or"
				// query a series of both would lose one side.
				return execution.QueryPlanFacts{}, queryUnsupported("QUERY_PROMQL_FORM_RETIRED", errors.New(
					"several PromQL queries without expression_mode are a retired form; rewrite as one PromQL combining the "+
						"series under one rule, as an expression_mode multi-PromQL expression for a computation across "+
						"queries, or as separate strategies for independent alerting and recovery"))
			}
			return execution.QueryPlanFacts{}, queryUnsupported("QUERY_MIXED_PROMQL_NOT_MIGRATED", nil)
		}
		if config.DataSourceLabel == "bk_data" && len(strings.TrimSpace(source.Expression)) <= 1 {
			return execution.QueryPlanFacts{}, queryUnsupported("QUERY_BK_DATA_LOCAL_TIME_NOT_MIGRATED", nil)
		}
		clauses, err := compiler.compilePollingQueryConfig(config, source.Identity.BusinessID, source.Identity.GlobalBusiness)
		if err != nil {
			return execution.QueryPlanFacts{}, err
		}
		queryList = append(queryList, clauses...)
		sourceSemantics = append(sourceSemantics, config.DataSourceLabel+"/"+config.DataTypeLabel)
		if config.DataSourceLabel == "custom" && config.DataTypeLabel == "event" || config.DataSourceLabel == "bk_monitor" && config.DataTypeLabel == "log" {
			for _, field := range config.AggDimensions {
				if monitorEventField(field) != field {
					aliases[monitorEventField(field)] = field
				}
			}
		}
		for _, dimension := range config.AggDimensions {
			if dimension != "" {
				identitySet[dimension] = struct{}{}
			}
		}
		if config.AggInterval > 0 && (stepSeconds == 0 || config.AggInterval < stepSeconds) {
			stepSeconds = config.AggInterval
		}
	}
	if stepSeconds == 0 {
		stepSeconds = 60
	}
	identityFields := make([]string, 0, len(identitySet))
	for field := range identitySet {
		identityFields = append(identityFields, field)
	}
	sort.Strings(identityFields)
	if source.IdentityFields != nil {
		if !sortedUniqueNonEmpty(source.IdentityFields) {
			return execution.QueryPlanFacts{}, queryConfigRejected("QUERY_IDENTITY_FIELDS_INVALID", nil)
		}
		for _, field := range source.IdentityFields {
			if _, ok := identitySet[field]; !ok {
				return execution.QueryPlanFacts{}, queryConfigRejected("QUERY_IDENTITY_FIELD_NOT_RETURNED", nil)
			}
		}
		identityFields = append([]string{}, source.IdentityFields...)
	}
	metricMerge, err := compileMetricMerge(source.Expression, source.Functions, queryList)
	if err != nil {
		return execution.QueryPlanFacts{}, err
	}
	perLabelSet := len(configs) == 1 && configs[0].AggMethod == "REAL_TIME" && metricQuerySource(configs[0].DataSourceLabel, configs[0].DataTypeLabel) &&
		source.IdentityFields == nil && (len(identityFields) == 0 || realTimeTargetIdentityOnly(identityFields))
	if perLabelSet {
		// Grouped by the target identity alone, it is a series per label set too: its agg_dimension names the target,
		// not the series, and a target's raw series - a disk each - are its series (016 B11).
		identityFields = []string{}
	}
	normalization, err := buildLegacyUQNormalization(identityFields)
	if err != nil {
		return execution.QueryPlanFacts{}, queryConfigRejected("QUERY_NORMALIZATION_INVALID", err)
	}
	if perLabelSet {
		// A REAL_TIME item of no agg_dimension is a series per label set, as the platform's realtime access reads it
		// and as its realtime input is projected: every label is a dimension, but those it leaves out.
		normalization.DatasetContract.DynamicDimensions = true
		normalization.DatasetContract.DynamicDimensionsExclude = append([]string(nil), realTimeDimensionsExcluded...)
	}
	delayUnit := stepSeconds
	sliding := source.DetectStepSeconds > 0
	if sliding {
		delayUnit = queryDelayUnit(source.DetectStepSeconds, stepSeconds)
		// A detection every step reads the aggregation window ending at its
		// own time, which is on no aggregation grid: the query must start
		// its bucket where the request starts, and label it there.
		for index := range queryList {
			offset, forward, err := slidingClauseOffset(queryList[index].Offset, queryList[index].OffsetForward == "true", stepSeconds)
			if err != nil {
				return execution.QueryPlanFacts{}, queryConfigRejected("QUERY_TIME_SHIFT_INVALID", err)
			}
			queryList[index].Offset, queryList[index].OffsetForward = offset, strconv.FormatBool(forward)
		}
	}
	delay, err := pollingQueryDelay(source, configs, delayUnit)
	if err != nil {
		return execution.QueryPlanFacts{}, err
	}
	// A detection more often than the aggregation interval asks for buckets
	// a step apart: each still an aggregation interval wide, and the
	// request range narrowed to the step, so only the newest is read.
	var queryStepMillis int64
	if sliding && source.DetectStepSeconds < stepSeconds {
		queryStepMillis = source.DetectStepSeconds * 1000
	}
	legacyOnly := true
	for _, label := range sourceSemantics {
		if label != omittedSourceSemantics {
			legacyOnly = false
		}
	}
	if legacyOnly {
		sourceSemantics = nil
	} else {
		normalization.DimensionAliases = aliases
		normalization, err = freezePollingNormalization(normalization, sourceSemantics)
		if err != nil {
			return execution.QueryPlanFacts{}, err
		}
	}
	facts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{
		SourceSemantics: sourceSemantics, QueryDelaySeconds: delay,
		Provider:         execution.ProviderUQ,
		ProviderRouteRef: compiler.providerRoute,
		TenantID:         source.Identity.TenantID,
		BusinessID:       source.Identity.BusinessID,
		SpaceScope:       source.Identity.SpaceScope,
		GlobalBusiness:   source.Identity.GlobalBusiness,
		QueryList:        queryList,
		MetricMerge:      metricMerge,
		StepMillis:       stepSeconds * 1000,
		AlignmentMillis:  stepSeconds * 1000,
		DownSampleRange:  execution.DownSampleNone,
		Timezone:         compiler.timezone,
		NotTimeAlign:     sliding,
		Normalization:    normalization,
		QueryStepMillis:  queryStepMillis,
	})
	if err != nil {
		return execution.QueryPlanFacts{}, queryConfigRejected("QUERY_FACTS_INVALID", err)
	}
	return facts, nil
}

func (compiler *LegacyPrimaryQueryCompiler) CompileAlgorithmDependencyQuery(
	ctx context.Context,
	source PrimaryQuerySource,
	expression string,
) (execution.QueryPlanFacts, error) {
	if expression == "" {
		return execution.QueryPlanFacts{}, queryConfigRejected("QUERY_DEPENDENCY_EXPRESSION_INVALID", nil)
	}
	source.Expression = expression
	source.Functions = nil
	return compiler.CompilePrimaryQuery(ctx, source)
}

func sortedUniqueNonEmpty(values []string) bool {
	for index, value := range values {
		if value == "" || (index > 0 && value <= values[index-1]) {
			return false
		}
	}
	return true
}

func decodeLegacyQueryConfig(raw json.RawMessage) (legacyQueryConfig, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var config legacyQueryConfig
	if len(raw) == 0 || string(raw) == "null" {
		return config, errors.New("query config must be an object")
	}
	if err := decoder.Decode(&config); err != nil {
		return config, err
	}
	if config.AggInterval < 0 {
		return config, errors.New("query interval is invalid")
	}
	// A config that carries no agg_interval queries at 60 seconds: every
	// Python data source this compiler stands in for reads it as
	// query_config.get("agg_interval", 60) (bkmonitor/data_source/data_source).
	// Decoded straight into the field it was 0, which the aggregation reads
	// as Python's "1h" for an interval that is present and 0 - an hour's
	// window where Python has a minute's.
	var carried struct {
		AggInterval json.RawMessage `json:"agg_interval"`
	}
	if err := json.Unmarshal(raw, &carried); err != nil {
		return config, err
	}
	if len(carried.AggInterval) == 0 {
		config.AggInterval = pythonDefaultAggInterval
	}
	return config, nil
}

func (compiler *LegacyPrimaryQueryCompiler) compileLegacyQueryConfig(config legacyQueryConfig, dialect conditionDialect) ([]execution.QueryClause, error) {
	dimensions := append([]string{}, config.AggDimensions...)
	conditionsSource := append([]legacyCondition(nil), config.AggConditions...)
	if filter, matched, err := compiler.runtimeFilter(config); err != nil {
		return nil, err
	} else if matched && len(filter.Values) > 0 {
		conditionsSource, err = mergeRuntimeFilterConditions(filter, conditionsSource)
		if err != nil {
			return nil, queryConfigRejected("QUERY_RUNTIME_FILTER_INVALID", err)
		}
	}
	if isCMDBLevelQuery(config) {
		if compiler.runtimeFacts.AccessBKData == nil {
			return nil, querySourceIncomplete("QUERY_ACCESS_BK_DATA_FACT_MISSING", nil)
		}
		if *compiler.runtimeFacts.AccessBKData {
			if compiler.runtimeFacts.BKDataCMDBLevelTables == nil {
				return nil, querySourceIncomplete("QUERY_CMDB_LEVEL_TABLE_FACT_MISSING", nil)
			}
			if containsString(compiler.runtimeFacts.BKDataCMDBLevelTables, config.ResultTableID) {
				return nil, queryUnsupported("QUERY_CMDB_LEVEL_BYPASSES_UQ", nil)
			}
			config.ResultTableID = strings.SplitN(config.ResultTableID, "_cmdb_level", 2)[0]
			config.TimeField = "dtEventTimeStamp"
		}
	}
	conditions, err := compileConditions(conditionsSource, dialect)
	if err != nil {
		return nil, err
	}
	method := config.AggMethod
	if method == "" {
		method = "COUNT"
	}
	if fallback, ok := aggMethodFallbackOf(method); ok && !dialect.logSource {
		// Noted on the Plan under the fallback's reason (aggMethodNotingCompiler).
		method = fallback.method
		if config.appliedFallbacks != nil {
			*config.appliedFallbacks = append(*config.appliedFallbacks, fallback)
		}
	}
	if !knownAggMethod(method, dialect) {
		return nil, queryConfigRejected("QUERY_AGG_METHOD_UNKNOWN", fmt.Errorf("agg_method %q", config.AggMethod))
	}
	metrics := make([]legacyMetric, 0, len(config.Values)+1)
	if config.MetricField != "" {
		alias := config.Alias
		if alias == "" {
			alias = config.MetricField
		}
		metrics = append(metrics, legacyMetric{Field: config.MetricField, Method: method, Alias: alias})
	} else {
		alias := config.Alias
		if alias == "" {
			alias = "alias"
		}
		metrics = append(metrics, legacyMetric{Field: "_index", Method: "COUNT", Alias: alias})
	}
	for _, field := range config.Values {
		if field == "" {
			return nil, queryConfigRejected("QUERY_VALUE_FIELD_INVALID", nil)
		}
		metrics = append(metrics, legacyMetric{Field: field, Method: method, Alias: field})
	}
	queryFunctions := append([]legacyFunction(nil), config.Functions...)
	offset, offsetForward, err := extractTimeShift(&queryFunctions)
	if err != nil {
		return nil, queryConfigRejected("QUERY_TIME_SHIFT_INVALID", err)
	}
	timeField := config.TimeField
	if timeField == "" {
		timeField = "time"
	}
	table := config.DataLabel
	if table == "" {
		table = strings.ToLower(config.ResultTableID)
	}
	clauses := make([]execution.QueryClause, 0, len(metrics))
	for _, metric := range metrics {
		functions, timeAggregation, err := compileAggregation(metric.Method, config.AggInterval, dimensions)
		if err != nil {
			return nil, err
		}
		timeAggregation, extraFunctions, err := compileQueryFunctions(queryFunctions, timeAggregation, dimensions)
		if err != nil {
			return nil, err
		}
		functions = append(functions, extraFunctions...)
		reference := strings.ToLower(metric.Alias)
		clauses = append(clauses, execution.QueryClause{
			Driver:          "influxdb",
			TableID:         table,
			FieldName:       metric.Field,
			TimeField:       timeField,
			ReferenceName:   reference,
			Functions:       functions,
			TimeAggregation: timeAggregation,
			Dimensions:      append([]string(nil), dimensions...),
			Conditions:      conditions,
			Offset:          offset,
			OffsetForward:   strconv.FormatBool(offsetForward),
			KeepColumns:     append([]string{"_time", reference}, dimensions...),
			QueryString:     config.QueryString,
		})
	}
	return clauses, nil
}

func mergeRuntimeFilterConditions(filter LegacyRuntimeFilterFact, source []legacyCondition) ([]legacyCondition, error) {
	value, err := json.Marshal(filter.Values)
	if err != nil {
		return nil, err
	}
	return andIntoEveryGroup(source, true, legacyCondition{Key: filter.FieldName, Method: "neq", Value: value}), nil
}

// andIntoEveryGroup is a strategy's agg_condition with conditions of the
// platform's own put into every group of it, as _filter_dict_to_conditions
// puts its filters: the condition list is read as OR groups split on "or",
// and each group becomes the filters ANDed before the group's own
// conditions. Appending them once at the end joined them to the last group
// only, so every OR group but the last went unfiltered. Every condition
// alarmd adds to a strategy's own goes through here.
//
// before places the filters ahead of each group's conditions, after behind
// them. The order changes no result; it is kept per caller as it was, so a
// strategy of one group - every strategy the old placement was right for -
// keeps its query revision and Query Group byte for byte.
func andIntoEveryGroup(source []legacyCondition, before bool, filters ...legacyCondition) []legacyCondition {
	groups := make([][]legacyCondition, 0, 1)
	current := make([]legacyCondition, 0, len(source))
	for _, condition := range source {
		if condition.Connector == "or" && len(current) > 0 {
			groups = append(groups, current)
			current = nil
		}
		condition.Connector = "and"
		current = append(current, condition)
	}
	if len(current) > 0 || len(groups) == 0 {
		groups = append(groups, current)
	}
	result := make([]legacyCondition, 0, len(source)+len(groups)*len(filters))
	for index, group := range groups {
		joined := make([]legacyCondition, 0, len(group)+len(filters))
		if before {
			joined = append(append(joined, filters...), group...)
		} else {
			joined = append(append(joined, group...), filters...)
		}
		for position := range joined {
			joined[position].Connector = "and"
		}
		if index > 0 && len(joined) > 0 {
			joined[0].Connector = "or"
		}
		result = append(result, joined...)
	}
	return result
}

func (compiler *LegacyPrimaryQueryCompiler) runtimeFilter(config legacyQueryConfig) (LegacyRuntimeFilterFact, bool, error) {
	var fact LegacyRuntimeFilterFact
	switch config.ResultTableID {
	case "system.disk":
		fact = compiler.runtimeFacts.SystemDiskFilter
	case "system.net":
		fact = compiler.runtimeFacts.SystemNetworkFilter
	default:
		return LegacyRuntimeFilterFact{}, false, nil
	}
	if fact.FieldName == "" || fact.Values == nil {
		return LegacyRuntimeFilterFact{}, true, querySourceIncomplete("QUERY_RUNTIME_FILTER_FACT_MISSING", nil)
	}
	return fact, true, nil
}

func isCMDBLevelQuery(config legacyQueryConfig) bool {
	for _, dimension := range config.AggDimensions {
		if dimension == "bk_obj_id" || dimension == "bk_inst_id" {
			return true
		}
	}
	for _, condition := range config.AggConditions {
		if condition.Key == "bk_obj_id" || condition.Key == "bk_inst_id" {
			return true
		}
	}
	return false
}

// knownAggMethods are the agg_method values whose compiled query UQ can run:
// an aggregation UQ has under the name compileAggregation gives it, and a
// <method>_over_time beside it. Anything else used to compile into a query
// every round failed at UQ, which reads as a query failure rather than as
// the config it is. distinct is a log and event method only: those sources
// turn it into a cardinality aggregation, and a metric source has none.
// REAL_TIME is matched as written, as compileAggregation and the platform
// both match it.
var knownAggMethods = map[string]bool{
	"sum": true, "avg": true, "min": true, "max": true, "count": true,
	"stddev": true, "stdvar": true, "cp50": true, "cp90": true, "cp95": true, "cp99": true,
	"sum_without_time": true, "avg_without_time": true, "count_without_time": true,
	"min_without_time": true, "max_without_time": true,
}

// aggMethodFallback is a method the platform's metric source runs in place of
// the agg_method written, and the reason the Plan is noted under.
type aggMethodFallback struct {
	written, method, reason string
}

// aggMethodFallbackOf is normalize_metric_method
// (bkmonitor/data_source/unify_query/functions.py:150-172), the platform's
// metric source's reading of agg_method, case-insensitive: a dashboard
// variable nobody filled in - one holding "$", or starting "undefined" -
// runs as sum_without_time when it ends _without_time and as sum otherwise
// (:165-168); a method ending _without_time that is none of the five the
// platform registers (AggMethods, :116-147) runs as sum (:169-171). Each
// fallback has its own reason. Only the metric source falls back; the log and
// event sources send the method as written, so there it stays unknown and is
// refused.
func aggMethodFallbackOf(method string) (aggMethodFallback, bool) {
	normalized := strings.ToLower(strings.TrimSpace(method))
	variable := ReasonAggMethodVariableDefaulted
	if !strings.Contains(normalized, "$") {
		variable = ReasonAggMethodUndefinedDefaulted
	}
	switch {
	case strings.Contains(normalized, "$") || strings.HasPrefix(normalized, "undefined"):
		if strings.HasSuffix(normalized, "_without_time") {
			return aggMethodFallback{written: method, method: "sum_without_time", reason: variable}, true
		}
		return aggMethodFallback{written: method, method: "sum", reason: variable}, true
	case strings.HasSuffix(normalized, "_without_time") && !knownAggMethods[normalized]:
		return aggMethodFallback{written: method, method: "sum", reason: ReasonAggMethodWithoutTimeDefaulted}, true
	}
	return aggMethodFallback{}, false
}

// metricQuerySource is a query config the metric dialect compiles: a time
// series that is not a log search (compilePollingQueryConfig).
func metricQuerySource(dataSourceLabel, dataTypeLabel string) bool {
	return dataSourceLabel != "bk_log_search" && dataTypeLabel == "time_series"
}

func knownAggMethod(method string, dialect conditionDialect) bool {
	if method == "REAL_TIME" {
		return true
	}
	method = strings.ToLower(method)
	return knownAggMethods[method] || (dialect.logSource && method == "distinct")
}

func compileAggregation(rawMethod string, interval int64, dimensions []string) ([]execution.QueryFunction, execution.QueryFunction, error) {
	if rawMethod == "" || rawMethod == "REAL_TIME" {
		return []execution.QueryFunction{}, execution.QueryFunction{}, nil
	}
	method := strings.ToLower(rawMethod)
	arguments := []execution.QueryScalar(nil)
	position := int32(0)
	switch method {
	case "cp50", "cp90", "cp95", "cp99":
		quantiles := map[string]string{"cp50": "0.5", "cp90": "0.9", "cp95": "0.95", "cp99": "0.99"}
		arguments = []execution.QueryScalar{{Kind: execution.QueryScalarNumber, NumberValue: quantiles[method]}}
		position = 1
		method = "quantile"
	case "sum_without_time", "avg_without_time", "count_without_time", "min_without_time", "max_without_time":
		method = strings.TrimSuffix(method, "_without_time")
		if method == "avg" {
			method = "mean"
		}
		return []execution.QueryFunction{{Method: method, Dimensions: append([]string(nil), dimensions...)}}, execution.QueryFunction{}, nil
	}
	window := interval
	if window == 0 {
		window = 3600
	}
	queryMethod := method
	if queryMethod == "avg" {
		queryMethod = "mean"
	} else if queryMethod == "count" {
		queryMethod = "sum"
	}
	return []execution.QueryFunction{{Method: queryMethod, Dimensions: append([]string(nil), dimensions...), Arguments: append([]execution.QueryScalar(nil), arguments...)}},
		execution.QueryFunction{Method: method + "_over_time", Window: strconv.FormatInt(window, 10) + "s", Position: position, Arguments: append([]execution.QueryScalar(nil), arguments...)}, nil
}

// conditionDialect is how one family of the platform's data sources turns
// agg_condition into the conditions it sends to UQ. Metric sources
// (TimeSeriesDataSource.to_unify_query_config) and log and event sources
// (_parse_conditions) map methods to operators differently, and only the
// log and event sources rewrite a wildcard method and the values of an
// existence check.
type conditionDialect struct {
	operators map[string]string
	logSource bool
	// strict refuses a method with no operator here: the stores this
	// dialect's queries reach read an operator they do not know as equality
	// (UQ query/structured/condition_field.go ToPromOperator), so a method
	// passed through would select the wrong series with nothing said. UQ's
	// own operator names that renderer reads (eq, ne, req, nreq, contains,
	// ncontains) go through as written, as the platform sends them: strategies
	// in service write req.
	strict bool
	// comparisons are the operators that take exactly one value.
	comparisons map[string]bool
}

// MetricConditionOperator is the UQ operator the metric dialect compiles a
// condition's method to, and whether it has one: the table a reader outside
// the compiler takes the queried path's operators from rather than a copy of
// it (the realtime conditions' comparison, 016 section 5.2).
func MetricConditionOperator(method string) (operator string, known bool) {
	operator, known = metricConditions.operators[method]
	return operator, known
}

// withOperators is base's operators and more's, more's winning.
func withOperators(base, more map[string]string) map[string]string {
	operators := make(map[string]string, len(base)+len(more))
	for method, operator := range base {
		operators[method] = operator
	}
	for method, operator := range more {
		operators[method] = operator
	}
	return operators
}

var (
	metricConditions = conditionDialect{strict: true, operators: map[string]string{
		"reg": "req", "nreg": "nreq", "include": "req", "exclude": "nreq", "eq": "contains", "neq": "ncontains",
		"ne": "ne", "req": "req", "nreq": "nreq", "contains": "contains", "ncontains": "ncontains"}}
	// bkdataConditions is the metric dialect for the computing platform's
	// tables, which BkSql reads: it compares with gt, gte, lt and lte - a
	// value that reads as a finite decimal number written as a number, any
	// other as its dialect's string literal (UQ tsdb/bksql/sql_expr/base.go,
	// comparisonLiteral) - and refuses what it does not know at query time.
	bkdataConditions = conditionDialect{strict: true, operators: withOperators(metricConditions.operators,
		map[string]string{"gt": "gt", "gte": "gte", "lt": "lt", "lte": "lte"}),
		comparisons: map[string]bool{"gt": true, "gte": true, "lt": true, "lte": true}}
	logConditions = conditionDialect{logSource: true, operators: map[string]string{
		"reg": "req", "regexp": "req", "is one of": "eq", "is not one of": "ne", "contains match phrase": "contains",
		"not contains match phrase": "ncontains", "=": "eq", "!=": "ne", "is": "eq", "is not": "ne", ">": "gt", ">=": "gte",
		"<": "lt", "<=": "lte", "nreg": "nreq", "neq": "ne", "exists": "existed", "nexists": "nexisted",
		"include": "contains", "exclude": "ncontains"}}
)

// compileConditions compiles agg_condition into the conditions the platform's
// detector sends to UQ, less the ones UQ drops before it reads any of them. A
// condition with no value, other than an existence check, is ignored there
// together with the connector in front of it (unify-query
// query/structured/condition.go, AnalysisConditions). Dropping it here
// instead of sending it leaves the query the same bytes as one written
// without it, which is what UQ reads either way; refusing it withheld
// strategies the platform runs.
//
// The one shape that cannot be dropped this way is a first remaining
// condition joined by "or" to dropped ones before it. UQ keeps an empty group
// in front of that "or", and what an empty group matches is up to the
// storage: every series in VictoriaMetrics (AllConditions.VMString), nothing
// in BkSql, which leaves the group out (AllConditions.BkSql). The strategy is
// refused by name rather than given either meaning.
func compileConditions(source []legacyCondition, dialect conditionDialect) (execution.QueryConditions, error) {
	result := execution.QueryConditions{Fields: make([]execution.QueryConditionField, 0, len(source)), Connectors: make([]string, 0, max(0, len(source)-1))}
	for index, condition := range source {
		if condition.Key == "" || condition.Method == "" {
			return execution.QueryConditions{}, queryConfigRejected("QUERY_CONDITION_INVALID", errors.New("condition key and method are required"))
		}
		values, err := pythonStringValues(condition.Value)
		if err != nil {
			return execution.QueryConditions{}, queryConfigRejected("QUERY_CONDITION_INVALID", errors.New("condition values must be scalar"))
		}
		field := execution.QueryConditionField{Field: condition.Key, Operator: condition.Method}
		mapped := dialect.operators[condition.Method]
		if mapped != "" {
			field.Operator = mapped
		}
		existence := field.Operator == "existed" || field.Operator == "nexisted"
		// A method with no operator here refuses the strategy - after a
		// condition with no value is dropped, as UQ drops it whatever its
		// operator (AnalysisConditions), and as the platform's strategy runs.
		// An existence check is refused with a value or without: UQ keeps it,
		// and the metric stores drop it as they render.
		if mapped == "" && dialect.strict && (existence || len(values) > 0) {
			return execution.QueryConditions{}, queryConfigRejected("QUERY_CONDITION_METHOD_UNSUPPORTED",
				fmt.Errorf("condition %d's method %q has no operator its store reads", index, condition.Method))
		}
		if dialect.comparisons[field.Operator] && len(values) > 1 {
			// BkSql compares with one value and refuses more at every query
			// (UQ tsdb/bksql/sql_expr): refused here, once, by name.
			return execution.QueryConditions{}, queryConfigRejected("QUERY_CONDITION_INVALID",
				fmt.Errorf("condition %d compares with %d values; a comparison takes one", index, len(values)))
		}
		if dialect.logSource {
			switch {
			case existence:
				values = []string{""}
			case field.Operator == "wildcard" || field.Operator == "nwildcard":
				field.Operator = map[string]string{"wildcard": "contains", "nwildcard": "ncontains"}[field.Operator]
				field.Wildcard = "true"
			}
		}
		if len(values) == 0 {
			if existence {
				// UQ keeps a metric's existence check with no value, and alarmd's
				// query contract has no condition without one.
				return execution.QueryConditions{}, queryConfigRejected("QUERY_CONDITION_INVALID", errors.New("condition values must be scalar"))
			}
			continue
		}
		// The platform joins with "or" only on "or" and with "and" on anything
		// else (_filter_dict_to_conditions); UQ refuses any other word.
		connector := "and"
		if condition.Connector == "or" {
			connector = "or"
		}
		if len(result.Fields) > 0 {
			result.Connectors = append(result.Connectors, connector)
		} else if index > 0 && connector == "or" {
			return execution.QueryConditions{}, queryConfigRejected("QUERY_CONDITION_EMPTY_GROUP",
				fmt.Errorf("condition %d is joined by or to conditions with no value before it", index))
		}
		field.Values = make([]execution.QueryScalar, 0, len(values))
		for _, value := range values {
			field.Values = append(field.Values, execution.QueryScalar{Kind: execution.QueryScalarString, StringValue: value})
		}
		result.Fields = append(result.Fields, field)
	}
	return result, nil
}

func compileMetricMerge(expression string, rawFunctions []json.RawMessage, queries []execution.QueryClause) (string, error) {
	if expression == "" {
		references := make([]string, 0, len(queries))
		for _, query := range queries {
			references = append(references, query.ReferenceName)
		}
		expression = strings.Join(references, " or ")
	}
	result := strings.ToLower(expression)
	for _, raw := range rawFunctions {
		function, err := decodeLegacyFunction(raw)
		if err != nil {
			return "", queryConfigRejected("EXPRESSION_FUNCTION_INVALID", err)
		}
		positions := map[string]int{"topk": 1, "bottomk": 1, "abs": 0, "ceil": 0, "floor": 0, "round": 0, "ln": 0, "log2": 0, "log10": 0, "sgn": 0, "sqrt": 0}
		position, supported := positions[function.ID]
		if !supported {
			return "", queryUnsupported("EXPRESSION_FUNCTION_NOT_MIGRATED", fmt.Errorf("function %q", function.ID))
		}
		params := make([]string, 0, len(function.Params))
		for _, param := range function.Params {
			value, err := pythonStringScalar(param.Value)
			if err != nil {
				return "", queryConfigRejected("EXPRESSION_FUNCTION_INVALID", err)
			}
			params = append(params, value)
		}
		if len(params) == 0 {
			result = function.ID + "(" + result + ")"
		} else if position == 0 {
			result = function.ID + "(" + result + "," + strings.Join(params, ",") + ")"
		} else {
			result = function.ID + "(" + strings.Join(params, ",") + "," + result + ")"
		}
	}
	if result == "" {
		return "", queryConfigRejected("METRIC_MERGE_EMPTY", nil)
	}
	return result, nil
}

type queryFunctionSpec struct {
	position        int32
	timeAggregation bool
	subquery        bool
	params          []queryFunctionParamSpec
}

type queryFunctionParamSpec struct {
	id   string
	kind execution.QueryScalarKind
}

var legacyQueryFunctionSpecs = map[string]queryFunctionSpec{
	"rate":               {timeAggregation: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}}},
	"irate":              {timeAggregation: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}}},
	"increase":           {timeAggregation: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}}},
	"deriv":              {timeAggregation: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}}},
	"delta":              {timeAggregation: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}}},
	"idelta":             {timeAggregation: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}}},
	"changes":            {timeAggregation: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}}},
	"resets":             {timeAggregation: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}}},
	"topk":               {position: 1, params: []queryFunctionParamSpec{{id: "k", kind: execution.QueryScalarNumber}}},
	"bottomk":            {position: 1, params: []queryFunctionParamSpec{{id: "k", kind: execution.QueryScalarNumber}}},
	"abs":                {},
	"ceil":               {},
	"floor":              {},
	"round":              {},
	"ln":                 {},
	"log2":               {},
	"log10":              {},
	"sgn":                {},
	"sqrt":               {},
	"histogram_quantile": {position: 1, params: []queryFunctionParamSpec{{id: "scalar", kind: execution.QueryScalarNumber}}},
	"sum_over_time":      {subquery: true, params: []queryFunctionParamSpec{{id: "window", kind: execution.QueryScalarString}, {id: "step", kind: execution.QueryScalarString}}},
}

func compileQueryFunctions(source []legacyFunction, baseTime execution.QueryFunction, dimensions []string) (execution.QueryFunction, []execution.QueryFunction, error) {
	result := make([]execution.QueryFunction, 0, len(source))
	seenTime := false
	for _, function := range source {
		spec, supported := legacyQueryFunctionSpecs[function.ID]
		if !supported || function.ID == "top" || function.ID == "bottom" {
			return execution.QueryFunction{}, nil, queryUnsupported("QUERY_FUNCTION_NOT_MIGRATED", fmt.Errorf("function %q", function.ID))
		}
		values := make(map[string]json.RawMessage, len(function.Params))
		for _, param := range function.Params {
			values[param.ID] = param.Value
		}
		compiled := execution.QueryFunction{Method: function.ID, Position: spec.position}
		for _, param := range spec.params {
			raw, found := values[param.id]
			if !found {
				return execution.QueryFunction{}, nil, queryConfigRejected("QUERY_FUNCTION_PARAM_REQUIRED", fmt.Errorf("%s.%s", function.ID, param.id))
			}
			scalar, err := typedFunctionScalar(raw, param.kind)
			if err != nil {
				return execution.QueryFunction{}, nil, queryConfigRejected("QUERY_FUNCTION_PARAM_INVALID", err)
			}
			switch param.id {
			case "window":
				compiled.Window = scalar.StringValue
			case "step":
				compiled.Step = scalar.StringValue
			default:
				compiled.Arguments = append(compiled.Arguments, scalar)
			}
		}
		if spec.subquery {
			compiled.Subquery = true
			result = append(result, compiled)
			continue
		}
		if spec.timeAggregation {
			if seenTime {
				return execution.QueryFunction{}, nil, queryConfigRejected("MULTIPLE_TIME_AGGREGATION_FUNCTIONS", nil)
			}
			seenTime = true
			baseTime.Method = compiled.Method
			baseTime.Window = compiled.Window
			baseTime.Position = compiled.Position
			baseTime.Arguments = compiled.Arguments
			continue
		}
		if function.ID == "histogram_quantile" && !containsString(dimensions, "le") {
			return execution.QueryFunction{}, nil, queryConfigRejected("QUERY_FUNCTION_PARAM_REQUIRED", errors.New("histogram_quantile.le"))
		}
		result = append(result, compiled)
	}
	return baseTime, result, nil
}

func extractTimeShift(functions *[]legacyFunction) (string, bool, error) {
	kept := make([]legacyFunction, 0, len(*functions))
	value := ""
	for _, function := range *functions {
		if function.ID != "time_shift" {
			kept = append(kept, function)
			continue
		}
		if len(function.Params) > 0 {
			parsed, err := pythonStringScalar(function.Params[0].Value)
			if err != nil {
				return "", false, err
			}
			value = parsed
		}
	}
	*functions = kept
	if value == "" {
		return "", false, nil
	}
	match := timeShiftPattern.FindStringSubmatch(value)
	if match == nil {
		return "", false, errors.New("unsupported time shift abbreviation")
	}
	amount, err := strconv.ParseFloat(match[2], 64)
	if err != nil {
		return "", false, err
	}
	multipliers := map[string]int64{"s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800}
	seconds := int64(amount * float64(multipliers[match[3]]))
	if seconds <= 0 {
		return "", false, errors.New("time shift must resolve to at least one second")
	}
	// Python parse_time_compare_abbreviation negates the configured offset:
	// 1h queries the past (offset_forward=false), while -1h moves forward.
	forward := match[1] == "-"
	return strconv.FormatInt(seconds, 10) + "s", forward, nil
}

func decodeLegacyFunction(raw json.RawMessage) (legacyFunction, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var function legacyFunction
	if err := decoder.Decode(&function); err != nil {
		return function, err
	}
	if function.ID == "" {
		return function, errors.New("function id is required")
	}
	return function, nil
}

func typedFunctionScalar(raw json.RawMessage, kind execution.QueryScalarKind) (execution.QueryScalar, error) {
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return execution.QueryScalar{}, err
	}
	switch kind {
	case execution.QueryScalarString:
		text, ok := value.(string)
		if !ok || text == "" {
			return execution.QueryScalar{}, errors.New("non-empty string function parameter is required")
		}
		return execution.QueryScalar{Kind: kind, StringValue: text}, nil
	case execution.QueryScalarNumber:
		var number string
		switch typed := value.(type) {
		case json.Number:
			number = typed.String()
		case string:
			number = typed
		default:
			return execution.QueryScalar{}, errors.New("numeric function parameter is required")
		}
		parsed, err := strconv.ParseFloat(number, 64)
		if err != nil {
			return execution.QueryScalar{}, err
		}
		number = strconv.FormatFloat(parsed, 'g', -1, 64)
		return execution.QueryScalar{Kind: kind, NumberValue: number}, nil
	default:
		return execution.QueryScalar{}, errors.New("unsupported function parameter kind")
	}
}

// realTimeTargetIdentity is the agg_dimension a host model's metric - a plugin's - is saved with, sorted: the target's
// model and instance, and nothing of the series. A REAL_TIME item grouped by it alone is a series per label set, as one
// of no agg_dimension is: grouped by those two, a target's raw series - a disk each - would be two rows of one key,
// and its polled read fails on them (STREAMED_NAMED_INPUT_DUPLICATE) while its realtime read could not tell them
// apart (016 B11).
var realTimeTargetIdentity = []string{"model_id", "model_inst_id"}

// realTimeTargetIdentityOnly is whether fields, sorted and unique, are realTimeTargetIdentity.
func realTimeTargetIdentityOnly(fields []string) bool {
	sorted := slices.Clone(fields)
	slices.Sort(sorted)
	want := slices.Clone(realTimeTargetIdentity)
	slices.Sort(want)
	return slices.Equal(slices.Compact(sorted), want)
}

// realTimeDimensionsExcluded are the labels a REAL_TIME item of no agg_dimension leaves out of a series' dimensions and
// identity, sorted: __name__, db and result_table_id, which VictoriaMetrics adds to a series and an unaggregated query
// returns among its group keys, while the item's realtime input is projected to VictoriaMetrics' labels less them, and
// __bk_db__, the database label the computing platform's VictoriaMetrics answers with in db's place, beside
// result_table_id; and
// bk_cmdb_level and bk_supplier_id, which the platform's realtime access leaves out of a REAL_TIME item's dimensions
// (bkmonitor alarm_backends/service/access/data/processor.py, AccessRealTimeDataProcess). One list, read by every
// provider of the item from its dataset contract. The salt label is not named here: every group of dynamic
// dimensions leaves it out, and naming it would move each such item to another Query Group (execution.SaltLabel).
var realTimeDimensionsExcluded = []string{"__bk_db__", "__name__", "bk_cmdb_level", "bk_supplier_id", "db", "result_table_id"}

func buildLegacyUQNormalization(identityFields []string) (execution.DatasetNormalizationSpec, error) {
	schemaFacts := struct {
		IdentityFields    []string `json:"identity_fields"`
		SourceTimeField   string   `json:"source_time_field"`
		ReceivedTimeField string   `json:"received_time_field"`
		ValueField        string   `json:"value_field"`
	}{append([]string{}, identityFields...), "_time", "_received_time", "value"}
	schemaDigest, err := contract.DeriveCanonicalDigestV2("alarmd-uq-dataset-schema-v1", schemaFacts)
	if err != nil {
		return execution.DatasetNormalizationSpec{}, err
	}
	normalizationFacts := struct {
		SourceTimeUnit          execution.TimeUnit           `json:"source_time_unit"`
		CanonicalSourceTimeUnit execution.TimeUnit           `json:"canonical_source_time_unit"`
		SeriesIdentityMode      execution.SeriesIdentityMode `json:"series_identity_mode"`
		GroupKeyRule            execution.GroupKeyRule       `json:"group_key_rule"`
		ValueSelectionMode      execution.ValueSelectionMode `json:"value_selection_mode"`
		CanonicalValueField     string                       `json:"canonical_value_field"`
		ReceivedTimeMode        execution.ReceivedTimeMode   `json:"received_time_mode"`
		Version                 string                       `json:"version"`
	}{execution.TimeUnitMillisecond, execution.TimeUnitSecond, execution.SeriesIdentityUQGroupKeysValuesV1,
		execution.GroupKeyStripTableSuffixV1, execution.ValueSelectionResultOrFirstReferenceV1, "value",
		execution.ReceivedTimeProviderReceivedAt, legacyUQNormalizationVersion}
	normalizationDigest, err := contract.DeriveCanonicalDigestV2("alarmd-uq-dataset-normalization-v1", normalizationFacts)
	if err != nil {
		return execution.DatasetNormalizationSpec{}, err
	}
	return execution.DatasetNormalizationSpec{
		DatasetContract: contract.DatasetContractV2{SchemaDigest: schemaDigest, NormalizationDigest: normalizationDigest,
			IdentityFields: append([]string{}, identityFields...), SourceTimeField: "_time", ReceivedTimeField: "_received_time"},
		SourceTimeUnit: execution.TimeUnitMillisecond, CanonicalSourceTimeUnit: execution.TimeUnitSecond,
		SeriesIdentityMode: execution.SeriesIdentityUQGroupKeysValuesV1, GroupKeyRule: execution.GroupKeyStripTableSuffixV1,
		ValueSelectionMode: execution.ValueSelectionResultOrFirstReferenceV1, CanonicalValueField: "value",
		ReceivedTimeMode: execution.ReceivedTimeProviderReceivedAt, Version: legacyUQNormalizationVersion,
	}, nil
}

func pythonStringValues(raw json.RawMessage) ([]string, error) {
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	items, ok := value.([]any)
	if !ok {
		items = []any{value}
	}
	result := make([]string, 0, len(items))
	for _, item := range items {
		text, err := pythonStringValue(item)
		if err != nil {
			return nil, err
		}
		result = append(result, text)
	}
	return result, nil
}

func pythonStringScalar(raw json.RawMessage) (string, error) {
	var value any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	return pythonStringValue(value)
}

func pythonStringValue(value any) (string, error) {
	switch typed := value.(type) {
	case nil:
		return "None", nil
	case string:
		return typed, nil
	case json.Number:
		return typed.String(), nil
	case bool:
		if typed {
			return "True", nil
		}
		return "False", nil
	default:
		return "", errors.New("nested query value is unsupported")
	}
}

func canonicalDimensionStrings(values []string) []string {
	unique := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value != "" {
			unique[value] = struct{}{}
		}
	}
	result := make([]string, 0, len(unique))
	for value := range unique {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func queryConfigRejected(reason string, err error) error {
	return &QueryPlanCompileError{Disposition: DispositionConfigRejected, Reason: reason, Err: err}
}

// atQueryConfig names the query config a refusal is about. The refusal is
// built by the two constructors above so the fleet's vocabulary guard, which
// reads their calls, keeps seeing every word; this only adds where.
// configSourceUnsupported names a query config whose source this build does
// not compile. FTA event sources are not supported, and nothing turns them
// back on: the query they need names fields the query service does not hold,
// and without them it reads every alert of the table.
func configSourceUnsupported(config legacyQueryConfig) error {
	if config.DataSourceLabel == "bk_fta" {
		return queryUnsupported("QUERY_FTA_UNSUPPORTED", nil)
	}
	if config.DataSourceLabel == "bk_monitor" && config.DataTypeLabel == "event" {
		// GSE system events (system.event): the platform has retired this
		// source for the custom event chain its migration rewrites such
		// strategies into (AgentLost, DiskReadonly, DiskFull, CoreFile, OOM
		// as custom/event), which compiles here.
		return queryUnsupported("QUERY_SOURCE_RETIRED", errors.New(
			"the GSE system event source is retired; the strategy is detected once rewritten as a custom event strategy"))
	}
	if !pollingSourceSupported(config) {
		return queryUnsupported("QUERY_SOURCE_NOT_MIGRATED", nil)
	}
	return nil
}

// querySourceUnsupported is configSourceUnsupported for a raw query config,
// for the catalog's item check. A config that does not decode, or does not
// name both its labels, is not judged here: the writer publishes neither
// (runtime_cache_contract.py requires both labels), and the query compiler
// refuses them by name.
func querySourceUnsupported(raw json.RawMessage) (string, bool) {
	config, err := decodeLegacyQueryConfig(raw)
	if err != nil || config.DataSourceLabel == "" || config.DataTypeLabel == "" {
		return "", false
	}
	var failure *QueryPlanCompileError
	if errors.As(configSourceUnsupported(config), &failure) {
		return failure.Reason, true
	}
	return "", false
}

func atQueryConfig(err error, index int) error {
	var failure *QueryPlanCompileError
	if errors.As(err, &failure) {
		failure.FieldPath = fmt.Sprintf("query_configs[%d]", index)
	}
	return err
}

func queryUnsupported(reason string, err error) error {
	return &QueryPlanCompileError{Disposition: DispositionUnsupported, Reason: reason, Err: err}
}

func querySourceIncomplete(reason string, err error) error {
	return &QueryPlanCompileError{Disposition: DispositionSourceIncomplete, Reason: reason, Err: err}
}

// omittedSourceSemantics is the one source a query's facts leave unnamed: a
// query that reads bk_monitor/time_series alone carries no SourceSemantics,
// so those Query Groups keep the identity they had before sources were
// named.
const omittedSourceSemantics = "bk_monitor/time_series"

// querySources is what a query reads: the sources its facts name, or, for a
// query that names none, the one source the compiler leaves unnamed. Only
// this compiler leaves one unnamed; the PromQL compiler always names its
// own.
func querySources(facts execution.QueryPlanFacts) []string {
	if len(facts.SourceSemantics) > 0 {
		return append([]string(nil), facts.SourceSemantics...)
	}
	return []string{omittedSourceSemantics}
}

// allPrometheus says every query of an item is a PromQL query.
func allPrometheus(configs []legacyQueryConfig) bool {
	for _, config := range configs {
		if config.DataSourceLabel != "prometheus" {
			return false
		}
	}
	return true
}
