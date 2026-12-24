package execution

import (
	"errors"
	"fmt"
	"regexp"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

type QueryScalarKind string

const (
	QueryScalarString  QueryScalarKind = "STRING"
	QueryScalarNumber  QueryScalarKind = "NUMBER"
	QueryScalarBoolean QueryScalarKind = "BOOLEAN"
)

type QueryScalar struct {
	Kind        QueryScalarKind
	StringValue string
	NumberValue string
	BoolValue   bool
}

type QueryFunction struct {
	Method     string
	Field      string
	Without    bool
	Dimensions []string
	Position   int32
	Arguments  []QueryScalar
	Window     string
	Subquery   bool
	Step       string
}

type QueryConditionField struct {
	Field    string
	Operator string
	Values   []QueryScalar
	Wildcard string
	Prefix   string
	Suffix   string
}

type QueryConditions struct {
	Fields     []QueryConditionField
	Connectors []string
}

type QueryClause struct {
	DataSource      string
	Driver          string
	TableID         string
	FieldName       string
	TimeField       string
	IsRegexp        bool
	ReferenceName   string
	Functions       []QueryFunction
	TimeAggregation QueryFunction
	Dimensions      []string
	Conditions      QueryConditions
	Offset          string
	OffsetForward   string
	KeepColumns     []string
	QueryString     string
}

// PromQLQuery preserves the independent UQ PromQL endpoint contract.
type PromQLQuery struct {
	Expression string
	Match      string
}

type QueryTimeField struct {
	Name string `json:"name" yaml:"name"`
	Type string `json:"type" yaml:"type"`
	Unit string `json:"unit" yaml:"unit"`
}

// QueryStorage carries registered routing facts, never storage credentials.
type QueryStorage struct {
	TableID     string         `json:"table_id" yaml:"table_id"`
	StorageID   string         `json:"storage_id" yaml:"storage_id"`
	StorageType string         `json:"storage_type" yaml:"storage_type"`
	DB          string         `json:"db" yaml:"db"`
	Measurement string         `json:"measurement" yaml:"measurement"`
	NeedAddTime bool           `json:"need_add_time" yaml:"need_add_time"`
	TimeField   QueryTimeField `json:"time_field" yaml:"time_field"`
	SourceType  string         `json:"source_type" yaml:"source_type"`
}

type TimeUnit string
type SeriesIdentityMode string
type GroupKeyRule string
type ValueSelectionMode string
type ReceivedTimeMode string

const (
	TimeUnitMillisecond TimeUnit = "MILLISECOND"
	TimeUnitSecond      TimeUnit = "SECOND"

	SeriesIdentityUQGroupKeysValuesV1      SeriesIdentityMode = "UQ_GROUP_KEYS_VALUES_V1"
	GroupKeyStripTableSuffixV1             GroupKeyRule       = "STRIP_TABLE_SUFFIX_V1"
	ValueSelectionResultOrFirstReferenceV1 ValueSelectionMode = "RESULT_OR_FIRST_REFERENCE_V1"
	ReceivedTimeProviderReceivedAt         ReceivedTimeMode   = "PROVIDER_RECEIVED_AT"
)

type DatasetNormalizationSpec struct {
	DimensionAliases        map[string]string `json:"DimensionAliases,omitempty"`
	DatasetContract         contract.DatasetContractV2
	SourceTimeUnit          TimeUnit
	CanonicalSourceTimeUnit TimeUnit
	SeriesIdentityMode      SeriesIdentityMode
	GroupKeyRule            GroupKeyRule
	ValueSelectionMode      ValueSelectionMode
	CanonicalValueField     string
	ReceivedTimeMode        ReceivedTimeMode
	Version                 string
}

func (spec DatasetNormalizationSpec) Validate() error {
	if spec.DatasetContract.DynamicDimensions && len(spec.DatasetContract.IdentityFields) != 0 {
		return errors.New("alarmd execution: dynamic identity cannot declare fixed fields")
	}
	if excluded := spec.DatasetContract.DynamicDimensionsExclude; len(excluded) != 0 {
		if !spec.DatasetContract.DynamicDimensions {
			return errors.New("alarmd execution: excluded dimensions need dynamic dimensions")
		}
		for index, name := range excluded {
			if name == "" || index > 0 && excluded[index-1] >= name {
				return errors.New("alarmd execution: excluded dimensions must be named, sorted and unique")
			}
		}
	}
	if spec.DatasetContract.SchemaDigest == "" || spec.DatasetContract.NormalizationDigest == "" ||
		spec.DatasetContract.IdentityFields == nil || spec.DatasetContract.SourceTimeField == "" ||
		spec.DatasetContract.ReceivedTimeField == "" || spec.SourceTimeUnit != TimeUnitMillisecond ||
		spec.CanonicalSourceTimeUnit != TimeUnitSecond || spec.SeriesIdentityMode != SeriesIdentityUQGroupKeysValuesV1 ||
		spec.GroupKeyRule != GroupKeyStripTableSuffixV1 || spec.ValueSelectionMode != ValueSelectionResultOrFirstReferenceV1 ||
		spec.CanonicalValueField == "" || spec.ReceivedTimeMode != ReceivedTimeProviderReceivedAt || spec.Version == "" {
		return errors.New("alarmd execution: incomplete dataset normalization contract")
	}
	return nil
}

func (spec DatasetNormalizationSpec) NormalizeSourceTime(sourceMillis int64) (int64, error) {
	if err := spec.Validate(); err != nil {
		return 0, err
	}
	if sourceMillis <= 0 {
		return 0, errors.New("alarmd execution: positive UQ source time is required")
	}
	return sourceMillis / 1000, nil
}

type QueryPlanFacts struct {
	QueryDelaySeconds int64    `json:"QueryDelaySeconds,omitempty"`
	SourceSemantics   []string `json:"SourceSemantics,omitempty"`
	QueryRevision     QueryRevision
	Provider          ProviderKind
	ProviderRouteRef  ProviderRouteRef
	TenantID          string
	BusinessID        string
	SpaceScope        string
	QueryList         []QueryClause
	PromQL            *PromQLQuery              `json:"PromQL,omitempty"`
	TSDBMap           map[string][]QueryStorage `json:"TSDBMap,omitempty"`
	MetricMerge       string
	StepMillis        int64
	AlignmentMillis   int64
	DownSampleRange   DownSampleRange
	Timezone          string
	NotTimeAlign      bool
	Normalization     DatasetNormalizationSpec
	// Shard is the piece of a split strategy these facts query, nil for a
	// strategy that is not split. It is part of the Query Group's identity:
	// each piece is its own group, so a re-split that changes a piece's
	// matcher is a cutover of that group and nothing else. A pointer so that
	// the facts of an unsplit Plan serialize exactly as they did.
	Shard *ShardRef `json:"Shard,omitempty"`
	// GlobalBusiness says the query reads every business of its tenant: the
	// provider is asked to skip the space rather than scope the query to
	// SpaceScope, which stays the strategy's own space and is not sent. It
	// changes what the query returns, so it is part of the revision and of
	// the Query Group's identity. Omitted when false, so every other Plan's
	// facts serialize exactly as they did.
	GlobalBusiness bool `json:"GlobalBusiness,omitempty"`
	// NamedOutputs asks the provider for named outputs beside the query's
	// own value (UQ named_outputs/v1); nil for a strategy without
	// query_output_config. A pointer, omitted when nil, so the facts of
	// every other Plan serialize exactly as they did: a struct value would
	// encode itself when empty and move every revision.
	NamedOutputs *NamedOutputs `json:"NamedOutputs,omitempty"`
	// QueryStepMillis is the step the provider is asked for when an item is
	// detected more often than it aggregates: each bucket is still
	// StepMillis wide, and buckets start QueryStepMillis apart. Zero means
	// StepMillis. Only an unaligned query carries it, and only below
	// StepMillis; omitted when zero, so every other Plan's facts serialize
	// exactly as they did.
	QueryStepMillis int64 `json:"QueryStepMillis,omitempty"`
	// Realtime is the input of a Query Group read from its result table's
	// inner Kafka topic period by period in process (016), its Provider
	// ProviderRealtime; nil for a group read from a query provider. A
	// pointer, omitted when nil, so the facts of every other Plan serialize
	// exactly as they did. All of it is part of the revision and of the
	// group's identity, as every other fact is (queryGroupIdentityFacts): a
	// channel rebuilt on another topic is another group. The metrics the
	// group's items reference are not in it - they are its Plans' own - so an
	// item added or removed moves neither.
	Realtime *RealtimeInputFacts `json:"Realtime,omitempty"`
}

// RequestStepMillis is the step the provider is asked for.
func (facts QueryPlanFacts) RequestStepMillis() int64 {
	if facts.QueryStepMillis > 0 {
		return facts.QueryStepMillis
	}
	return facts.StepMillis
}

// RequestRange is the part of a window the provider is asked for: the
// whole window, except for a query asked a step apart, whose buckets are
// still StepMillis wide and labelled at their start. Only the buckets that
// start a step or less into the window's last aggregation interval lie
// inside it, so the range ends StepMillis - QueryStepMillis earlier and a
// one-interval window reads its newest bucket alone.
func (facts QueryPlanFacts) RequestRange(window QueryWindow) QueryWindow {
	if facts.QueryStepMillis > 0 {
		window.End -= (facts.StepMillis - facts.QueryStepMillis) / 1000
	}
	return window
}

// NamedOutputsContract is the response contract named outputs are asked under.
const NamedOutputsContract = "named_outputs/v1"

// MaxNamedOutputs is the most named outputs one query may ask for: the
// provider's own max_outputs and the platform's NAMED_OUTPUT_MAX_COUNT, both
// 4 by default.
const MaxNamedOutputs = 4

// NamedOutputs are the outputs a query asks for, as the provider takes them.
// LegacyRef names the output that is the query's own value - the one
// detection reads - and its expression is the query's: the PromQL it runs,
// or the structured query's metric_merge. Every other output is one of the
// query's inputs: a full PromQL, or a query_list reference name.
type NamedOutputs struct {
	LegacyRef string
	Outputs   []NamedOutput
}

// NamedOutput is one requested output.
type NamedOutput struct {
	Ref        string
	Expression string
}

var namedOutputRefPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// MaxNamedOutputRefLength is the longest reference name a named output may
// have, the legacy output's included: the compiler refuses a longer one,
// and a plan that carries one is refused here as well.
const MaxNamedOutputRefLength = 64

func (outputs NamedOutputs) validate(facts QueryPlanFacts) error {
	if len(outputs.Outputs) == 0 || len(outputs.Outputs) > MaxNamedOutputs {
		return fmt.Errorf("alarmd execution: %d named outputs, want 1 to %d", len(outputs.Outputs), MaxNamedOutputs)
	}
	legacy := facts.MetricMerge
	if facts.PromQL != nil {
		legacy = facts.PromQL.Expression
	}
	seen := make(map[string]bool, len(outputs.Outputs))
	for _, output := range outputs.Outputs {
		if len(output.Ref) > MaxNamedOutputRefLength || !namedOutputRefPattern.MatchString(output.Ref) || seen[output.Ref] ||
			output.Expression == "" {
			return errors.New("alarmd execution: invalid or duplicate named output")
		}
		seen[output.Ref] = true
		if output.Ref == outputs.LegacyRef && output.Expression != legacy {
			return errors.New("alarmd execution: the legacy named output is not the query's own expression")
		}
	}
	if !seen[outputs.LegacyRef] {
		return errors.New("alarmd execution: the legacy named output is not among the outputs")
	}
	return nil
}

func BuildQueryPlanFacts(facts QueryPlanFacts) (QueryPlanFacts, error) {
	if facts.QueryRevision != "" {
		return QueryPlanFacts{}, errors.New("alarmd execution: QueryPlanFacts builder owns query revision")
	}
	if facts.Shard != nil {
		if err := facts.Shard.Validate(); err != nil {
			return QueryPlanFacts{}, err
		}
		if facts.Shard.IsZero() {
			return QueryPlanFacts{}, errors.New("alarmd execution: a zero shard is carried as no shard")
		}
	}
	if facts.Provider == ProviderRealtime || facts.Realtime != nil {
		if err := facts.realtimeFacts(); err != nil {
			return QueryPlanFacts{}, err
		}
		return withQueryRevision(facts)
	}
	if facts.Provider != ProviderUQ || facts.ProviderRouteRef == "" || facts.TenantID == "" ||
		facts.BusinessID == "" || facts.SpaceScope == "" || facts.StepMillis <= 0 || facts.AlignmentMillis <= 0 {
		return QueryPlanFacts{}, errors.New("alarmd execution: incomplete query plan facts")
	}
	if facts.QueryDelaySeconds < 0 {
		return QueryPlanFacts{}, errors.New("alarmd execution: invalid query delay")
	}
	if facts.QueryStepMillis < 0 || facts.QueryStepMillis > 0 && (facts.QueryStepMillis >= facts.StepMillis || !facts.NotTimeAlign) {
		return QueryPlanFacts{}, errors.New("alarmd execution: a query step is below the bucket width of an unaligned query")
	}
	if facts.PromQL != nil {
		if facts.PromQL.Expression == "" || len(facts.QueryList) != 0 || facts.MetricMerge != "" || len(facts.TSDBMap) != 0 || !facts.Normalization.DatasetContract.DynamicDimensions {
			return QueryPlanFacts{}, errors.New("alarmd execution: invalid independent PromQL facts")
		}
	} else if len(facts.QueryList) == 0 || facts.MetricMerge == "" {
		return QueryPlanFacts{}, errors.New("alarmd execution: structured query facts are required")
	}
	if err := facts.Normalization.Validate(); err != nil {
		return QueryPlanFacts{}, err
	}
	if facts.NamedOutputs != nil {
		if err := facts.NamedOutputs.validate(facts); err != nil {
			return QueryPlanFacts{}, err
		}
	}
	for _, clause := range facts.QueryList {
		if clause.Driver == "" || clause.TimeField == "" {
			return QueryPlanFacts{}, errors.New("alarmd execution: incomplete query clause")
		}
		if len(clause.Conditions.Connectors) != 0 && len(clause.Conditions.Connectors)+1 != len(clause.Conditions.Fields) {
			return QueryPlanFacts{}, errors.New("alarmd execution: condition connectors must join adjacent fields")
		}
		if err := validateQueryFunctions(clause.Functions); err != nil {
			return QueryPlanFacts{}, err
		}
		if !isZeroQueryFunction(clause.TimeAggregation) {
			if err := validateQueryFunction(clause.TimeAggregation); err != nil {
				return QueryPlanFacts{}, err
			}
		}
		conditionGroups := []QueryConditions{clause.Conditions}
		for _, group := range conditionGroups {
			if len(group.Connectors) != 0 && len(group.Connectors)+1 != len(group.Fields) {
				return QueryPlanFacts{}, errors.New("alarmd execution: invalid source condition connectors")
			}
			for _, condition := range group.Fields {
				if condition.Field == "" || condition.Operator == "" || len(condition.Values) == 0 {
					return QueryPlanFacts{}, errors.New("alarmd execution: incomplete typed query condition")
				}
				for _, value := range condition.Values {
					if err := value.Validate(); err != nil {
						return QueryPlanFacts{}, err
					}
				}
			}
		}
	}
	for reference, storages := range facts.TSDBMap {
		found := false
		for _, clause := range facts.QueryList {
			if clause.ReferenceName == reference {
				found = true
			}
		}
		if !found || len(storages) == 0 {
			return QueryPlanFacts{}, errors.New("alarmd execution: unbound storage routing")
		}
		for _, storage := range storages {
			if storage.StorageID == "" || storage.StorageType != "elasticsearch" || storage.DB == "" || storage.TableID == "" || storage.Measurement == "" || storage.TimeField.Name == "" || storage.TimeField.Type == "" || !validQueryTimeField(storage.TimeField) {
				return QueryPlanFacts{}, errors.New("alarmd execution: incomplete ES storage routing")
			}
		}
	}
	return withQueryRevision(facts)
}

// withQueryRevision is facts with the revision derived from them.
func withQueryRevision(facts QueryPlanFacts) (QueryPlanFacts, error) {
	// The domain and the formula behind this digest are frozen. The revision
	// is persisted with every published Plan, and Validate re-derives it and
	// refuses a Plan whose persisted revision differs; Validate is asserted
	// when a worker reads a frozen Plan, when the runtime-executable Catalog
	// is built, and when frozen DataRequirements are checked. Changing the
	// digest therefore fails every published Plan at the moment a new
	// binary reads it, fleet-wide, and the Plans a Catalog build retains
	// from the last good publication would meet freshly compiled ones under
	// different revisions. A change here is a Catalog generation migration:
	// re-derive retained facts, accept both generations while a release
	// rolls, rebuild the DataRequirement templates keyed by the revision.
	digest, err := contract.DeriveCanonicalDigestV2("alarmd-query-plan-facts-v1", facts)
	if err != nil {
		return QueryPlanFacts{}, fmt.Errorf("alarmd execution: derive query revision: %w", err)
	}
	facts.QueryRevision = QueryRevision(digest)
	return facts, nil
}

func (value QueryScalar) Validate() error {
	switch value.Kind {
	case QueryScalarString:
		if value.NumberValue != "" || value.BoolValue {
			return errors.New("alarmd execution: invalid string query scalar")
		}
	case QueryScalarNumber:
		if value.NumberValue == "" || value.StringValue != "" || value.BoolValue {
			return errors.New("alarmd execution: invalid number query scalar")
		}
	case QueryScalarBoolean:
		if value.StringValue != "" || value.NumberValue != "" {
			return errors.New("alarmd execution: invalid boolean query scalar")
		}
	default:
		return errors.New("alarmd execution: unknown query scalar kind")
	}
	return nil
}

func validateQueryFunctions(functions []QueryFunction) error {
	for _, function := range functions {
		if err := validateQueryFunction(function); err != nil {
			return err
		}
	}
	return nil
}

func isZeroQueryFunction(function QueryFunction) bool {
	return function.Method == "" && function.Field == "" && !function.Without && len(function.Dimensions) == 0 &&
		function.Position == 0 && len(function.Arguments) == 0 && function.Window == "" && !function.Subquery &&
		function.Step == ""
}

func validateQueryFunction(function QueryFunction) error {
	if function.Method == "" || function.Position < 0 {
		return errors.New("alarmd execution: incomplete typed query function")
	}
	for _, argument := range function.Arguments {
		if err := argument.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func (facts QueryPlanFacts) Validate() error {
	revision := facts.QueryRevision
	facts.QueryRevision = ""
	built, err := BuildQueryPlanFacts(facts)
	if err != nil {
		return err
	}
	if revision == "" || revision != built.QueryRevision {
		return errors.New("alarmd execution: query revision does not match query plan facts")
	}
	return nil
}

// WithoutNamedOutputs is the same query asking for its own value alone: the
// facts without NamedOutputs, under the revision they then have. The facts
// themselves when they ask for none.
func (facts QueryPlanFacts) WithoutNamedOutputs() (QueryPlanFacts, error) {
	if facts.NamedOutputs == nil {
		return facts, nil
	}
	if err := facts.Validate(); err != nil {
		return QueryPlanFacts{}, err
	}
	facts.QueryRevision = ""
	facts.NamedOutputs = nil
	return BuildQueryPlanFacts(facts)
}

// WithMetricMerge derives an immutable logical query variant. It is used when
// one algorithm needs the same physical source facts with different expression
// semantics, such as OsRestart's filtered primary input and raw history input.
func (facts QueryPlanFacts) WithMetricMerge(metricMerge string) (QueryPlanFacts, error) {
	if err := facts.Validate(); err != nil {
		return QueryPlanFacts{}, err
	}
	if metricMerge == "" {
		return QueryPlanFacts{}, errors.New("alarmd execution: metric merge is required")
	}
	facts.QueryRevision = ""
	facts.MetricMerge = metricMerge
	return BuildQueryPlanFacts(facts)
}

func validQueryTimeField(field QueryTimeField) bool {
	if field.Type != "date" && field.Type != "long" {
		return false
	}
	switch field.Unit {
	case "second", "millisecond", "microsecond", "nanosecond":
		return true
	}
	return false
}
