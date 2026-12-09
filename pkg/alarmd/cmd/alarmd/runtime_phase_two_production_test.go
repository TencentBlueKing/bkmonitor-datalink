// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/platformsettings"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

func TestProductionFrozenExecutionResolvesExactPersistedContract(t *testing.T) {
	queryFacts := productionQueryFacts(t, "a")
	queryRef := execution.LogicalQueryRef(queryFacts.QueryRevision)
	plan := execution.PlanIdentity{TenantID: "tenant-a", BusinessID: "2", StrategyID: "1001"}
	spec := execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Alignment: 0, Timezone: "UTC"}
	planRevision, err := execution.DerivePlanScheduleRevision(spec)
	if err != nil {
		t.Fatal(err)
	}
	schedulePlan := execution.FrozenPlanSchedule{Identity: plan, ScheduleRevision: planRevision, Spec: spec}
	scheduleRevision, err := execution.DeriveQueryGroupScheduleRevision([]execution.FrozenPlanSchedule{schedulePlan})
	if err != nil {
		t.Fatal(err)
	}
	schedule := execution.FrozenQueryGroupSchedule{Segment: execution.ScheduleSegmentFact{
		Publication: execution.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1},
		QueryGroup:  "query-group-1", QueryRevision: queryFacts.QueryRevision, ScheduleRevision: scheduleRevision, Start: 60,
	}, Plans: []execution.FrozenPlanSchedule{schedulePlan}}
	contractRef := execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: "query-group-1", EvaluationTime: 120},
		SnapshotRevision: "snapshot-1", QueryRevision: queryFacts.QueryRevision, ScheduleRevision: scheduleRevision,
		ScheduleSegmentStart: 60, DuePlanSetDigest: "due-1",
	}
	catalog := &fakeFrozenCatalog{schedule: schedule, fact: execution.FrozenSlotContractFact{
		Contract: contractRef, DuePlans: []execution.DuePlan{{
			Identity: plan, ScheduleRevision: planRevision, ScheduleSpec: spec,
			CompletionDeadlineUnixMilli: 180_000,
		}},
		Requirements: []execution.DataRequirement{{LogicalQueryRef: queryRef, Consumers: []execution.DataRequirementConsumer{{
			Consumer: execution.ConsumerRef{Plan: plan}, ConsumerDeadlineUnixMilli: 180_000,
			DownstreamExecutionReserveMilliSec: 5_000,
		}}}},
	}}
	// The frozen activation's Plans that name sources travel with the frozen Plans to the Slot (016 B9 6.1).
	catalog.fact.Sourced = &execution.PlansSourced{Plans: []execution.PlanSourcesFrom{{Plan: execution.PlanKeyOf(plan, execution.ShardRef{}), From: 60}}}
	repository := &fakeProductionCatalogRepository{snapshot: controlplane.PublishedSnapshot{
		Publication: controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1},
		QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-1", QueryPlan: queryFacts}},
	}}
	resolver, err := newProductionFrozenExecution(catalog, repository, func() time.Time {
		return time.UnixMilli(174_999)
	})
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := resolver.ResolveFrozenPlan(context.Background(), contractRef)
	if err != nil {
		t.Fatalf("ResolveFrozenPlan() error = %v", err)
	}
	wantRequest := execution.FreezeSlotContractRequest{
		QueryGroup: "query-group-1", ScheduleRevision: scheduleRevision, ScheduleSegmentStart: 60,
		EvaluationTime: 120, DuePlans: []execution.FrozenPlanScheduleRef{{Identity: plan, ScheduleRevision: planRevision}},
	}
	if !reflect.DeepEqual(catalog.request, wantRequest) || len(frozen.DuePlans) != 1 ||
		frozen.QueryFacts[queryRef].QueryRevision != queryFacts.QueryRevision {
		t.Fatalf("resolved request/facts = %+v / %+v", catalog.request, frozen)
	}
	if frozen.Sourced == nil || !reflect.DeepEqual(frozen.Sourced, catalog.fact.Sourced) {
		t.Fatalf("resolved sourced Plans %+v, want the frozen activation's %+v", frozen.Sourced, catalog.fact.Sourced)
	}
	request := productionRequest(catalog.fact, execution.OperationNormal)
	finalization, err := resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationQueryRequired || finalization.Contract != contractRef {
		t.Fatalf("ResolveFinalization() = %+v, %v", finalization, err)
	}
	// A contract peeked ahead of its Runner is resolved to the same Plans, sealed as a peek is - observing no freeze -
	// and never frozen (016 B5, B6).
	catalog.freezeCalls, catalog.peekCalls = 0, 0
	peeked, err := resolver.ResolvePeekedFrozenPlan(context.Background(), contractRef)
	if err != nil || catalog.peekCalls != 1 || catalog.freezeCalls != 0 || !reflect.DeepEqual(peeked, frozen) {
		t.Fatalf("a peeked contract resolved to %+v err %v, sealed %d frozen %d; want the same Plans sealed once and frozen never",
			peeked, err, catalog.peekCalls, catalog.freezeCalls)
	}
}

func TestProductionFrozenExecutionResolvesEveryFrozenRequirementQueryFact(t *testing.T) {
	primary := productionQueryFacts(t, "a")
	auxiliary, err := primary.WithMetricMerge("a + 1")
	if err != nil {
		t.Fatal(err)
	}
	plan := execution.PlanIdentity{TenantID: "tenant-a", BusinessID: "2", StrategyID: "1001"}
	contractRef := execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: "query-group-1", EvaluationTime: 120},
		SnapshotRevision: "snapshot-1", QueryRevision: primary.QueryRevision,
		ScheduleRevision: "schedule-1", ScheduleSegmentStart: 60, DuePlanSetDigest: "due-1",
	}
	primaryRef := execution.LogicalQueryRef(primary.QueryRevision)
	auxiliaryRef := execution.LogicalQueryRef(auxiliary.QueryRevision)
	fact := execution.FrozenSlotContractFact{
		Contract: contractRef,
		DuePlans: []execution.DuePlan{{Identity: plan}},
		Requirements: []execution.DataRequirement{
			{RequirementID: "primary", LogicalQueryRef: primaryRef},
			{RequirementID: "history", LogicalQueryRef: auxiliaryRef},
		},
	}
	resolver, err := newProductionFrozenExecution(
		&fakeFrozenCatalog{schedule: productionFrozenSchedule(contractRef, plan), fact: fact},
		&fakeProductionCatalogRepository{snapshot: controlplane.PublishedSnapshot{
			Publication: controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1},
			QueryGroups: []controlplane.QueryGroup{{
				Identity: "query-group-1", QueryPlan: primary,
				Plans: []controlplane.FrozenPlan{{
					Identity: plan,
					QueryPlans: map[execution.LogicalQueryRef]execution.QueryPlanFacts{
						primaryRef: primary, auxiliaryRef: auxiliary,
					},
				}},
			}},
		}},
		func() time.Time { return time.UnixMilli(100_000) },
	)
	if err != nil {
		t.Fatal(err)
	}

	frozen, err := resolver.ResolveFrozenPlan(context.Background(), contractRef)
	if err != nil {
		t.Fatalf("ResolveFrozenPlan() error=%v", err)
	}
	if len(frozen.QueryFacts) != 2 || frozen.QueryFacts[primaryRef].QueryRevision != primary.QueryRevision ||
		frozen.QueryFacts[auxiliaryRef].QueryRevision != auxiliary.QueryRevision {
		t.Fatalf("resolved query facts=%+v", frozen.QueryFacts)
	}

	delete(resolver.repository.(*fakeProductionCatalogRepository).snapshot.QueryGroups[0].Plans[0].QueryPlans, auxiliaryRef)
	if _, err := resolver.ResolveFrozenPlan(context.Background(), contractRef); !errors.Is(err, access.ErrFrozenQueryPlanUnavailable) {
		t.Fatalf("ResolveFrozenPlan(missing auxiliary facts) error=%v", err)
	}
}

func productionFrozenSchedule(
	contractRef execution.FrozenExecutionContractRef,
	plan execution.PlanIdentity,
) execution.FrozenQueryGroupSchedule {
	return execution.FrozenQueryGroupSchedule{
		Segment: execution.ScheduleSegmentFact{
			Publication: execution.SnapshotPublicationRef{SnapshotRevision: contractRef.SnapshotRevision, PublicationEpoch: 1},
			QueryGroup:  contractRef.Slot.QueryGroup, QueryRevision: contractRef.QueryRevision,
			ScheduleRevision: contractRef.ScheduleRevision, Start: contractRef.ScheduleSegmentStart,
		},
		Plans: []execution.FrozenPlanSchedule{{Identity: plan, ScheduleRevision: "plan-schedule-1",
			Spec: execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Timezone: "UTC"}}},
	}
}

func productionQueryFacts(t *testing.T, metricMerge string) execution.QueryPlanFacts {
	t.Helper()
	facts, err := execution.BuildQueryPlanFacts(execution.QueryPlanFacts{
		Provider: execution.ProviderUQ, ProviderRouteRef: "uq-main", TenantID: "tenant-a", BusinessID: "2", SpaceScope: "bkcc__2",
		QueryList: []execution.QueryClause{{DataSource: "bkmonitor", TableID: "system.env", FieldName: "uptime",
			ReferenceName: "a", Driver: "influxdb", TimeField: "time"}},
		MetricMerge: metricMerge, StepMillis: 60_000, AlignmentMillis: 60_000, Timezone: "UTC",
		Normalization: execution.DatasetNormalizationSpec{
			DatasetContract: contract.DatasetContractV2{SchemaDigest: strings.Repeat("a", 64), NormalizationDigest: strings.Repeat("b", 64),
				IdentityFields: []string{"host"}, SourceTimeField: "_time", ReceivedTimeField: "_received_time"},
			SourceTimeUnit: execution.TimeUnitMillisecond, CanonicalSourceTimeUnit: execution.TimeUnitSecond,
			SeriesIdentityMode: execution.SeriesIdentityUQGroupKeysValuesV1, GroupKeyRule: execution.GroupKeyStripTableSuffixV1,
			ValueSelectionMode: execution.ValueSelectionResultOrFirstReferenceV1, CanonicalValueField: "value",
			ReceivedTimeMode: execution.ReceivedTimeProviderReceivedAt, Version: "uq-threshold-normalization-v1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func TestG4CatalogFrozenRequirementsReachProductionAccess(t *testing.T) {
	tests := []struct {
		name         string
		kind         string
		metric       string
		table        string
		dimensions   []string
		config       any
		wantDatasets []execution.DatasetName
		wantQueries  int
	}{
		{name: "SimpleRingRatio", kind: strategy.DetectorKindSimpleRingRatio, metric: "usage", table: "system.cpu",
			dimensions: []string{"host"}, config: map[string]any{"floor": 50, "ceil": nil},
			wantDatasets: []execution.DatasetName{"primary", "previous"}, wantQueries: 2},
		{name: "OsRestart", kind: strategy.DetectorKindOsRestart, metric: "uptime", table: "system.env",
			dimensions: []string{"bk_target_cloud_id", "bk_target_ip"}, config: map[string]any{},
			wantDatasets: []execution.DatasetName{"primary", "uptime_history"}, wantQueries: 2},
		{name: "Threshold", kind: strategy.DetectorKindThreshold, metric: "usage", table: "system.cpu",
			dimensions: []string{"host"}, config: [][]map[string]any{{{"method": "gte", "threshold": 80}}},
			wantDatasets: []execution.DatasetName{"primary"}, wantQueries: 1},
	}
	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			catalog := productionG4Catalog(t, int64(500+index), test.kind, test.metric, test.table, test.dimensions, test.config)
			group := catalog.QueryGroups[0]
			fact, schedule := productionFrozenFactFromCatalog(t, catalog)
			resolver, err := newProductionFrozenExecution(
				&fakeFrozenCatalog{schedule: schedule, fact: fact},
				&fakeProductionCatalogRepository{snapshot: controlplane.PublishedSnapshot{
					Publication: controlplane.SnapshotPublicationRef{SnapshotRevision: fact.Contract.SnapshotRevision, PublicationEpoch: 1},
					QueryGroups: catalog.QueryGroups,
				}},
				func() time.Time { return time.UnixMilli(int64(fact.Contract.Slot.EvaluationTime) * 1000) },
			)
			if err != nil {
				t.Fatal(err)
			}
			frozen, err := resolver.ResolveFrozenPlan(context.Background(), fact.Contract)
			if err != nil {
				t.Fatalf("ResolveFrozenPlan() error=%v", err)
			}
			if test.kind == strategy.DetectorKindThreshold {
				if len(frozen.Requirements[0].InputProjection.ValueFields) != 0 {
					t.Fatal("expected legacy RequiredColumns contract")
				}
			}
			prepared, err := access.Prepare(fact.Contract, frozen, time.Second)
			if err != nil {
				t.Fatalf("Prepare() error=%v", err)
			}
			preparedAgain, err := access.Prepare(fact.Contract, frozen, time.Second)
			if err != nil || !reflect.DeepEqual(prepared, preparedAgain) {
				t.Fatalf("Prepare() is not stable: first=%+v second=%+v error=%v", prepared, preparedAgain, err)
			}
			datasets := make([]execution.DatasetName, len(frozen.Requirements))
			for requirementIndex, requirement := range frozen.Requirements {
				datasets[requirementIndex] = requirement.DatasetName
				if strings.HasPrefix(string(datasets[requirementIndex]), "primary:") {
					datasets[requirementIndex] = "primary"
				}
				facts, exists := frozen.QueryFacts[requirement.LogicalQueryRef]
				if !exists || execution.LogicalQueryRef(facts.QueryRevision) != requirement.LogicalQueryRef {
					t.Fatalf("requirement has no exact frozen query facts: requirement=%+v facts=%+v", requirement, frozen.QueryFacts)
				}
			}
			if !reflect.DeepEqual(datasets, test.wantDatasets) || len(prepared.Queries) != test.wantQueries ||
				len(prepared.Header.RequiredPhysicalQueries) != test.wantQueries ||
				fact.Contract.QueryRevision != group.QueryPlan.QueryRevision {
				t.Fatalf("datasets/queries/refs=%v/%d/%+v, want %v/%d", datasets, len(prepared.Queries),
					prepared.Header.RequiredPhysicalQueries, test.wantDatasets, test.wantQueries)
			}
		})
	}
}

func productionG4Catalog(
	t *testing.T,
	id int64,
	kind string,
	metric string,
	table string,
	dimensions []string,
	algorithmConfig any,
) controlplane.Catalog {
	t.Helper()
	accessBKData := true
	planner, err := controlplane.NewLegacyPrimaryQueryCompiler("uq-primary-v1", "UTC", controlplane.LegacyQueryRuntimeFacts{
		AccessBKData: &accessBKData, BKDataCMDBLevelTables: []string{},
		SystemDiskFilter:    controlplane.LegacyRuntimeFilterFact{FieldName: "device_type", Values: []string{"iso9660"}},
		SystemNetworkFilter: controlplane.LegacyRuntimeFilterFact{FieldName: "device_name", Values: []string{"lo"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	queryConfig := map[string]any{
		"data_source_label": "bk_monitor", "data_type_label": "time_series", "metric_field": metric,
		"alias": "a", "agg_dimension": dimensions, "agg_method": "MAX", "agg_interval": 60,
		"result_table_id": table,
	}
	item := map[string]any{
		"id": 1, "query_md5": "query-md5", "expression": "a", "unit": "",
		"query_configs": []any{queryConfig},
		"algorithms":    []any{map[string]any{"level": 1, "type": kind, "config": algorithmConfig}},
	}
	if kind == strategy.DetectorKindOsRestart {
		queryConfig["metric_id"] = "bk_monitor.os_restart"
		item["functions"] = []any{map[string]any{"id": "abs", "params": []any{}}}
	}
	document, err := json.Marshal(map[string]any{
		"id": id, "bk_biz_id": 2, "update_time": 1, "items": []any{item},
		"detects": []any{map[string]any{
			"level": 1, "priority": 1, "connector": "and",
			"trigger_config": map[string]any{"count": 1, "check_window": 1},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := controlplane.BuildCatalog(context.Background(), controlplane.BuildRequest{
		Strategies: []controlplane.SourceStrategy{{
			SourceID: strconv.FormatInt(id, 10), Document: document,
			Identity: controlplane.SourceIdentity{TenantID: "tenant-a", BusinessID: "2", SpaceScope: "bkcc__2"},
		}},
		Planner: planner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.QueryGroups) != 1 || len(catalog.QueryGroups[0].Plans) != 1 {
		t.Fatalf("catalog=%+v", catalog)
	}
	return catalog
}

func productionFrozenFactFromCatalog(
	t *testing.T,
	catalog controlplane.Catalog,
) (execution.FrozenSlotContractFact, execution.FrozenQueryGroupSchedule) {
	t.Helper()
	group := catalog.QueryGroups[0]
	plan := group.Plans[0]
	compiler, err := strategy.NewCompiler(strategy.NewDefaultAlgorithmCompilerRegistry(), strategy.Limits{
		MaxPlanBytes: 64 << 10, MaxLevelsPerPlan: 8, MaxAlgorithmsPerLevel: 8, MaxGroupsPerAlgorithm: 16,
		MaxConditionsPerAlgorithm: 64, MaxASTNodesPerLevel: 256, MaxTriggerWindowSize: 4096,
		MaxRecoveryConsecutiveWindows: 4096, MaxRequiredHistoryPoints: 4096, MaxTriggerComputeCost: 1 << 20,
		MaxCompiledPlanBytes: 64 << 10, MaxCacheEntries: 8, MaxCacheBytes: 4 << 20,
		NegativeCacheTTL: time.Minute, BudgetRevision: "g4-production-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	compiledResult, err := compiler.Compile(context.Background(), strategy.CompileRequest{
		Plan: plan.Plan, DatasetContract: group.QueryPlan.Normalization.DatasetContract,
		StateSemantics: strategy.StateSemantics{
			StateSchemaVersion: "state-v1", CodecSemanticsVersion: "codec-v1",
			IdentitySchemaDigest: strings.Repeat("c", 64), SourceTimeSemanticsVersion: "seconds-v1",
			HistoryCellSemanticsVersion: "history-v1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	compiled, ok := compiledResult.Plan()
	if !ok {
		t.Fatalf("compiled plan terminal=%+v", compiledResult.PlanTerminal())
	}
	evaluationTime := execution.EvaluationTime(1_700_124_000)
	due := execution.DuePlan{
		Identity: plan.Identity, CompiledPlan: compiled, StateGeneration: "state-v1", StateApplyEpoch: 1,
		ScheduleRevision: plan.ScheduleRevision, ScheduleSpec: plan.ScheduleSpec,
		CompletionDeadlineUnixMilli: (int64(evaluationTime) + plan.ScheduleSpec.EvaluationIntervalSeconds) * 1000,
	}
	requirements := make([]execution.DataRequirement, 0, len(plan.RequirementTemplates))
	for _, template := range plan.RequirementTemplates {
		requirements = append(requirements, template.Bind(execution.DataRequirementConsumer{
			Consumer:                  execution.ConsumerRef{Plan: plan.Identity, LevelID: template.ConsumerLevelID, HasLevel: true},
			ConsumerDeadlineUnixMilli: due.CompletionDeadlineUnixMilli, DownstreamExecutionReserveMilliSec: 5_000,
		}))
	}
	if len(requirements) == 0 {
		window := int64(compiled.EvaluationSemantics().QueryWindow)
		identity, err := contract.DeriveCanonicalDigestV2("alarmd-primary-requirement-v1", struct {
			QueryRevision execution.QueryRevision `json:"query_revision"`
			WindowSeconds int64                   `json:"window_seconds"`
		}{group.QueryPlan.QueryRevision, window})
		if err != nil {
			t.Fatal(err)
		}
		columns := append([]string{"value"}, group.QueryPlan.Normalization.DatasetContract.IdentityFields...)
		sort.Strings(columns)
		requirements = append(requirements, execution.DataRequirement{
			RequirementID: execution.RequirementID(identity), DatasetName: execution.DatasetName("primary:" + identity),
			Role: execution.InputRolePrimary, LogicalQueryRef: execution.LogicalQueryRef(group.QueryPlan.QueryRevision),
			RelativeWindow: execution.RelativeQueryWindow{StartOffsetSeconds: -window, EndOffsetSeconds: 0, HalfOpen: true},
			StepMillis:     group.QueryPlan.StepMillis, AlignmentMillis: group.QueryPlan.AlignmentMillis,
			ResultWindowPolicy: execution.ResultWindowExactHalfOpen, ReadinessClass: execution.ReadinessEager,
			RequiredColumns: columns,
			Consumers: []execution.DataRequirementConsumer{{
				Consumer: execution.ConsumerRef{Plan: plan.Identity}, ConsumerDeadlineUnixMilli: due.CompletionDeadlineUnixMilli,
				DownstreamExecutionReserveMilliSec: 5_000,
			}},
		})
	}
	dueDigest, err := execution.DeriveDuePlanSetDigest([]execution.DuePlan{due}, requirements)
	if err != nil {
		t.Fatal(err)
	}
	contractRef := execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: group.Identity, EvaluationTime: evaluationTime},
		SnapshotRevision: "snapshot-g4", QueryRevision: group.QueryPlan.QueryRevision,
		ScheduleRevision: group.ScheduleRevision, ScheduleSegmentStart: evaluationTime - 60,
		DuePlanSetDigest: dueDigest,
	}
	schedule := execution.FrozenQueryGroupSchedule{
		Segment: execution.ScheduleSegmentFact{
			Publication: execution.SnapshotPublicationRef{SnapshotRevision: contractRef.SnapshotRevision, PublicationEpoch: 1},
			QueryGroup:  group.Identity, QueryRevision: group.QueryPlan.QueryRevision,
			ScheduleRevision: group.ScheduleRevision, Start: contractRef.ScheduleSegmentStart,
		},
		Plans: []execution.FrozenPlanSchedule{{Identity: plan.Identity, ScheduleRevision: plan.ScheduleRevision, Spec: plan.ScheduleSpec}},
	}
	fact := execution.FrozenSlotContractFact{Contract: contractRef, DuePlans: []execution.DuePlan{due}, Requirements: requirements}
	if err := fact.Validate(execution.FreezeSlotContractRequest{
		QueryGroup: group.Identity, ScheduleRevision: group.ScheduleRevision, ScheduleSegmentStart: contractRef.ScheduleSegmentStart,
		EvaluationTime: evaluationTime, DuePlans: schedule.DuePlanRefs(evaluationTime),
	}); err != nil {
		t.Fatalf("frozen fact invalid: %v", err)
	}
	return fact, schedule
}

func TestProductionFrozenExecutionSkipsExpiredNormalSlotWithoutRecoveryPermit(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant-a", BusinessID: "2", StrategyID: "1001"}
	spec := execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Alignment: 0, Timezone: "UTC"}
	planRevision, err := execution.DerivePlanScheduleRevision(spec)
	if err != nil {
		t.Fatal(err)
	}
	schedulePlan := execution.FrozenPlanSchedule{Identity: plan, ScheduleRevision: planRevision, Spec: spec}
	scheduleRevision, err := execution.DeriveQueryGroupScheduleRevision([]execution.FrozenPlanSchedule{schedulePlan})
	if err != nil {
		t.Fatal(err)
	}
	contractRef := execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: "query-group-1", EvaluationTime: 120},
		SnapshotRevision: "snapshot-1", QueryRevision: "query-1", ScheduleRevision: scheduleRevision,
		ScheduleSegmentStart: 60, DuePlanSetDigest: "due-1",
	}
	catalog := &fakeFrozenCatalog{
		schedule: execution.FrozenQueryGroupSchedule{Segment: execution.ScheduleSegmentFact{
			Publication: execution.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1},
			QueryGroup:  "query-group-1", QueryRevision: "query-1", ScheduleRevision: scheduleRevision, Start: 60,
		}, Plans: []execution.FrozenPlanSchedule{schedulePlan}},
		fact: execution.FrozenSlotContractFact{
			Contract: contractRef,
			DuePlans: []execution.DuePlan{{
				Identity: plan, ScheduleRevision: planRevision, ScheduleSpec: spec,
				CompletionDeadlineUnixMilli: 180_000,
			}},
			Requirements: []execution.DataRequirement{
				{Consumers: []execution.DataRequirementConsumer{{
					Consumer: execution.ConsumerRef{Plan: plan}, ConsumerDeadlineUnixMilli: 180_000,
					DownstreamExecutionReserveMilliSec: 2_000,
				}}},
				{Consumers: []execution.DataRequirementConsumer{{
					Consumer: execution.ConsumerRef{Plan: plan}, ConsumerDeadlineUnixMilli: 180_000,
					DownstreamExecutionReserveMilliSec: 5_000,
				}}},
			},
		},
	}
	repository := &fakeProductionCatalogRepository{snapshot: controlplane.PublishedSnapshot{
		Publication: controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1},
		QueryGroups: []controlplane.QueryGroup{{
			Identity: "query-group-1", QueryPlan: execution.QueryPlanFacts{QueryRevision: "query-1"},
		}},
	}}
	now := time.UnixMilli(175_000)
	resolver, err := newProductionFrozenExecution(catalog, repository, func() time.Time {
		return now
	})
	if err != nil {
		t.Fatal(err)
	}
	request := productionRequest(catalog.fact, execution.OperationNormal)
	finalization, err := resolver.ResolveFinalization(context.Background(), request)
	if err != nil {
		t.Fatalf("ResolveFinalization() error = %v", err)
	}
	if finalization.Mode != execution.FinalizationQueryRequired {
		t.Fatalf("ResolveFinalization() = %+v", finalization)
	}
	if err := finalization.Validate(request); err != nil {
		t.Fatalf("ResolveFinalization() produced invalid finalization: %v", err)
	}
	// A Slot the Runner gave up for its share is finalized without a query,
	// under GAP_SKIPPED and named by its cause, on any operation.
	for _, operation := range []execution.Operation{execution.OperationNormal, execution.OperationRetry} {
		shared := request
		shared.Operation, shared.ShareExceeded = operation, true
		finalization, err = resolver.ResolveFinalization(context.Background(), shared)
		if err != nil || finalization.Mode != execution.FinalizationGapSkipped ||
			finalization.ReasonCode != execution.ReasonCode(contract.ReasonGapSkipped) ||
			finalization.Cause != execution.CauseResourceShareExceeded || !finalization.Targets.Equal(shared.DuePlanTargets) {
			t.Fatalf("ResolveFinalization(share exceeded, %s) = %+v, %v", operation, finalization, err)
		}
		if err := finalization.Validate(shared); err != nil {
			t.Fatalf("ResolveFinalization(share exceeded, %s) produced invalid finalization: %v", operation, err)
		}
	}
	request.ReplayExpired = true
	finalization, err = resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationGapSkipped ||
		finalization.ReasonCode != execution.ReasonCode(contract.ReasonGapSkipped) ||
		!finalization.Targets.Equal(request.DuePlanTargets) {
		t.Fatalf("ResolveFinalization(replay distance expired) = %+v, %v", finalization, err)
	}
	if err := finalization.Validate(request); err != nil {
		t.Fatalf("ResolveFinalization(replay distance expired) produced invalid finalization: %v", err)
	}
	now = time.UnixMilli(request.RecoveryUntilUnixMilli)
	finalization, err = resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationSnapshotUnavailable ||
		finalization.ReasonCode != execution.ReasonCode(contract.ReasonSnapshotUnavailable) {
		t.Fatalf("ResolveFinalization(after recovery deadline) = %+v, %v", finalization, err)
	}
	request.ReplayExpired = false

	// recovery_until closes Query for every operation. The operation label cannot
	// reopen an expired frozen Slot.
	for _, operation := range []execution.Operation{
		execution.OperationRetry,
		execution.OperationReplay,
		execution.OperationProbe,
	} {
		request.Operation = operation
		finalization, err = resolver.ResolveFinalization(context.Background(), request)
		if err != nil || finalization.Mode != execution.FinalizationSnapshotUnavailable ||
			finalization.ReasonCode != execution.ReasonCode(contract.ReasonSnapshotUnavailable) {
			t.Fatalf("ResolveFinalization(%s) = %+v, %v", operation, finalization, err)
		}
	}

	request.Operation = execution.OperationNormal
	now = time.UnixMilli(request.RecoveryUntilUnixMilli - 1)
	for _, test := range []struct {
		name         string
		requirements []execution.DataRequirement
	}{
		{name: "no consumer"},
		{name: "reserve consumes deadline", requirements: []execution.DataRequirement{{
			Consumers: []execution.DataRequirementConsumer{{
				Consumer: execution.ConsumerRef{Plan: plan}, ConsumerDeadlineUnixMilli: 5_000,
				DownstreamExecutionReserveMilliSec: 5_000,
			}},
		}}},
		{name: "non-positive reserve", requirements: []execution.DataRequirement{{
			Consumers: []execution.DataRequirementConsumer{{
				Consumer: execution.ConsumerRef{Plan: plan}, ConsumerDeadlineUnixMilli: 5_000,
			}},
		}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalog.fact.Requirements = test.requirements
			_, err := resolver.ResolveFinalization(context.Background(), request)
			if err == nil || !strings.Contains(err.Error(), "frozen contract query deadline") {
				t.Fatalf("ResolveFinalization(invalid frozen contract) error = %v", err)
			}
		})
	}
}

func TestProductionFrozenExecutionUsesRequestFactsWhenSnapshotDisappearsAfterFreeze(t *testing.T) {
	catalog, resolver, request := productionFinalizationFixture(t)
	catalog.readErr = controlplane.ErrSnapshotUnavailable

	finalization, err := resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationSnapshotRetry ||
		finalization.ReasonCode != execution.ReasonCode(contract.ReasonSnapshotRetryPending) {
		t.Fatalf("ResolveFinalization(snapshot unavailable) = (%+v, %v)", finalization, err)
	}
	request.ReplayExpired = true
	finalization, err = resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationGapSkipped ||
		!finalization.Targets.Equal(request.DuePlanTargets) {
		t.Fatalf("ResolveFinalization(distance expired with Snapshot unavailable) = (%+v, %v)", finalization, err)
	}
	request.ReplayExpired = false
	resolver.now = func() time.Time { return time.UnixMilli(request.RecoveryUntilUnixMilli) }
	finalization, err = resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationSnapshotUnavailable ||
		!finalization.Targets.Equal(request.DuePlanTargets) {
		t.Fatalf("ResolveFinalization(expired snapshot unavailable) = (%+v, %v)", finalization, err)
	}
	finalization.Targets.Plans[0].StrategyID = "mutated"
	if request.DuePlanTargets.Plans[0].StrategyID == "mutated" {
		t.Fatal("query-free finalization aliases request frozen targets")
	}
}

func TestProductionFrozenExecutionExpiredValidProjectionDoesNotRefreeze(t *testing.T) {
	catalog, resolver, request := productionFinalizationFixture(t)
	resolver.now = func() time.Time { return time.UnixMilli(request.RecoveryUntilUnixMilli) }

	finalization, err := resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationSnapshotUnavailable ||
		finalization.ReasonCode != execution.ReasonCode(contract.ReasonSnapshotUnavailable) ||
		!finalization.Targets.Equal(request.DuePlanTargets) {
		t.Fatalf("ResolveFinalization(expired valid projection) = (%+v, %v)", finalization, err)
	}
	if catalog.readCalls != 0 || catalog.freezeCalls != 0 {
		t.Fatalf("expired valid projection catalog reads=%d freezes=%d, want 0/0", catalog.readCalls, catalog.freezeCalls)
	}
}

func TestProductionFrozenExecutionExpiredShortcutKeepsRequestValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*execution.SlotExecutionRequest)
	}{
		{name: "missing exact targets", mutate: func(request *execution.SlotExecutionRequest) {
			request.DuePlanTargets = execution.FrozenDuePlanTargets{}
		}},
		{name: "invalid keep boundary", mutate: func(request *execution.SlotExecutionRequest) {
			request.KeepUntilUnixMilli = request.RecoveryUntilUnixMilli
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			catalog, resolver, request := productionFinalizationFixture(t)
			test.mutate(&request)
			resolver.now = func() time.Time { return time.UnixMilli(request.RecoveryUntilUnixMilli) }
			if _, err := resolver.ResolveFinalization(context.Background(), request); err == nil {
				t.Fatal("ResolveFinalization(invalid expired request) error = nil")
			}
			if catalog.readCalls != 0 || catalog.freezeCalls != 0 {
				t.Fatalf("invalid request catalog reads=%d freezes=%d, want 0/0", catalog.readCalls, catalog.freezeCalls)
			}
		})
	}
}

func TestProductionFrozenExecutionUnexpiredRequestStillRefreezes(t *testing.T) {
	catalog, resolver, request := productionFinalizationFixture(t)
	finalization, err := resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationQueryRequired {
		t.Fatalf("ResolveFinalization(unexpired) = (%+v, %v)", finalization, err)
	}
	if catalog.readCalls != 1 || catalog.freezeCalls != 1 {
		t.Fatalf("unexpired catalog reads=%d freezes=%d, want 1/1", catalog.readCalls, catalog.freezeCalls)
	}
}

func TestProductionFrozenExecutionSeparatesTransportRetryFromPersistedCorruption(t *testing.T) {
	catalog, resolver, request := productionFinalizationFixture(t)
	catalog.readErr = errors.New("redis timeout")
	finalization, err := resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationSnapshotRetry ||
		finalization.ReasonCode != execution.ReasonCode(contract.ReasonSnapshotRetryPending) {
		t.Fatalf("ResolveFinalization(transport) = (%+v, %v)", finalization, err)
	}
	resolver.now = func() time.Time { return time.UnixMilli(request.RecoveryUntilUnixMilli) }
	finalization, err = resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationSnapshotUnavailable ||
		finalization.ReasonCode != execution.ReasonCode(contract.ReasonSnapshotUnavailable) ||
		!finalization.Targets.Equal(request.DuePlanTargets) {
		t.Fatalf("ResolveFinalization(expired transport) = (%+v, %v)", finalization, err)
	}
	catalog.readErr = &controlplane.PersistedSnapshotCorruptError{Err: errors.New("bad digest")}
	finalization, err = resolver.ResolveFinalization(context.Background(), request)
	if err != nil || finalization.Mode != execution.FinalizationSnapshotUnavailable ||
		!finalization.Targets.Equal(request.DuePlanTargets) {
		t.Fatalf("ResolveFinalization(corrupt) = (%+v, %v)", finalization, err)
	}
}

func TestPhaseTwoSnapshotMinimumRetentionUsesExistingRecoveryAndOwnershipParameters(t *testing.T) {
	cfg := validGoAccessRuntimeConfig()
	offset := 55 * time.Second
	want := cfg.PhaseTwo.Ownership.ControlLeaderTTL.Duration() + 2*cfg.PhaseTwo.Control.RefreshInterval.Duration() +
		offset + cfg.PhaseTwo.Scheduler.MaxReplayAge.Duration() + phaseTwoPostRecoveryTerminalDelay(cfg)
	if got := phaseTwoSnapshotMinimumRetention(cfg, offset); got != want {
		t.Fatalf("phaseTwoSnapshotMinimumRetention()=%s, want %s", got, want)
	}
}

func TestPhaseTwoCatalogRetentionAdmissionUsesTheCandidatesOwnScheduleOffset(t *testing.T) {
	cfg := validGoAccessRuntimeConfig()
	catalog := controlplane.Catalog{QueryGroups: []controlplane.QueryGroup{{Plans: []controlplane.FrozenPlan{{
		ScheduleSpec: execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Timezone: "UTC"},
	}}}}}
	admitted, err := phaseTwoCatalogRetentionAdmission(cfg)(catalog)
	if err != nil || len(admitted.QueryGroups) != 1 {
		t.Fatalf("admission(default) = (%+v, %v), want the Plan kept", admitted.QueryGroups, err)
	}
	// The candidate's own schedule offset decides whether it fits. The only
	// Plan that does not is one whose frozen Slot would need its content kept
	// past the state store's own ceiling; everything short of that is given
	// the retention it needs.
	beyond := controlplane.Catalog{QueryGroups: []controlplane.QueryGroup{{Plans: []controlplane.FrozenPlan{{
		ScheduleSpec: execution.ScheduleSpec{
			EvaluationIntervalSeconds: int64(phaseTwoObjectRetentionLimit(cfg)/time.Second) + 60, Timezone: "UTC"},
	}}}}}
	admitted, err = phaseTwoCatalogRetentionAdmission(cfg)(beyond)
	if err != nil {
		t.Fatalf("admission(beyond) error = %v, want the Plan withheld rather than the round refused", err)
	}
	if len(admitted.QueryGroups) != 0 || len(admitted.Dispositions) != 1 {
		t.Fatalf("admission(beyond) = groups %+v dispositions %+v, want the Plan withheld",
			admitted.QueryGroups, admitted.Dispositions)
	}
}

func TestProductionFrozenExecutionRejectsChangedRefrozenExecutionFacts(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*execution.FrozenSlotContractFact)
	}{
		{name: "exact target set", mutate: func(fact *execution.FrozenSlotContractFact) {
			fact.DuePlans[0].Identity.StrategyID = "changed"
			fact.Requirements[0].Consumers[0].Consumer.Plan = fact.DuePlans[0].Identity
		}},
		{name: "earliest query deadline", mutate: func(fact *execution.FrozenSlotContractFact) {
			fact.Requirements[0].Consumers[0].DownstreamExecutionReserveMilliSec++
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			catalog, resolver, request := productionFinalizationFixture(t)
			test.mutate(&catalog.fact)
			if _, err := resolver.ResolveFinalization(context.Background(), request); err == nil ||
				!strings.Contains(err.Error(), "re-frozen execution facts differ") {
				t.Fatalf("ResolveFinalization(changed facts) error = %v", err)
			}
		})
	}
}

func productionFinalizationFixture(t *testing.T) (*fakeFrozenCatalog, *productionFrozenExecution, execution.SlotExecutionRequest) {
	t.Helper()
	plan := execution.PlanIdentity{TenantID: "tenant-a", BusinessID: "2", StrategyID: "1001"}
	spec := execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Alignment: 0, Timezone: "UTC"}
	planRevision, err := execution.DerivePlanScheduleRevision(spec)
	if err != nil {
		t.Fatal(err)
	}
	schedulePlan := execution.FrozenPlanSchedule{Identity: plan, ScheduleRevision: planRevision, Spec: spec}
	scheduleRevision, err := execution.DeriveQueryGroupScheduleRevision([]execution.FrozenPlanSchedule{schedulePlan})
	if err != nil {
		t.Fatal(err)
	}
	contractRef := execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: "query-group-1", EvaluationTime: 120},
		SnapshotRevision: "snapshot-1", QueryRevision: "query-1", ScheduleRevision: scheduleRevision,
		ScheduleSegmentStart: 60, DuePlanSetDigest: "due-1",
	}
	catalog := &fakeFrozenCatalog{
		schedule: execution.FrozenQueryGroupSchedule{Segment: execution.ScheduleSegmentFact{
			Publication: execution.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1},
			QueryGroup:  "query-group-1", QueryRevision: "query-1", ScheduleRevision: scheduleRevision, Start: 60,
		}, Plans: []execution.FrozenPlanSchedule{schedulePlan}},
		fact: execution.FrozenSlotContractFact{
			Contract: contractRef,
			DuePlans: []execution.DuePlan{{Identity: plan, ScheduleRevision: planRevision, ScheduleSpec: spec, CompletionDeadlineUnixMilli: 180_000}},
			Requirements: []execution.DataRequirement{{Consumers: []execution.DataRequirementConsumer{{
				Consumer: execution.ConsumerRef{Plan: plan}, ConsumerDeadlineUnixMilli: 180_000,
				DownstreamExecutionReserveMilliSec: 5_000,
			}}}},
		},
	}
	resolver, err := newProductionFrozenExecution(catalog, &fakeProductionCatalogRepository{}, func() time.Time {
		return time.UnixMilli(174_999)
	})
	if err != nil {
		t.Fatal(err)
	}
	return catalog, resolver, productionRequest(catalog.fact, execution.OperationNormal)
}

type fakeFrozenCatalog struct {
	schedule    execution.FrozenQueryGroupSchedule
	fact        execution.FrozenSlotContractFact
	request     execution.FreezeSlotContractRequest
	readErr     error
	freezeErr   error
	readCalls   int
	freezeCalls int
	// peekCalls is the contracts sealed as a peek seals them (PeekSlotContractFact), apart from freezeCalls.
	peekCalls int
}

func (catalog *fakeFrozenCatalog) PeekSlotContractFact(_ context.Context, request execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error) {
	catalog.peekCalls++
	catalog.request = request
	if catalog.freezeErr != nil {
		return execution.FrozenSlotContractFact{}, catalog.freezeErr
	}
	return catalog.fact, nil
}

func (catalog *fakeFrozenCatalog) ReadFrozenSchedule(
	context.Context,
	execution.QueryGroupIdentity,
	execution.EvaluationTime,
) (execution.FrozenQueryGroupSchedule, error) {
	catalog.readCalls++
	if catalog.readErr != nil {
		return execution.FrozenQueryGroupSchedule{}, catalog.readErr
	}
	return catalog.schedule, nil
}

func (catalog *fakeFrozenCatalog) FreezeSlotContract(
	_ context.Context,
	request execution.FreezeSlotContractRequest,
) (execution.FrozenSlotContractFact, error) {
	catalog.freezeCalls++
	catalog.request = request
	if catalog.freezeErr != nil {
		return execution.FrozenSlotContractFact{}, catalog.freezeErr
	}
	return catalog.fact, nil
}

var _ access.FrozenPlanSource = (*productionFrozenExecution)(nil)
var _ execution.QueryFreeFinalizationSource = (*productionFrozenExecution)(nil)

// A follower tick loads the active set and, first, steps the reconciler's
// catalog memory down: a process on this path is not the Leader, and what
// it published in an earlier term is not its to answer strategy lookups
// from.
func TestProductionPhaseTwoControlLoadsAllActiveQueryGroups(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1}
	repository := &fakeProductionCatalogRepository{
		activation: controlplane.ActivationState{RecordRevision: 1, Current: publication},
		snapshot: controlplane.PublishedSnapshot{Publication: publication, QueryGroups: []controlplane.QueryGroup{
			{Identity: "query-group-2"}, {Identity: "query-group-1"},
		}},
	}
	reconciler := &fakeSourceReconciler{}
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: reconciler,
		Activator: &fakeInitialScheduleActivator{}, Repository: repository, Schedules: &fakeScheduleProjection{},
		Progress: &fakeProductionProgressReader{},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := control.LoadActive(context.Background())
	if err != nil || result.Status != phaseTwoControlHealthy ||
		!reflect.DeepEqual(result.QueryGroups, []execution.QueryGroupIdentity{"query-group-1", "query-group-2"}) {
		t.Fatalf("LoadActive() = %#v, %v", result, err)
	}
	if reconciler.stepDowns != 1 || reconciler.calls != 0 {
		t.Fatalf("a follower tick stepped the reconciler down %d times and refreshed %d times, want 1 and 0", reconciler.stepDowns, reconciler.calls)
	}
}

func TestProductionPhaseTwoControlDrainsRetiredQueryGroupBeforeRemovingIt(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-new", PublicationEpoch: 2}
	boundary := execution.EvaluationTime(90)
	retired := execution.QueryGroupIdentity("query-group-old")
	repository := &fakeProductionCatalogRepository{
		activation: controlplane.ActivationState{RecordRevision: 2, Current: publication,
			Draining: []controlplane.DrainingQueryGroup{{QueryGroup: retired, RetiredBoundary: boundary}}},
		snapshot: controlplane.PublishedSnapshot{Publication: publication,
			QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-new"}}},
	}
	schedules := &fakeScheduleProjection{
		initial: map[execution.QueryGroupIdentity]execution.FrozenQueryGroupSchedule{
			retired: schedulerScheduleForProductionControl(t, retired, 60, 60, &boundary),
		},
		retired: map[execution.QueryGroupIdentity]execution.EvaluationTime{retired: boundary},
	}
	progress := &fakeProductionProgressReader{byGroup: map[execution.QueryGroupIdentity]execution.ProgressLoadResult{
		retired: {Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{
			Identity: execution.ProgressIdentity{QueryGroup: retired}, NextSlot: 60,
		}},
	}}
	var observations []observability.Observation
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: &fakeSourceReconciler{},
		Activator: &fakeInitialScheduleActivator{}, Repository: repository, Schedules: schedules, Progress: progress,
		Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := control.LoadActive(context.Background())
	if err != nil || !reflect.DeepEqual(result.QueryGroups, []execution.QueryGroupIdentity{"query-group-new", retired}) {
		t.Fatalf("draining active projection=(%#v,%v)", result, err)
	}
	if len(observations) != 1 || observations[0].DrainingQG == nil || observations[0].DrainingQG.Total != 1 ||
		observations[0].DrainingQG.Undrained != 1 || observations[0].DrainingQG.Isolated != 0 ||
		len(observations[0].DrainingQG.Samples) != 1 ||
		observations[0].DrainingQG.Samples[0].QueryGroupKey != string(retired) ||
		observations[0].DrainingQG.Samples[0].RetiredBoundary != int64(boundary) ||
		observations[0].DrainingQG.Samples[0].NextSlot != 60 ||
		observations[0].DrainingQG.Samples[0].ProgressStatus != string(execution.ProgressFound) {
		t.Fatalf("undrained observations=%#v", observations)
	}
	progress.byGroup[retired] = execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{
		Identity: execution.ProgressIdentity{QueryGroup: retired}, NextSlot: boundary, LastFullSlot: 60,
		LastCompletionKind: execution.CompletionFull,
	}}
	result, err = control.LoadActive(context.Background())
	if err != nil || !reflect.DeepEqual(result.QueryGroups, []execution.QueryGroupIdentity{"query-group-new"}) {
		t.Fatalf("drained active projection=(%#v,%v)", result, err)
	}
	if len(observations) != 2 || observations[1].DrainingQG == nil || observations[1].DrainingQG.Total != 1 ||
		observations[1].DrainingQG.Undrained != 0 || len(observations[1].DrainingQG.Samples) != 0 {
		t.Fatalf("drained observations=%#v", observations)
	}
}

func TestProductionPhaseTwoControlRemovesRetiredZeroSlotQueryGroupWithoutProgress(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-new", PublicationEpoch: 2}
	boundary := execution.EvaluationTime(90)
	retired := execution.QueryGroupIdentity("query-group-old")
	repository := &fakeProductionCatalogRepository{
		activation: controlplane.ActivationState{RecordRevision: 2, Current: publication,
			Draining: []controlplane.DrainingQueryGroup{{QueryGroup: retired, RetiredBoundary: boundary}}},
		snapshot: controlplane.PublishedSnapshot{Publication: publication,
			QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-new"}}},
	}
	schedules := &fakeScheduleProjection{
		initial: map[execution.QueryGroupIdentity]execution.FrozenQueryGroupSchedule{
			retired: schedulerScheduleForProductionControl(t, retired, 60, 83, &boundary),
		},
		retired: map[execution.QueryGroupIdentity]execution.EvaluationTime{retired: boundary},
	}
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: &fakeSourceReconciler{},
		Activator: &fakeInitialScheduleActivator{}, Repository: repository, Schedules: schedules,
		Progress: &fakeProductionProgressReader{byGroup: map[execution.QueryGroupIdentity]execution.ProgressLoadResult{
			retired: {Status: execution.ProgressMissing},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := control.LoadActive(context.Background())
	if err != nil || !reflect.DeepEqual(result.QueryGroups, []execution.QueryGroupIdentity{"query-group-new"}) {
		t.Fatalf("zero-Slot retired active projection=(%#v,%v)", result, err)
	}
	if repository.renewCalls != 0 {
		t.Fatalf("Follower LoadActive renew calls=%d, want 0", repository.renewCalls)
	}
}

func TestProductionPhaseTwoControlRetiresUndrainedQueryGroupPastTerminationWindow(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-new", PublicationEpoch: 2}
	boundary := execution.EvaluationTime(90)
	retired := execution.QueryGroupIdentity("query-group-old")
	undrained := execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{
		Identity: execution.ProgressIdentity{QueryGroup: retired}, NextSlot: 60,
	}}
	drained := execution.ProgressLoadResult{Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{
		Identity: execution.ProgressIdentity{QueryGroup: retired}, NextSlot: boundary, LastFullSlot: 60,
		LastCompletionKind: execution.CompletionFull,
	}}
	for _, test := range []struct {
		name            string
		now             time.Time
		maxReplayAge    time.Duration
		progress        execution.ProgressLoadResult
		wantActive      []execution.QueryGroupIdentity
		wantUndrained   int
		wantRetired     int
		wantDisposition string
		wantSamples     int
	}{
		{
			name: "undrained past the window is retired from the active set", now: time.Unix(111, 0),
			maxReplayAge: 10 * time.Second, progress: undrained,
			wantActive: []execution.QueryGroupIdentity{"query-group-new"}, wantRetired: 1,
			wantDisposition: observability.DrainingQGSampleRetired, wantSamples: 1,
		},
		{
			name: "undrained within the window stays active", now: time.Unix(110, 0),
			maxReplayAge: 10 * time.Second, progress: undrained,
			wantActive: []execution.QueryGroupIdentity{"query-group-new", retired}, wantUndrained: 1, wantSamples: 1,
		},
		{
			name: "drained past the window leaves without retirement", now: time.Unix(111, 0),
			maxReplayAge: 10 * time.Second, progress: drained,
			wantActive: []execution.QueryGroupIdentity{"query-group-new"},
		},
		{
			name: "no replay age never retires by age", now: time.Unix(111, 0),
			maxReplayAge: 0, progress: undrained,
			wantActive: []execution.QueryGroupIdentity{"query-group-new", retired}, wantUndrained: 1, wantSamples: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &fakeProductionCatalogRepository{
				activation: controlplane.ActivationState{RecordRevision: 2, Current: publication,
					Draining: []controlplane.DrainingQueryGroup{{QueryGroup: retired, RetiredBoundary: boundary}}},
				snapshot: controlplane.PublishedSnapshot{Publication: publication,
					QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-new"}}},
			}
			schedules := &fakeScheduleProjection{
				initial: map[execution.QueryGroupIdentity]execution.FrozenQueryGroupSchedule{
					retired: schedulerScheduleForProductionControl(t, retired, 60, 60, &boundary),
				},
				retired: map[execution.QueryGroupIdentity]execution.EvaluationTime{retired: boundary},
			}
			progress := &fakeProductionProgressReader{byGroup: map[execution.QueryGroupIdentity]execution.ProgressLoadResult{
				retired: test.progress,
			}}
			var observations []observability.Observation
			control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
				Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: &fakeSourceReconciler{},
				Activator: &fakeInitialScheduleActivator{}, Repository: repository, Schedules: schedules, Progress: progress,
				Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
					observations = append(observations, observation)
				}),
				Now: func() time.Time { return test.now }, MaxReplayAge: test.maxReplayAge,
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := control.LoadActive(context.Background())
			if err != nil || !reflect.DeepEqual(result.QueryGroups, test.wantActive) {
				t.Fatalf("active projection=(%#v,%v), want %v", result, err, test.wantActive)
			}
			if len(observations) != 1 || observations[0].DrainingQG == nil {
				t.Fatalf("draining observations=%#v", observations)
			}
			facts := observations[0].DrainingQG
			if facts.Total != 1 || facts.Isolated != 0 || facts.Undrained != test.wantUndrained || facts.Retired != test.wantRetired ||
				len(facts.Samples) != test.wantSamples {
				t.Fatalf("draining facts=%#v, want undrained=%d retired=%d samples=%d",
					facts, test.wantUndrained, test.wantRetired, test.wantSamples)
			}
			if test.wantSamples == 1 && (facts.Samples[0].QueryGroupKey != string(retired) ||
				facts.Samples[0].RetiredBoundary != int64(boundary) || facts.Samples[0].NextSlot != 60 ||
				facts.Samples[0].ProgressStatus != string(execution.ProgressFound) ||
				facts.Samples[0].Disposition != test.wantDisposition) {
				t.Fatalf("draining sample=%#v, want disposition %q", facts.Samples[0], test.wantDisposition)
			}
		})
	}
	if _, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: &fakeSourceReconciler{},
		Activator: &fakeInitialScheduleActivator{}, Repository: &fakeProductionCatalogRepository{},
		Schedules: &fakeScheduleProjection{}, Progress: &fakeProductionProgressReader{},
		MaxReplayAge: -time.Second,
	}); err == nil {
		t.Fatal("negative replay age was accepted")
	}
}

func TestProductionPhaseTwoControlIsolatesInvalidDrainingQueryGroup(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 3}
	boundary := execution.EvaluationTime(90)
	bad := execution.QueryGroupIdentity("query-group-bad-draining")
	repository := &fakeProductionCatalogRepository{
		activation: controlplane.ActivationState{RecordRevision: 3, Current: publication,
			Draining: []controlplane.DrainingQueryGroup{{QueryGroup: bad, RetiredBoundary: boundary}}},
		snapshot: controlplane.PublishedSnapshot{Publication: publication,
			QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-healthy"}}},
	}
	schedules := &fakeScheduleProjection{
		initial: map[execution.QueryGroupIdentity]execution.FrozenQueryGroupSchedule{
			bad: schedulerScheduleForProductionControl(t, bad, 60, 60, &boundary),
		},
		retired: map[execution.QueryGroupIdentity]execution.EvaluationTime{bad: boundary},
	}
	progress := &fakeProductionProgressReader{byGroup: map[execution.QueryGroupIdentity]execution.ProgressLoadResult{
		bad: {Status: execution.ProgressFound, Progress: &execution.ScheduleProgress{
			Identity: execution.ProgressIdentity{QueryGroup: "wrong-query-group"}, NextSlot: 60,
		}},
	}}
	var observations []observability.Observation
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: &fakeSourceReconciler{},
		Activator: &fakeInitialScheduleActivator{}, Repository: repository, Schedules: schedules, Progress: progress,
		Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := control.LoadActive(context.Background())
	if err != nil || !reflect.DeepEqual(result.QueryGroups, []execution.QueryGroupIdentity{"query-group-healthy"}) {
		t.Fatalf("isolated active projection=(%#v,%v)", result, err)
	}
	if len(observations) != 2 || observations[0].Result != observability.ResultDegraded ||
		observations[0].Trace.QueryGroupKey != string(bad) || observations[0].Err == nil {
		t.Fatalf("draining isolation observation=%#v", observations)
	}
	if observations[1].DrainingQG == nil || observations[1].DrainingQG.Total != 1 ||
		observations[1].DrainingQG.Undrained != 0 || observations[1].DrainingQG.Isolated != 1 {
		t.Fatalf("draining aggregate observation=%#v", observations)
	}
}

func TestProductionPhaseTwoControlKeepsHealthyQueryGroupsAcrossPublicationConflictAndRecovery(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 2}
	reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
		{Status: controlplane.SourceRefreshPublicationConflict, Observation: "observation-stale", Publication: publication},
		{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-current", Publication: publication},
	}}
	repository := &fakeProductionCatalogRepository{activation: controlplane.ActivationState{
		RecordRevision: 2, Current: publication,
	}, snapshot: controlplane.PublishedSnapshot{Publication: publication,
		QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-healthy"}}}}
	activator := &fakeInitialScheduleActivator{state: repository.activation}
	var observations []observability.Observation
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: reconciler,
		Activator: activator, Repository: repository, Schedules: &fakeScheduleProjection{},
		Progress: &fakeProductionProgressReader{}, Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 2; index++ {
		result, err := control.Refresh(context.Background())
		if err != nil || result.Status != phaseTwoControlHealthy ||
			!reflect.DeepEqual(result.QueryGroups, []execution.QueryGroupIdentity{"query-group-healthy"}) {
			t.Fatalf("Refresh(%d)=(%#v,%v)", index, result, err)
		}
	}
	if got := sourceRefreshObservations(observations, observability.SourceRefreshConflict); len(got) != 1 {
		t.Fatalf("publication conflict source observations=%#v", got)
	}
	if got := sourceRefreshObservations(observations, observability.SourceRefreshUnchanged); len(got) != 1 {
		t.Fatalf("publication unchanged source observations=%#v", got)
	}
	if activator.calls != 2 {
		t.Fatalf("activation calls=%d, want 2", activator.calls)
	}
	if repository.renewCalls != 2 {
		t.Fatalf("conflict/unchanged refresh renew calls=%d, want 2", repository.renewCalls)
	}
	conflict := observationsWithoutDrainingFacts(observations)
	if len(conflict) != 1 || conflict[0].Stage != observability.StageSnapshotRefreshed ||
		conflict[0].Result != observability.ResultDegraded ||
		conflict[0].ReasonCode != observability.ReasonContractRetryable {
		t.Fatalf("publication conflict observations=%#v", conflict)
	}
}

func TestProductionPhaseTwoControlReportsUnchangedRefreshWithoutChangingActiveSet(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 2}
	activeSetRef := controlplane.ActiveQueryGroupSetRef{
		SchemaVersion: "alarmd-active-qg-set-v1", Digest: strings.Repeat("a", 64), QGCount: 2,
	}
	activation := controlplane.ActivationState{
		SchemaVersion: "alarmd-control-activation-v2", RecordRevision: 2, Current: publication,
		ActiveQGSetRef: activeSetRef,
		Draining:       []controlplane.DrainingQueryGroup{},
	}
	reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
		{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-current", Publication: publication},
		{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-current", Publication: publication},
	}}
	repository := &fakeProductionCatalogRepository{
		activation:   activation,
		activeGroups: []execution.QueryGroupIdentity{"query-group-1", "query-group-2"},
	}
	activator := &fakeInitialScheduleActivator{state: activation}
	var observations []observability.Observation
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: reconciler,
		Activator: activator, Repository: repository, Schedules: &fakeScheduleProjection{},
		Progress: &fakeProductionProgressReader{},
		Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 2; index++ {
		_, refreshErr := control.Refresh(context.Background())
		if refreshErr != nil {
			t.Fatalf("Refresh(%d) error = %v", index, refreshErr)
		}
	}
	unchanged := sourceRefreshObservations(observations, observability.SourceRefreshUnchanged)
	if len(unchanged) != 2 || !unchanged[0].SourceRefresh.CountsKnown ||
		unchanged[0].SourceRefresh.OldQueryGroups != 2 || unchanged[0].SourceRefresh.NewQueryGroups != 2 ||
		unchanged[0].SourceRefresh.AddedQueryGroups != 0 || unchanged[0].SourceRefresh.RetiredQueryGroups != 0 {
		t.Fatalf("unchanged source observations=%#v", unchanged)
	}
	if !reflect.DeepEqual(repository.activation.ActiveQGSetRef, activeSetRef) ||
		!reflect.DeepEqual(repository.activation.Draining, activation.Draining) ||
		!reflect.DeepEqual(activator.state.ActiveQGSetRef, activeSetRef) ||
		!reflect.DeepEqual(activator.state.Draining, activation.Draining) {
		t.Fatalf("unchanged refresh mutated ActiveQGSet/Draining: repository=%+v activator=%+v",
			repository.activation, activator.state)
	}
	if repository.activeSetLoads != 2 {
		t.Fatalf("unchanged refresh active set reads=%d, want only the two execution reads", repository.activeSetLoads)
	}
}

func TestProductionPhaseTwoControlSourceRefreshFactsUseExactChangedSetsAndKeepReadFailureDiagnostic(t *testing.T) {
	previousPublication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1}
	currentPublication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-2", PublicationEpoch: 2}
	currentRef := controlplane.ActiveQueryGroupSetRef{
		SchemaVersion: "alarmd-active-qg-set-v1", Digest: strings.Repeat("b", 64), QGCount: 2,
	}
	previousRef := controlplane.ActiveQueryGroupSetRef{
		SchemaVersion: "alarmd-active-qg-set-v1", Digest: strings.Repeat("a", 64), QGCount: 2,
	}
	repository := &fakeProductionCatalogRepository{
		activeSets: map[string][]execution.QueryGroupIdentity{
			previousRef.Digest: {"query-group-a", "query-group-b"},
			currentRef.Digest:  {"query-group-b", "query-group-c"},
		},
	}
	runtime := &productionPhaseTwoControl{dependencies: productionPhaseTwoControlDependencies{Repository: repository}}
	previous := controlplane.ActivationState{RecordRevision: 1, Current: previousPublication, ActiveQGSetRef: previousRef}
	current := controlplane.ActivationState{RecordRevision: 2, Current: currentPublication, ActiveQGSetRef: currentRef}

	refresh := controlplane.SourceRefreshResult{
		Status: controlplane.SourceRefreshPublished, Observation: "observation-2", Publication: currentPublication,
	}
	currentCount := 2
	facts := sourceRefreshIdentity(refresh, currentPublication)
	runtime.enrichSourceRefreshCounts(context.Background(), facts, previous, nil, current, &currentCount)
	if !facts.CountsKnown || facts.OldQueryGroups != 2 || facts.NewQueryGroups != 2 ||
		facts.AddedQueryGroups != 1 || facts.RetiredQueryGroups != 1 {
		t.Fatalf("changed source refresh facts = %#v", facts)
	}

	repository.activeSetErr = errors.New("diagnostic active set read failed")
	facts = sourceRefreshIdentity(refresh, currentPublication)
	runtime.enrichSourceRefreshCounts(context.Background(), facts, previous, nil, current, &currentCount)
	if facts.CountsKnown || facts.Status != observability.SourceRefreshPublished ||
		facts.SnapshotRevision != string(currentPublication.SnapshotRevision) ||
		facts.PublicationEpoch != currentPublication.PublicationEpoch {
		t.Fatalf("failed diagnostic read changed refresh identity/status: %#v", facts)
	}
}

func TestProductionPhaseTwoControlObservesPublishedBeforeActivationFailure(t *testing.T) {
	current := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 1}
	candidate := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-candidate", PublicationEpoch: 2}
	reappeared := []execution.QueryGroupIdentity{"query-group-a", "query-group-b", "query-group-c"}
	activationErr := &controlplane.ActivationFailureError{
		Failure: controlplane.ActivationFailure{
			Stage: controlplane.ActivationFailureStageReactivation, Class: controlplane.ActivationFailureClassNotDrained,
			DrainingQueryGroups: 47, CandidateQueryGroups: 362, ReappearedQueryGroups: len(reappeared),
			ReappearedQueryGroupSamples: reappeared,
		},
		Err: controlplane.ErrReactivationNotDrained,
	}
	dependencyErr := &controlplane.ActivationFailureError{
		Failure: controlplane.ActivationFailure{
			Stage: controlplane.ActivationFailureStageReactivation, Class: controlplane.ActivationFailureClassDependencyIO,
			DrainingQueryGroups: 47, CandidateQueryGroups: 362, ReappearedQueryGroups: len(reappeared),
			ReappearedQueryGroupSamples: reappeared,
		},
		Err: errors.New("dependency unavailable"),
	}
	repository := &fakeProductionCatalogRepository{
		activation: controlplane.ActivationState{RecordRevision: 1, Current: current},
		snapshot: controlplane.PublishedSnapshot{Publication: current,
			QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-current"}}},
	}
	var observations []observability.Observation
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{},
		Reconciler: &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{{
			Status: controlplane.SourceRefreshPublished, Observation: "observation-candidate", Publication: candidate,
		}, {
			Status: controlplane.SourceRefreshPublished, Observation: "observation-candidate", Publication: candidate,
		}}},
		Activator:  &fakeInitialScheduleActivator{errs: []error{activationErr, dependencyErr}},
		Repository: repository, Schedules: &fakeScheduleProjection{}, Progress: &fakeProductionProgressReader{},
		Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if _, refreshErr := control.Refresh(context.Background()); refreshErr != nil {
			t.Fatalf("Refresh(attempt=%d) error = %v", attempt, refreshErr)
		}
	}
	got := sourceRefreshObservations(observations, observability.SourceRefreshPublished)
	if len(got) != 2 || got[0].SourceRefresh.CountsKnown || got[1].SourceRefresh.CountsKnown {
		t.Fatalf("published observations after activation failure = %#v", got)
	}
	var failures []observability.Observation
	for _, observation := range observations {
		if observation.Stage == observability.StageActivationFailed {
			failures = append(failures, observation)
		}
	}
	if len(failures) != 2 || failures[0].ActivationFailure == nil ||
		!reflect.DeepEqual(failures[0].ActivationFailure.ReappearedQueryGroupSamples,
			[]string{"query-group-a", "query-group-b", "query-group-c"}) ||
		failures[0].ActivationFailure.ReappearedQueryGroupSamplesTruncated {
		t.Fatalf("activation failure observations = %#v", failures)
	}
	if failures[1].ActivationFailure == nil ||
		failures[1].ActivationFailure.Class != observability.ActivationFailureClassDependencyIO ||
		len(failures[1].ActivationFailure.ReappearedQueryGroupSamples) != 0 ||
		failures[1].ActivationFailure.ReappearedQueryGroupSamplesTruncated {
		t.Fatalf("dependency failure leaked query group samples = %#v", failures[1])
	}
}

func TestProductionPhaseTwoControlObservesUnchangedBeforeActiveSetFailure(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 2}
	activation := controlplane.ActivationState{
		SchemaVersion: "alarmd-control-activation-v2", RecordRevision: 2, Current: publication,
		ActiveQGSetRef: controlplane.ActiveQueryGroupSetRef{
			SchemaVersion: "alarmd-active-qg-set-v1", Digest: strings.Repeat("a", 64), QGCount: 1,
		},
	}
	repository := &fakeProductionCatalogRepository{activation: activation, activeSetErr: errors.New("active set failed")}
	var observations []observability.Observation
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{},
		Reconciler: &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{{
			Status: controlplane.SourceRefreshUnchanged, Observation: "observation-current", Publication: publication,
		}}},
		Activator: &fakeInitialScheduleActivator{state: activation}, Repository: repository,
		Schedules: &fakeScheduleProjection{}, Progress: &fakeProductionProgressReader{},
		Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, refreshErr := control.Refresh(context.Background()); refreshErr == nil {
		t.Fatal("Refresh() error = nil, want active set failure")
	}
	got := sourceRefreshObservations(observations, observability.SourceRefreshUnchanged)
	if len(got) != 1 || got[0].SourceRefresh.CountsKnown {
		t.Fatalf("unchanged observations after active set failure = %#v", got)
	}
}

func TestSourceRefreshCurrentCountRejectsMalformedActiveSetReference(t *testing.T) {
	validDigest := strings.Repeat("a", 64)
	overflow := uint64(^uint(0) >> 1)
	if overflow < ^uint64(0) {
		overflow++
	}
	for name, reference := range map[string]controlplane.ActiveQueryGroupSetRef{
		"schema":  {SchemaVersion: "wrong", Digest: validDigest, QGCount: 1},
		"length":  {SchemaVersion: "alarmd-active-qg-set-v1", Digest: "abc", QGCount: 1},
		"format":  {SchemaVersion: "alarmd-active-qg-set-v1", Digest: strings.Repeat("z", 64), QGCount: 1},
		"partial": {SchemaVersion: "alarmd-active-qg-set-v1", QGCount: 1},
		"count":   {SchemaVersion: "alarmd-active-qg-set-v1", Digest: validDigest, QGCount: overflow},
	} {
		t.Run(name, func(t *testing.T) {
			state := controlplane.ActivationState{ActiveQGSetRef: reference}
			if got := sourceRefreshCurrentCount(state, []execution.QueryGroupIdentity{"query-group-1"}); got != nil {
				t.Fatalf("sourceRefreshCurrentCount(%+v) = %d, want unknown", reference, *got)
			}
		})
	}
}

func TestProductionPhaseTwoControlKeepsLastGoodAcrossFailedRefreshAndRecovery(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 2}
	reconciler := &fakeSourceReconciler{
		results: []controlplane.SourceRefreshResult{
			{},
			{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-current", Publication: publication},
		},
		errs: []error{controlplane.ErrSnapshotUnavailable, nil},
	}
	repository := &fakeProductionCatalogRepository{activation: controlplane.ActivationState{
		RecordRevision: 2, Current: publication,
	}, snapshot: controlplane.PublishedSnapshot{Publication: publication,
		QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-healthy"}}}}
	activator := &fakeInitialScheduleActivator{state: repository.activation}
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: reconciler,
		Activator: activator, Repository: repository, Schedules: &fakeScheduleProjection{},
		Progress: &fakeProductionProgressReader{},
	})
	if err != nil {
		t.Fatal(err)
	}
	degraded, err := control.Refresh(context.Background())
	if err != nil || degraded.Status != phaseTwoControlDegradedLastGood ||
		degraded.SourceKind != observability.SourceKindCompiledSnapshot ||
		degraded.ReasonCode != observability.ReasonContractRetryable || degraded.Cause == nil ||
		!reflect.DeepEqual(degraded.QueryGroups, []execution.QueryGroupIdentity{"query-group-healthy"}) {
		t.Fatalf("degraded Refresh()=(%#v,%v)", degraded, err)
	}
	healthy, err := control.Refresh(context.Background())
	if err != nil || healthy.Status != phaseTwoControlHealthy ||
		!reflect.DeepEqual(healthy.QueryGroups, []execution.QueryGroupIdentity{"query-group-healthy"}) {
		t.Fatalf("healthy Refresh()=(%#v,%v)", healthy, err)
	}
	if activator.calls != 1 {
		t.Fatalf("activation calls=%d, want 1 after recovery", activator.calls)
	}
	if repository.renewCalls != 2 {
		t.Fatalf("failed/successful refresh renew calls=%d, want 2", repository.renewCalls)
	}
}

func TestProductionPhaseTwoControlObservesRenewFailureAsOneRecoverableEpisode(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 2}
	sourceErr := controlplane.ErrSnapshotUnavailable
	renewErr := errors.New("renew current control objects")
	reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
		{}, {}, {Status: controlplane.SourceRefreshUnchanged, Publication: publication},
	}, errs: []error{sourceErr, sourceErr, nil}}
	repository := &fakeProductionCatalogRepository{
		activation: controlplane.ActivationState{RecordRevision: 2, Current: publication},
		snapshot:   controlplane.PublishedSnapshot{Publication: publication, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-healthy"}}},
		renewErrs:  []error{renewErr, renewErr, nil},
	}
	activator := &fakeInitialScheduleActivator{state: repository.activation}
	var observations []observability.Observation
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: reconciler,
		Activator: activator, Repository: repository, Schedules: &fakeScheduleProjection{}, Progress: &fakeProductionProgressReader{},
		Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		result, refreshErr := control.Refresh(context.Background())
		if refreshErr != nil || !reflect.DeepEqual(result.QueryGroups, []execution.QueryGroupIdentity{"query-group-healthy"}) {
			t.Fatalf("Refresh(%d)=(%#v,%v)", index, result, refreshErr)
		}
		if index < 2 && (result.Status != phaseTwoControlDegradedLastGood || !errors.Is(result.Cause, sourceErr) || result.ReasonCode != observability.ReasonContractRetryable) {
			t.Fatalf("source primary result was replaced: %#v", result)
		}
	}
	var renewal []observability.Observation
	for _, observation := range observations {
		if observation.Stage == observability.StageActiveQGSet && observation.DrainingQG == nil {
			renewal = append(renewal, observation)
		}
	}
	if len(renewal) != 2 || renewal[0].Result != observability.ResultDegraded || renewal[0].Err != renewErr ||
		renewal[1].Result != observability.Result(observability.ResultRecovered) {
		t.Fatalf("renewal episode observations=%#v", renewal)
	}
}

func observationsWithoutDrainingFacts(observations []observability.Observation) []observability.Observation {
	filtered := make([]observability.Observation, 0, len(observations))
	for _, observation := range observations {
		if observation.DrainingQG == nil && observation.SourceRefresh == nil {
			filtered = append(filtered, observation)
		}
	}
	return filtered
}

func TestProductionPhaseTwoControlPreservesPrimaryRefreshClassificationWithoutLastGoodPayload(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 2}
	tests := []struct {
		name        string
		cause       error
		snapshotErr error
		wantGroups  int
		sourceKind  observability.SourceKind
		reason      observability.ReasonCode
	}{
		{name: "legacy source", cause: controlplane.ErrLegacySourceIncomplete,
			snapshotErr: controlplane.ErrSnapshotUnavailable,
			sourceKind:  observability.SourceKindLegacyStrategy, reason: observability.ReasonContractRetryable},
		{name: "snapshot", cause: controlplane.ErrSnapshotUnavailable,
			snapshotErr: controlplane.ErrSnapshotUnavailable,
			sourceKind:  observability.SourceKindCompiledSnapshot, reason: observability.ReasonContractRetryable},
		{name: "occurrence collision without active payload", cause: controlplane.ErrPublicationOccurrenceCollision,
			snapshotErr: controlplane.ErrSnapshotUnavailable,
			sourceKind:  observability.SourceKindLegacyStrategy, reason: observability.ReasonContractDeterministic},
		{name: "occurrence collision with active payload", cause: controlplane.ErrPublicationOccurrenceCollision,
			wantGroups: 1,
			sourceKind: observability.SourceKindLegacyStrategy, reason: observability.ReasonContractDeterministic},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
				Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{},
				Reconciler: &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{{}}, errs: []error{test.cause}},
				Activator:  &fakeInitialScheduleActivator{}, Repository: &fakeProductionCatalogRepository{
					activation: controlplane.ActivationState{RecordRevision: 2, Current: publication},
					snapshot: controlplane.PublishedSnapshot{Publication: publication,
						QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-healthy"}}},
					snapshotErr: test.snapshotErr, activeSetErr: test.snapshotErr,
				},
				Schedules: &fakeScheduleProjection{}, Progress: &fakeProductionProgressReader{},
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := control.Refresh(context.Background())
			if err != nil || result.Status != phaseTwoControlDegradedLastGood || result.SourceKind != test.sourceKind ||
				result.ReasonCode != test.reason || !errors.Is(result.Cause, test.cause) || len(result.QueryGroups) != test.wantGroups {
				t.Fatalf("Refresh()=(%#v,%v), want degraded source=%s reason=%s cause=%v",
					result, err, test.sourceKind, test.reason, test.cause)
			}
		})
	}
}

func TestProductionPhaseTwoControlKeepsLastGoodAcrossFailedCutoverAndRecovery(t *testing.T) {
	current := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 2}
	candidate := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-candidate", PublicationEpoch: 3}
	reconciler := &fakeSourceReconciler{results: []controlplane.SourceRefreshResult{
		{Status: controlplane.SourceRefreshPublished, Observation: "observation-candidate", Publication: candidate},
		{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-candidate", Publication: candidate},
	}}
	repository := &fakeProductionCatalogRepository{
		activation: controlplane.ActivationState{RecordRevision: 2, Current: current},
		snapshots: map[controlplane.SnapshotPublicationRef]controlplane.PublishedSnapshot{
			current:   {Publication: current, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-healthy"}}},
			candidate: {Publication: candidate, QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-healthy"}}},
		},
	}
	activationErr := &controlplane.ActivationFailureError{
		Failure: controlplane.ActivationFailure{
			Stage: controlplane.ActivationFailureStageScheduleCutover,
			Class: controlplane.ActivationFailureClassScheduleConflict,
		},
		Err: controlplane.ErrScheduleConflict,
	}
	activator := &fakeInitialScheduleActivator{
		state: controlplane.ActivationState{RecordRevision: 3, Current: candidate},
		errs:  []error{activationErr, nil},
	}
	var observations []observability.Observation
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: reconciler,
		Activator: activator, Repository: repository, Schedules: &fakeScheduleProjection{},
		Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
		Progress: &fakeProductionProgressReader{},
	})
	if err != nil {
		t.Fatal(err)
	}
	degraded, err := control.Refresh(context.Background())
	if err != nil || degraded.Status != phaseTwoControlDegradedLastGood ||
		degraded.SourceKind != observability.SourceKindCompiledSnapshot ||
		degraded.ReasonCode != observability.ReasonContractRetryable ||
		!errors.Is(degraded.Cause, controlplane.ErrScheduleConflict) ||
		!reflect.DeepEqual(degraded.QueryGroups, []execution.QueryGroupIdentity{"query-group-healthy"}) {
		t.Fatalf("degraded Refresh()=(%#v,%v)", degraded, err)
	}
	// The round says what it tried and where the activation is left: the
	// candidate it could not reach, the current publication the fleet keeps
	// executing, and the bounded classification. This is the fact the fleet
	// standing is kept from; the source clock alone reads this round as a
	// success, because the source did publish.
	if degraded.Activation == nil || degraded.Activation.Published != candidate || degraded.Activation.Applied != current ||
		degraded.Activation.Failure == nil || degraded.Activation.Failure.Class != controlplane.ActivationFailureClassScheduleConflict ||
		!errors.Is(degraded.Activation.Cause, controlplane.ErrScheduleConflict) {
		t.Fatalf("degraded round's activation outcome = %+v, want published=candidate applied=current with the schedule conflict", degraded.Activation)
	}
	healthy, err := control.Refresh(context.Background())
	if err != nil || healthy.Status != phaseTwoControlHealthy ||
		!reflect.DeepEqual(healthy.QueryGroups, []execution.QueryGroupIdentity{"query-group-healthy"}) {
		t.Fatalf("healthy Refresh()=(%#v,%v)", healthy, err)
	}
	if healthy.Activation == nil || healthy.Activation.Published != candidate || healthy.Activation.Applied != candidate ||
		healthy.Activation.Cause != nil {
		t.Fatalf("recovered round's activation outcome = %+v, want published=applied=candidate and no cause", healthy.Activation)
	}
	if activator.calls != 2 {
		t.Fatalf("activation calls=%d, want 2", activator.calls)
	}
	var failures []observability.Observation
	for _, observation := range observations {
		if observation.Stage == observability.StageActivationFailed {
			failures = append(failures, observation)
		}
	}
	if len(failures) != 1 || failures[0].ActivationFailure == nil ||
		failures[0].ActivationFailure.Stage != observability.ActivationFailureStageScheduleCutover ||
		failures[0].ActivationFailure.Class != observability.ActivationFailureClassScheduleConflict ||
		!errors.Is(failures[0].Err, controlplane.ErrScheduleConflict) {
		t.Fatalf("activation failure observations=%#v", failures)
	}
	// The reason on the line is the classification, verbatim: what the fleet
	// page groups CUTOVER_FAILING on, so the two name the failure alike. It
	// used to be contract_retryable, which normalises to _other.
	if failures[0].ReasonCode != "schedule_cutover/schedule_conflict" {
		t.Fatalf("activation_failed reason_code = %q, want schedule_cutover/schedule_conflict", failures[0].ReasonCode)
	}
}

type fakeSourceReconciler struct {
	results   []controlplane.SourceRefreshResult
	errs      []error
	calls     int
	stepDowns int
}

func (reconciler *fakeSourceReconciler) ForgetTerm() { reconciler.stepDowns++ }

func (reconciler *fakeSourceReconciler) Refresh(
	context.Context,
	controlplane.StrategySource,
	controlplane.PrimaryQueryCompiler,
) (controlplane.SourceRefreshResult, error) {
	if reconciler.calls >= len(reconciler.results) {
		return controlplane.SourceRefreshResult{}, errors.New("unexpected source refresh")
	}
	result := reconciler.results[reconciler.calls]
	var err error
	if reconciler.calls < len(reconciler.errs) {
		err = reconciler.errs[reconciler.calls]
	}
	reconciler.calls++
	return result, err
}

type fakeProductionCatalogRepository struct {
	activation     controlplane.ActivationState
	activationErr  error
	snapshot       controlplane.PublishedSnapshot
	snapshotErr    error
	contentLoads   int
	snapshots      map[controlplane.SnapshotPublicationRef]controlplane.PublishedSnapshot
	activeGroups   []execution.QueryGroupIdentity
	activeSets     map[string][]execution.QueryGroupIdentity
	activeSetErr   error
	activeSetLoads int
	renewErr       error
	renewErrs      []error
	renewCalls     int
	versionTag     string
	versionKnown   bool
	versionErr     error
	successMarks   []time.Time
	successMarkErr error

	// headerRebuilds is how many times the leader asked for the activation
	// header to be written back, and headerRebuild what each answer was.
	headerRebuilds   int
	headerRebuild    controlplane.ActivationHeaderRebuildOutcome
	headerRebuildErr error
}

func (repository *fakeProductionCatalogRepository) MarkSourceRefreshSuccess(_ context.Context, at time.Time) error {
	repository.successMarks = append(repository.successMarks, at)
	return repository.successMarkErr
}

func (repository *fakeProductionCatalogRepository) LoadSourceRefreshSuccess(context.Context) (time.Time, bool, error) {
	if len(repository.successMarks) == 0 {
		return time.Time{}, false, nil
	}
	return repository.successMarks[len(repository.successMarks)-1], true, nil
}

func (repository *fakeProductionCatalogRepository) RebuildActivationHeader(context.Context) (controlplane.ActivationHeaderRebuildOutcome, error) {
	repository.headerRebuilds++
	if repository.headerRebuild == "" && repository.headerRebuildErr == nil {
		return controlplane.ActivationHeaderRebuildNotNeeded, nil
	}
	return repository.headerRebuild, repository.headerRebuildErr
}

func (repository *fakeProductionCatalogRepository) RenewCurrentActivationObjects(context.Context) error {
	repository.renewCalls++
	if repository.renewCalls <= len(repository.renewErrs) {
		return repository.renewErrs[repository.renewCalls-1]
	}
	return repository.renewErr
}

// LoadActiveQueryGroupSet is activeGroups when a test sets it. Unset, it is
// the Query Groups the activation was cut over to, which is what a cutover
// writes the set as: those of the activation's current publication, or of
// the one publication the fake holds when the activation is the activator's.
func (repository *fakeProductionCatalogRepository) LoadActiveQueryGroupSet(
	_ context.Context,
	ref controlplane.ActiveQueryGroupSetRef,
) ([]execution.QueryGroupIdentity, error) {
	repository.activeSetLoads++
	if groups, ok := repository.activeSets[ref.Digest]; ok && repository.activeSetErr == nil {
		return append([]execution.QueryGroupIdentity{}, groups...), nil
	}
	if repository.activeGroups == nil && repository.activeSetErr == nil {
		snapshot, ok := repository.snapshots[repository.activation.Current]
		if !ok {
			snapshot = repository.snapshot
		}
		groups := make([]execution.QueryGroupIdentity, 0, len(snapshot.QueryGroups))
		for _, group := range snapshot.QueryGroups {
			groups = append(groups, group.Identity)
		}
		return groups, nil
	}
	return append([]execution.QueryGroupIdentity{}, repository.activeGroups...), repository.activeSetErr
}

func sourceRefreshObservations(
	observations []observability.Observation,
	status observability.SourceRefreshStatus,
) []observability.Observation {
	var matches []observability.Observation
	for _, observation := range observations {
		if observation.SourceRefresh != nil && observation.SourceRefresh.Status == status {
			matches = append(matches, observation)
		}
	}
	return matches
}

func (repository *fakeProductionCatalogRepository) LoadActivationHead(
	context.Context,
) (controlplane.ActivationState, error) {
	return repository.activation, repository.activationErr
}

func (repository *fakeProductionCatalogRepository) ControlVersionTag(
	context.Context,
) (string, bool, error) {
	return repository.versionTag, repository.versionKnown, repository.versionErr
}

// The fake has no object catalog: a Segment is always read the way a Segment
// without a digest is, from the Snapshot the caller falls back to.
func (repository *fakeProductionCatalogRepository) LoadSegmentQueryGroup(
	ctx context.Context,
	_ execution.ScheduleSegmentFact,
	_ execution.EvaluationTime,
	fallback func(context.Context) (controlplane.QueryGroup, error),
) (controlplane.QueryGroup, error) {
	return fallback(ctx)
}

func (repository *fakeProductionCatalogRepository) LoadQueryGroup(
	_ context.Context,
	revision execution.SnapshotRevision,
	identity execution.QueryGroupIdentity,
) (controlplane.QueryGroup, error) {
	if repository.snapshot.Publication.SnapshotRevision != revision {
		return controlplane.QueryGroup{}, errors.New("unexpected Snapshot revision")
	}
	for _, group := range repository.snapshot.QueryGroups {
		if group.Identity == identity {
			return group, nil
		}
	}
	return controlplane.QueryGroup{}, controlplane.ErrCatalogObjectUnavailable
}

type fakeInitialScheduleActivator struct {
	state       controlplane.ActivationState
	publication controlplane.SnapshotPublicationRef
	errs        []error
	calls       int
}

type fakeScheduleProjection struct {
	initial map[execution.QueryGroupIdentity]execution.FrozenQueryGroupSchedule
	retired map[execution.QueryGroupIdentity]execution.EvaluationTime
}

func (projection *fakeScheduleProjection) ReadInitialFrozenSchedule(
	_ context.Context,
	queryGroup execution.QueryGroupIdentity,
) (execution.FrozenQueryGroupSchedule, error) {
	schedule, ok := projection.initial[queryGroup]
	if !ok {
		return execution.FrozenQueryGroupSchedule{}, errors.New("missing initial Schedule")
	}
	return schedule, nil
}

func (projection *fakeScheduleProjection) ReadFrozenSchedule(
	_ context.Context,
	queryGroup execution.QueryGroupIdentity,
	evaluationTime execution.EvaluationTime,
) (execution.FrozenQueryGroupSchedule, error) {
	schedule, ok := projection.initial[queryGroup]
	if !ok || !schedule.Segment.Contains(evaluationTime) {
		return execution.FrozenQueryGroupSchedule{}, errors.New("missing frozen Schedule")
	}
	return schedule, nil
}

func (projection *fakeScheduleProjection) ReadSuccessorFrozenSchedule(
	context.Context,
	execution.QueryGroupIdentity,
	execution.EvaluationTime,
) (execution.FrozenQueryGroupSchedule, error) {
	return execution.FrozenQueryGroupSchedule{}, errors.New("missing successor Schedule")
}

func (projection *fakeScheduleProjection) ReadScheduleRetirement(
	_ context.Context,
	queryGroup execution.QueryGroupIdentity,
) (execution.EvaluationTime, bool, error) {
	boundary, ok := projection.retired[queryGroup]
	return boundary, ok, nil
}

type fakeProductionProgressReader struct {
	byGroup map[execution.QueryGroupIdentity]execution.ProgressLoadResult
}

func (reader *fakeProductionProgressReader) LoadProgress(
	_ context.Context,
	identity execution.ProgressIdentity,
) (execution.ProgressLoadResult, error) {
	result, ok := reader.byGroup[identity.QueryGroup]
	if !ok {
		return execution.ProgressLoadResult{}, errors.New("missing Progress fixture")
	}
	return result, nil
}

func schedulerScheduleForProductionControl(
	t *testing.T,
	queryGroup execution.QueryGroupIdentity,
	interval int64,
	start execution.EvaluationTime,
	end *execution.EvaluationTime,
) execution.FrozenQueryGroupSchedule {
	t.Helper()
	spec := execution.ScheduleSpec{EvaluationIntervalSeconds: interval, Timezone: "UTC"}
	planRevision, err := execution.DerivePlanScheduleRevision(spec)
	if err != nil {
		t.Fatal(err)
	}
	plan := execution.FrozenPlanSchedule{
		Identity:         execution.PlanIdentity{TenantID: "tenant-a", BusinessID: "2", StrategyID: "1001"},
		ScheduleRevision: planRevision, Spec: spec,
	}
	queryRevision, err := execution.DeriveQueryGroupScheduleRevision([]execution.FrozenPlanSchedule{plan})
	if err != nil {
		t.Fatal(err)
	}
	schedule := execution.FrozenQueryGroupSchedule{
		Segment: execution.ScheduleSegmentFact{
			Publication: execution.SnapshotPublicationRef{SnapshotRevision: "snapshot-old", PublicationEpoch: 1},
			QueryGroup:  queryGroup, QueryRevision: "query-old", ScheduleRevision: queryRevision,
			Start: start, End: end,
		},
		Plans: []execution.FrozenPlanSchedule{plan},
	}
	if err := schedule.Validate(); err != nil {
		t.Fatal(err)
	}
	return schedule
}

func (activator *fakeInitialScheduleActivator) Ensure(
	_ context.Context,
	publication controlplane.SnapshotPublicationRef,
) (controlplane.ActivationState, error) {
	call := activator.calls
	activator.calls++
	activator.publication = publication
	if call < len(activator.errs) && activator.errs[call] != nil {
		return controlplane.ActivationState{}, activator.errs[call]
	}
	return activator.state, nil
}

type fakeStrategySource struct{}

func (fakeStrategySource) ActiveStrategyIDs(context.Context) ([]string, error) {
	return []string{}, nil
}

func (fakeStrategySource) Strategies(context.Context, []string) ([]controlplane.SourceStrategy, error) {
	return []controlplane.SourceStrategy{}, nil
}

type fakePrimaryQueryCompiler struct{}

func (fakePrimaryQueryCompiler) CompilePrimaryQuery(
	context.Context,
	controlplane.PrimaryQuerySource,
) (execution.QueryPlanFacts, error) {
	return execution.QueryPlanFacts{}, nil
}

// The compiler's runtime facts are the platform settings as the copy
// answers them, with the two device filters' field names as the platform's
// constants and the network filter's value list constant too; nothing the
// copy hands out is aliased into the facts.
func TestLegacyQueryRuntimeFactsComeFromThePlatformSettings(t *testing.T) {
	cfg := validGoAccessRuntimeConfig()
	settings := platformsettings.Settings{IsAccessBKData: true, BKDataCMDBLevelTables: []string{"system.cpu_cmdb_level"},
		FileSystemTypeIgnore: []string{"iso9660", "tmpfs"}, HostDisableMonitorStates: []string{"备用机"}}
	facts := legacyQueryRuntimeFacts(cfg, settings)
	if facts.AccessBKData == nil || !*facts.AccessBKData ||
		!reflect.DeepEqual(facts.BKDataCMDBLevelTables, []string{"system.cpu_cmdb_level"}) ||
		facts.SystemDiskFilter.FieldName != "device_type" ||
		!reflect.DeepEqual(facts.SystemDiskFilter.Values, []string{"iso9660", "tmpfs"}) ||
		facts.SystemNetworkFilter.FieldName != "device_name" || !reflect.DeepEqual(facts.SystemNetworkFilter.Values, []string{"lo"}) {
		t.Fatalf("legacy query runtime facts = %+v, want the settings under the platform's constants", facts)
	}
	settings.BKDataCMDBLevelTables[0] = "mutated"
	settings.FileSystemTypeIgnore[0] = "mutated"
	if facts.BKDataCMDBLevelTables[0] != "system.cpu_cmdb_level" || facts.SystemDiskFilter.Values[0] != "iso9660" {
		t.Fatalf("legacy query runtime facts alias the settings' slices: %+v", facts)
	}
}

func TestProductionPhaseTwoActivationChecksExactPersistedStateEpoch(t *testing.T) {
	contractRef := execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: "query-group-1", EvaluationTime: 120},
		SnapshotRevision: "snapshot-1", QueryRevision: "query-1", ScheduleRevision: "schedule-1",
		ScheduleSegmentStart: 60, DuePlanSetDigest: "due-1",
	}
	plan := execution.PlanIdentity{TenantID: "tenant-a", BusinessID: "2", StrategyID: "1001"}
	source := &fakePlanActivationSource{result: execution.PlanActivationResult{
		Contract: contractRef,
		Facts: []execution.PlanActivationFact{{Plan: plan, Selection: execution.ActivationCurrent,
			Selected: execution.ActivatedPlan{Identity: plan, StateGeneration: "state-1", StateApplyEpoch: 7,
				ScheduleRevision: "plan-schedule-1", RequiredFullSlots: 2}}},
	}}
	activation := productionPhaseTwoActivation{source: source}
	active, err := activation.IsPlanActive(context.Background(), contractRef, execution.PlanKey{PlanIdentity: plan}, 7)
	if err != nil || !active {
		t.Fatalf("IsPlanActive(exact epoch) = %v, %v", active, err)
	}
	active, err = activation.IsPlanActive(context.Background(), contractRef, execution.PlanKey{PlanIdentity: plan}, 8)
	if err != nil || active {
		t.Fatalf("IsPlanActive(stale epoch) = %v, %v", active, err)
	}
}

func TestProductionPhaseTwoOwnershipUsesAssignmentAndLeaseBeforeRunner(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	limits := validGoAccessRuntimeConfig().PhaseTwo.Scheduler.RecoveryLimits()
	flights, err := scheduler.NewFlightCoordinatorWithRecovery(limits, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	store := &fakePhaseTwoOwnershipStore{now: now, renewed: make(chan struct{})}
	compatibility := ownership.WorkerCompatibility{DeploymentProfile: "shadow", CapabilitiesDigest: "capabilities"}
	eligibility, err := scheduler.NewStaticWorkerEligibility(compatibility)
	if err != nil {
		t.Fatal(err)
	}
	reconciler, err := scheduler.NewReconciler(scheduler.NewRouter(eligibility), store)
	if err != nil {
		t.Fatal(err)
	}
	var observations []observability.Observation
	cooldowns := &countingCooldownStore{}
	production, err := newProductionPhaseTwoOwnership(productionPhaseTwoOwnershipDependencies{
		QueryCooldowns: cooldowns,
		Store:          store, WorkerID: "worker-1", Catalog: unavailableSlotCatalog{},
		Progress: unavailableScheduleProgress{}, Executor: rejectingSlotExecutor{}, Now: func() time.Time { return now },
		ControlLeaderTTL: time.Minute, Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}), Reconcile: reconciler, Flights: flights, RecoveryLimits: limits, PostRecoveryTerminalDelay: time.Minute, QueryDeadlineReserve: 5 * time.Second,
		SnapshotRetention: time.Hour, PublicationDelayAllowance: time.Minute, SettlingWait: 30 * time.Second, LeaseTTL: 30 * time.Second, ReconcileInterval: 5 * time.Second, ContentScopes: noContentScopes,
	})
	if err != nil {
		t.Fatalf("newProductionPhaseTwoOwnership() error = %v", err)
	}
	if production.flights != flights {
		t.Fatal("production ownership copied the process-wide FlightCoordinator")
	}
	if err := production.RegisterWorker(context.Background(), ownership.WorkerRegistration{
		WorkerID: "worker-1", AssignmentReadiness: ownership.WorkerReady,
		DependencyStatus: ownership.DependencyHealthy, DeploymentProfile: "shadow",
		CapabilitiesDigest: "capabilities", ExpiresAt: now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("RegisterWorker() error = %v", err)
	}
	leader, err := production.TryAcquireControlLeader(context.Background(), now, time.Minute)
	if err != nil || !leader {
		t.Fatalf("TryAcquireControlLeader() leader=%v error=%v", leader, err)
	}
	if err := production.PublishAssignments(
		context.Background(), []execution.QueryGroupIdentity{"query-group-1"}, now,
	); err != nil {
		t.Fatalf("PublishAssignments() error=%v", err)
	}
	assigned, err := production.AssignedQueryGroups(
		context.Background(), []execution.QueryGroupIdentity{"query-group-1"},
	)
	if err != nil || !reflect.DeepEqual(assigned, []execution.QueryGroupIdentity{"query-group-1"}) {
		t.Fatalf("AssignedQueryGroups() assigned=%v error=%v", assigned, err)
	}
	runner, err := production.OpenQueryGroup(context.Background(), "query-group-1", now, time.Minute)
	if err != nil {
		t.Fatalf("OpenQueryGroup() error = %v", err)
	}
	leaseContext, cancelLease := context.WithCancel(context.Background())
	leaseDone := make(chan error, 1)
	go func() { leaseDone <- runner.MaintainLease(leaseContext, time.Millisecond, time.Minute) }()
	waitSignal(t, store.renewed, "production lease renewal")
	cancelLease()
	if err := <-leaseDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("MaintainLease() error = %v, want context cancellation", err)
	}
	if !hasObservedStage(observations, observability.StageLeaseRenewed) {
		t.Fatalf("ownership observations = %+v, want lease_renewed", observations)
	}
	// The Query Group's pool record is read on its first round, so a Query
	// Group that was in the pool before a restart or a change of owner is
	// still in it.
	_, _, _ = runner.RunOne(context.Background())
	if cooldowns.loads != 1 {
		t.Fatalf("pool record read %d times on the first round, want once", cooldowns.loads)
	}
	store.checkErr = ownership.ErrStaleFence
	if _, attempted, err := runner.RunOne(context.Background()); !errors.Is(err, ownership.ErrStaleFence) || attempted {
		t.Fatalf("RunOne(stale fence) attempted=%v error=%v", attempted, err)
	}
	if store.acquireLeaderCalls != 1 || store.publishAssignmentCalls != 1 || store.acquireLeaseCalls != 1 {
		t.Fatalf("control/assignment/lease calls = %d/%d/%d, want 1/1/1",
			store.acquireLeaderCalls, store.publishAssignmentCalls, store.acquireLeaseCalls)
	}
	if err := runner.Release(context.Background()); err != nil || store.releaseCalls != 1 {
		t.Fatalf("Release() calls=%d error=%v", store.releaseCalls, err)
	}
}

func TestProductionPhaseTwoOwnershipFollowerReadsAssignmentWithoutPublishing(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	limits := validGoAccessRuntimeConfig().PhaseTwo.Scheduler.RecoveryLimits()
	flights, err := scheduler.NewFlightCoordinatorWithRecovery(limits, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	store := &fakePhaseTwoOwnershipStore{
		now: now, acquireLeaderErr: ownership.ErrLeaseBusy,
		assignment: ownership.AssignmentRecord{
			QueryGroup: "query-group-1", DesiredWorkerID: "worker-1", AssignmentGeneration: 1,
			RecordRevision: 1, ControlEpoch: 1, PlacementReason: ownership.PlacementRendezvous, AssignedAt: now,
		},
	}
	eligibility, err := scheduler.NewStaticWorkerEligibility(ownership.WorkerCompatibility{
		DeploymentProfile: "shadow", CapabilitiesDigest: "capabilities",
	})
	if err != nil {
		t.Fatal(err)
	}
	reconciler, err := scheduler.NewReconciler(scheduler.NewRouter(eligibility), store)
	if err != nil {
		t.Fatal(err)
	}
	production, err := newProductionPhaseTwoOwnership(productionPhaseTwoOwnershipDependencies{
		Store: store, WorkerID: "worker-1", Catalog: unavailableSlotCatalog{},
		Progress: unavailableScheduleProgress{}, Executor: rejectingSlotExecutor{}, Now: func() time.Time { return now },
		ControlLeaderTTL: time.Minute, Observer: observability.NopObserver{}, Reconcile: reconciler,
		Flights: flights, RecoveryLimits: limits, PostRecoveryTerminalDelay: time.Minute, QueryDeadlineReserve: 5 * time.Second,
		SnapshotRetention: time.Hour, PublicationDelayAllowance: time.Minute, SettlingWait: 30 * time.Second, LeaseTTL: 30 * time.Second, ReconcileInterval: 5 * time.Second, ContentScopes: noContentScopes,
	})
	if err != nil {
		t.Fatal(err)
	}
	leader, err := production.TryAcquireControlLeader(context.Background(), now, time.Minute)
	if err != nil || leader {
		t.Fatalf("TryAcquireControlLeader() leader=%v error=%v, want follower", leader, err)
	}
	assigned, err := production.AssignedQueryGroups(context.Background(), []execution.QueryGroupIdentity{"query-group-1"})
	if err != nil || !reflect.DeepEqual(assigned, []execution.QueryGroupIdentity{"query-group-1"}) {
		t.Fatalf("AssignedQueryGroups() assigned=%v error=%v", assigned, err)
	}
	if store.publishAssignmentCalls != 0 {
		t.Fatalf("follower published %d Assignments", store.publishAssignmentCalls)
	}
}

func TestProductionSlotObservationsBracketRealExecutionWithFrozenProvenance(t *testing.T) {
	contractRef := execution.FrozenExecutionContractRef{
		Slot:                 execution.SlotIdentity{QueryGroup: "query-group-1", EvaluationTime: 120},
		SnapshotRevision:     "snapshot-1",
		QueryRevision:        "query-1",
		ScheduleRevision:     "schedule-1",
		ScheduleSegmentStart: 60,
		DuePlanSetDigest:     "due-plan-set-1",
	}
	fence := execution.OwnerFence{
		QueryGroup: "query-group-1", OwnerID: "worker-1", OwnerEpoch: 3, LeaseToken: "lease-1",
	}
	var observations []observability.Observation
	observer := observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
		observations = append(observations, observation)
	})
	source := observedProductionSlotSource{
		next: slotSourceFunc(func(context.Context, execution.QueryGroupIdentity) (scheduler.FrozenSlot, bool, scheduler.SlotDueFacts, error) {
			return scheduler.FrozenSlot{
				Contract: contractRef,
				DuePlanTargets: execution.FrozenDuePlanTargets{
					DuePlanSetDigest: contractRef.DuePlanSetDigest,
					Plans:            []execution.PlanKey{{PlanIdentity: execution.PlanIdentity{TenantID: "tenant", BusinessID: "2", StrategyID: "7"}}},
				},
				EarliestQueryDeadlineUnixMilli: 121_000,
				RecoveryUntilUnixMilli:         721_000,
				KeepUntilUnixMilli:             797_000,
				Dispatch: scheduler.SlotDispatchContext{
					Operation: execution.OperationNormal, OwnerFence: fence, AssignmentGeneration: 1,
				},
				ExpectedNextSlot: contractRef.Slot.EvaluationTime,
			}, true, scheduler.SlotDueFacts{IntervalSeconds: 60}, nil
		}),
		observer: observer,
	}
	slot, due, _, err := source.Next(context.Background(), contractRef.Slot.QueryGroup)
	if err != nil || !due {
		t.Fatalf("observed SlotSource.Next() due=%v error=%v", due, err)
	}
	executor := observedProductionSlotExecutor{
		next: slotExecutorFunc(func(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error) {
			if got := observedStages(observations); !reflect.DeepEqual(got, []observability.Stage{
				observability.StageScheduleDue, observability.StageSlotSourceCompleted, observability.StageSlotStarted,
			}) {
				t.Fatalf("observations before real execution = %v", got)
			}
			return execution.SlotExecutionResult{Completed: true, Result: observability.ResultSuccess}, nil
		}),
		observer: observer,
	}
	request := execution.SlotExecutionRequest{
		Contract: slot.Contract, DuePlanTargets: slot.DuePlanTargets.Clone(),
		EarliestQueryDeadlineUnixMilli: slot.EarliestQueryDeadlineUnixMilli, Operation: slot.Dispatch.Operation,
		RecoveryUntilUnixMilli: slot.RecoveryUntilUnixMilli, KeepUntilUnixMilli: slot.KeepUntilUnixMilli,
		OwnerFence: slot.Dispatch.OwnerFence, ExpectedNextSlot: slot.ExpectedNextSlot, AttemptNo: 1,
	}
	if _, err := executor.Execute(context.Background(), request); err != nil {
		t.Fatalf("observed Slot executor error = %v", err)
	}
	if got := observedStages(observations); !reflect.DeepEqual(got, []observability.Stage{
		observability.StageScheduleDue, observability.StageSlotSourceCompleted, observability.StageSlotStarted, observability.StageSlotCompleted,
	}) {
		t.Fatalf("Slot observations = %v", got)
	}
	for _, observation := range observations {
		if observation.Stage == observability.StageSlotSourceCompleted {
			continue
		}
		trace := observation.Trace
		if trace.QueryGroupKey != "query-group-1" || trace.EvaluationTime != 120 ||
			trace.SnapshotRevision != "snapshot-1" || trace.QueryRevision != "query-1" ||
			trace.ScheduleRevision != "schedule-1" || trace.ScheduleSegmentStart != 60 ||
			trace.DuePlanSetDigest != "due-plan-set-1" || trace.OwnerID != "worker-1" || trace.OwnerEpoch != 3 {
			t.Fatalf("Slot observation lacks frozen provenance: %+v", observation)
		}
	}

	observations = nil
	notDue := observedProductionSlotSource{
		next: slotSourceFunc(func(context.Context, execution.QueryGroupIdentity) (scheduler.FrozenSlot, bool, scheduler.SlotDueFacts, error) {
			return scheduler.FrozenSlot{}, false, scheduler.SlotDueFacts{NotDueUntilUnix: 180, IntervalSeconds: 60}, nil
		}),
		observer: observer,
	}
	if _, due, _, err := notDue.Next(context.Background(), "query-group-1"); err != nil || due {
		t.Fatalf("not-due SlotSource.Next() due=%v error=%v", due, err)
	}
	if len(observations) != 1 || observations[0].Stage != observability.StageSlotSourceCompleted {
		t.Fatalf("not-due Slot emitted execution observations: %+v", observations)
	}
}

func TestObservedProductionSlotSourcePreservesRetryCauseBeforeRunnerReduction(t *testing.T) {
	wantErr := errors.New("test source cause")
	var observations []observability.Observation
	source := observedProductionSlotSource{
		next: slotSourceFunc(func(context.Context, execution.QueryGroupIdentity) (scheduler.FrozenSlot, bool, scheduler.SlotDueFacts, error) {
			return scheduler.FrozenSlot{}, false, scheduler.SlotDueFacts{}, &scheduler.SourceRetryError{Err: wantErr}
		}),
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	}
	if _, due, _, err := source.Next(context.Background(), "query-group-1"); due || !errors.Is(err, wantErr) {
		t.Fatalf("Next() due=%t error=%v", due, err)
	}
	if len(observations) != 2 || observations[1].Stage != observability.StageSlotSourceCompleted || observations[0].Stage != observability.StageScheduleDue ||
		observations[0].Result != observability.ResultRetrying ||
		observations[0].ReasonCode != observability.ReasonCode(contract.ReasonSlotSourceRetry) ||
		observations[0].Trace.QueryGroupKey != "query-group-1" || observations[0].Err != wantErr {
		t.Fatalf("source retry observations=%+v, want one cause-preserving retry", observations)
	}
}

func TestObservedProductionSlotSourcePreservesBlockedCauseBeforeRunnerReduction(t *testing.T) {
	wantErr := errors.New("test classified source cause")
	var observations []observability.Observation
	source := observedProductionSlotSource{
		next: slotSourceFunc(func(context.Context, execution.QueryGroupIdentity) (scheduler.FrozenSlot, bool, scheduler.SlotDueFacts, error) {
			return scheduler.FrozenSlot{}, false, scheduler.SlotDueFacts{}, &scheduler.SourceBlockedError{Err: wantErr}
		}),
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	}
	if _, due, _, err := source.Next(context.Background(), "query-group-1"); due || !errors.Is(err, wantErr) {
		t.Fatalf("Next() due=%t error=%v", due, err)
	}
	if len(observations) != 2 || observations[1].Stage != observability.StageSlotSourceCompleted || observations[0].Stage != observability.StageScheduleDue ||
		observations[0].Result != observability.ResultRetrying ||
		observations[0].ReasonCode != observability.ReasonCode(contract.ReasonBlockedExactSetUnavailable) ||
		observations[0].Trace.QueryGroupKey != "query-group-1" || observations[0].Err != wantErr {
		t.Fatalf("source blocked observations=%+v, want one cause-preserving retry", observations)
	}
}

func TestObservedProductionSlotExecutorClassifiesMissingFrozenQueryFacts(t *testing.T) {
	var observations []observability.Observation
	wantErr := fmt.Errorf("resolve frozen input closure: %w", access.ErrFrozenQueryPlanUnavailable)
	executor := observedProductionSlotExecutor{
		next: slotExecutorFunc(func(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error) {
			return execution.SlotExecutionResult{}, wantErr
		}),
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	}
	_, err := executor.Execute(context.Background(), execution.SlotExecutionRequest{})
	if !errors.Is(err, access.ErrFrozenQueryPlanUnavailable) {
		t.Fatalf("Execute() error=%v", err)
	}
	if len(observations) != 2 || observations[1].Stage != observability.StageSlotCompleted ||
		observations[1].Result != observability.ResultFailed ||
		observations[1].ReasonCode != observability.ReasonContractDeterministic {
		t.Fatalf("observations=%+v", observations)
	}
}

func TestObservedProductionSlotExecutorDoesNotReportReadinessDeferralAsFailure(t *testing.T) {
	var observations []observability.Observation
	readyAt := time.Unix(1_800_000_030, 0)
	wantErr := fmt.Errorf("wrapped readiness: %w", phaseTwoReadinessDeferredError{readyAt: readyAt})
	executor := observedProductionSlotExecutor{
		next: slotExecutorFunc(func(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error) {
			return execution.SlotExecutionResult{}, wantErr
		}),
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	}
	_, err := executor.Execute(context.Background(), execution.SlotExecutionRequest{})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Execute() error=%v, want wrapped readiness error", err)
	}
	if len(observations) != 2 || observations[1].Stage != observability.StageSlotCompleted ||
		observations[1].Result != observability.ResultRetrying || observations[1].Err != nil {
		t.Fatalf("readiness observations=%+v, want non-failure retrying completion", observations)
	}
	// A deferral is the normal pacing of a Slot, and it has to say so on the
	// completion line as the query line does. It used to carry no reason,
	// which on a retrying result normalizes to reason_not_reported: on a live
	// deployment that was every Query Group's most frequent slot_completed
	// line, and the reason label of the stage counter with it, reading as a
	// site that failed to report.
	completed := observability.NormalizeObservation(observations[1])
	if completed.ReasonCode != observability.ReasonCode(contract.ReasonQueryNotReady) {
		t.Fatalf("deferral reason=%q, want %s as the query stage says it", completed.ReasonCode, contract.ReasonQueryNotReady)
	}
	if completed.ReasonCode == observability.ReasonNotReported || completed.ReasonCode == observability.ReasonInternalUnknown || completed.ReasonCode == observability.ReasonOther {
		t.Fatalf("deferral normalizes to %q: the line reads as a fault", completed.ReasonCode)
	}
	if metricReason := observability.NormalizeMetricReason(observability.ComponentScheduler, observations[1].ReasonCode, observations[1].Result); metricReason == observability.ReasonNotReported {
		t.Fatalf("deferral metric reason=%q, want a named class", metricReason)
	}
	// And what the Slot waits for, as the query line names it.
	if facts := completed.ReadinessDeferral; facts == nil || facts.PhysicalQuery != "physical-305" || facts.Requirement != "primary" ||
		facts.ReadyAtUnixMilli != readyAt.UnixMilli() || facts.Basis != observability.ReadinessBasisReadHold || facts.ReadHoldMillis != 300_000 {
		t.Fatalf("deferral readiness facts=%+v, want the deferral's query, requirement, time, basis and hold", facts)
	}
}

// A failed attempt the Runner will retry completes retrying, with the
// failure's reason and error kept (its level, WARN, is the observability
// rule's); the same failure from a Runner that will not retry it stays the
// Slot's end, failed.
func TestAFailureTheSlotRetriesCompletesRetrying(t *testing.T) {
	wantErr := errors.New("query permit deadline elapsed")
	run := func(ctx context.Context) observability.Observation {
		var observations []observability.Observation
		executor := observedProductionSlotExecutor{
			next: slotExecutorFunc(func(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error) {
				return execution.SlotExecutionResult{}, wantErr
			}),
			observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				observations = append(observations, observation)
			}),
		}
		if _, err := executor.Execute(ctx, execution.SlotExecutionRequest{}); !errors.Is(err, wantErr) {
			t.Fatalf("Execute() error=%v", err)
		}
		return observations[len(observations)-1]
	}
	retried := run(scheduler.WithFailureRetried(context.Background()))
	if retried.Stage != observability.StageSlotCompleted || retried.Result != observability.ResultRetrying || !retried.RetryingAfterFailure ||
		!errors.Is(retried.Err, wantErr) || retried.ReasonCode == "" {
		t.Fatalf("retried completion=%+v, want retrying with the failure's reason and error", retried)
	}
	final := run(context.Background())
	if final.Result != observability.ResultFailed || final.RetryingAfterFailure {
		t.Fatalf("unretried completion=%+v, want failed", final)
	}
}

type phaseTwoReadinessDeferredError struct{ readyAt time.Time }

func (err phaseTwoReadinessDeferredError) Error() string               { return "readiness deferred" }
func (err phaseTwoReadinessDeferredError) ReadinessReadyAt() time.Time { return err.readyAt }
func (err phaseTwoReadinessDeferredError) ReadinessDeferral() *observability.ReadinessDeferralFacts {
	return &observability.ReadinessDeferralFacts{Requirement: "primary", PhysicalQuery: "physical-305",
		ReadyAtUnixMilli: err.readyAt.UnixMilli(), Basis: observability.ReadinessBasisReadHold, ReadHoldMillis: 300_000}
}

func productionRequest(fact execution.FrozenSlotContractFact, operation execution.Operation) execution.SlotExecutionRequest {
	targets, deadline, err := frozenExecutionFacts(fact)
	if err != nil {
		panic(err)
	}
	return execution.SlotExecutionRequest{
		Contract: fact.Contract, DuePlanTargets: targets, EarliestQueryDeadlineUnixMilli: deadline,
		RecoveryUntilUnixMilli: deadline + int64((10*time.Minute)/time.Millisecond),
		KeepUntilUnixMilli:     deadline + int64((11*time.Minute)/time.Millisecond),
		OwnerFence:             execution.OwnerFence{QueryGroup: fact.Contract.Slot.QueryGroup, OwnerID: "worker-1", OwnerEpoch: 1, LeaseToken: "lease-1"},
		ExpectedNextSlot:       fact.Contract.Slot.EvaluationTime, Operation: operation, AttemptNo: 1,
	}
}

type fakePhaseTwoOwnershipStore struct {
	mu  sync.Mutex
	now time.Time
	// leaderEpoch, when set, is the epoch AcquireControlLeader hands out;
	// one otherwise.
	leaderEpoch uint64
	// sweepErr, when set, is what SweepAssignments fails with after
	// recording the keep set; sweep is what it reports when it does not.
	sweepErr               error
	sweep                  ownership.AssignmentSweep
	worker                 ownership.WorkerRegistration
	assignment             ownership.AssignmentRecord
	checkErr               error
	acquireLeaderErr       error
	acquireLeaderCalls     int
	publishAssignmentCalls int
	acquireLeaseCalls      int
	releaseCalls           int
	// releaseErr is what Release answers, after counting the call.
	releaseErr error
	renewed    chan struct{}
	renewOnce  sync.Once
	// renewErr and renewLeaderErr inject the outcome of the next lease or
	// Control Leader renewal; a nil hook or a nil result renews normally.
	renewErr         func() error
	renewCalls       int
	renewLeaderErr   func() error
	renewLeaderCalls int
	// decisions is every Assignment decision published, in order, so a test
	// can read what a publication was conditioned on and what it carried.
	decisions []ownership.AssignmentDecision
	// sweeps is the keep set of every Assignment sweep asked of the store.
	sweeps []map[execution.QueryGroupIdentity]struct{}
	// rechecks is the held Query Groups of every recheck asked of the store,
	// and recheck what each answers (015 O2).
	rechecks [][]execution.QueryGroupIdentity
	recheck  ownership.AssignmentSweep
}

func (store *fakePhaseTwoOwnershipStore) renewCount() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.renewCalls
}

func (store *fakePhaseTwoOwnershipStore) renewLeaderCount() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.renewLeaderCalls
}

func (store *fakePhaseTwoOwnershipStore) RegisterWorker(_ context.Context, worker ownership.WorkerRegistration) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.worker = worker
	return nil
}

func (store *fakePhaseTwoOwnershipStore) ListReadyWorkers(
	context.Context, time.Time,
) ([]ownership.WorkerRegistration, ownership.ControlReadStats, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return []ownership.WorkerRegistration{store.worker}, ownership.ControlReadStats{Keys: 1, RoundTrips: 1}, nil
}

func (store *fakePhaseTwoOwnershipStore) ReadAssignments(
	_ context.Context,
	queryGroups []execution.QueryGroupIdentity,
) (map[execution.QueryGroupIdentity]ownership.AssignmentRecord, ownership.ControlReadStats, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	found := make(map[execution.QueryGroupIdentity]ownership.AssignmentRecord, len(queryGroups))
	for _, queryGroup := range queryGroups {
		if store.assignment.QueryGroup == queryGroup {
			found[queryGroup] = store.assignment
		}
	}
	return found, ownership.ControlReadStats{Keys: len(queryGroups), RoundTrips: 1}, nil
}

func (store *fakePhaseTwoOwnershipStore) ReadAssignment(context.Context, execution.QueryGroupIdentity) (ownership.AssignmentRecord, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.assignment.QueryGroup == "" {
		return ownership.AssignmentRecord{}, ownership.ErrAssignmentAbsent
	}
	return store.assignment, nil
}

// PublishAssignmentReporting is PublishAssignment with the holder this fake
// reports for it: none.
func (store *fakePhaseTwoOwnershipStore) PublishAssignmentReporting(ctx context.Context, authority ownership.PublicationAuthority, decision ownership.AssignmentDecision) (ownership.AssignmentRecord, ownership.HolderKind, error) {
	record, err := store.PublishAssignment(ctx, authority, decision)
	return record, "", err
}

func (store *fakePhaseTwoOwnershipStore) PublishAssignment(
	_ context.Context,
	authority ownership.PublicationAuthority,
	decision ownership.AssignmentDecision,
) (ownership.AssignmentRecord, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.publishAssignmentCalls++
	store.decisions = append(store.decisions, decision)
	store.assignment = ownership.AssignmentRecord{
		QueryGroup: decision.QueryGroup, DesiredWorkerID: decision.DesiredWorkerID,
		AssignmentGeneration: 1, RecordRevision: 1, ControlEpoch: authority.Fence.OwnerEpoch,
		PlacementReason: decision.PlacementReason, AssignedAt: decision.DecidedAt,
		ContentScope: decision.ContentScope,
	}
	return store.assignment, nil
}

func (store *fakePhaseTwoOwnershipStore) AcquireControlLeader(
	_ context.Context,
	leaderID string,
	at time.Time,
	ttl time.Duration,
) (ownership.PublicationAuthority, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.acquireLeaderCalls++
	if store.acquireLeaderErr != nil {
		return ownership.PublicationAuthority{}, store.acquireLeaderErr
	}
	epoch := store.leaderEpoch
	if epoch == 0 {
		epoch = 1
	}
	return ownership.PublicationAuthority{Fence: execution.OwnerFence{
		QueryGroup: ownership.ControlLeaderIdentity, OwnerID: leaderID, OwnerEpoch: epoch, LeaseToken: "leader-token",
	}, Deadline: at.Add(ttl)}, nil
}

func (store *fakePhaseTwoOwnershipStore) RenewControlLeader(
	_ context.Context,
	authority ownership.PublicationAuthority,
	at time.Time,
	ttl time.Duration,
) (ownership.PublicationAuthority, error) {
	store.mu.Lock()
	store.renewLeaderCalls++
	hook := store.renewLeaderErr
	store.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return ownership.PublicationAuthority{}, err
		}
	}
	authority.Deadline = at.Add(ttl)
	return authority, nil
}

func (store *fakePhaseTwoOwnershipStore) Acquire(
	_ context.Context,
	queryGroup execution.QueryGroupIdentity,
	workerID string,
	at time.Time,
	ttl time.Duration,
) (ownership.Lease, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.acquireLeaseCalls++
	return ownership.Lease{Fence: execution.OwnerFence{
		QueryGroup: queryGroup, OwnerID: workerID, OwnerEpoch: 1, LeaseToken: "lease-token",
	}, Deadline: at.Add(ttl)}, nil
}

func (store *fakePhaseTwoOwnershipStore) RenewDeclaring(
	ctx context.Context,
	fence execution.OwnerFence,
	_ string,
	at time.Time,
	ttl time.Duration,
) (ownership.Lease, error) {
	return store.Renew(ctx, fence, at, ttl)
}

func (store *fakePhaseTwoOwnershipStore) Renew(
	_ context.Context,
	fence execution.OwnerFence,
	at time.Time,
	ttl time.Duration,
) (ownership.Lease, error) {
	store.renewOnce.Do(func() {
		if store.renewed != nil {
			close(store.renewed)
		}
	})
	store.mu.Lock()
	store.renewCalls++
	hook := store.renewErr
	store.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return ownership.Lease{}, err
		}
	}
	return ownership.Lease{Fence: fence, Deadline: at.Add(ttl)}, nil
}

func (store *fakePhaseTwoOwnershipStore) CheckFence(context.Context, execution.OwnerFence) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.checkErr
}

func (store *fakePhaseTwoOwnershipStore) CheckFenceWithAssignment(
	context.Context,
	execution.OwnerFence,
) (ownership.AssignmentRecord, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.checkErr != nil {
		return ownership.AssignmentRecord{}, store.checkErr
	}
	if store.assignment.QueryGroup == "" {
		return ownership.AssignmentRecord{}, ownership.ErrAssignmentAbsent
	}
	return store.assignment, nil
}

func (store *fakePhaseTwoOwnershipStore) Release(context.Context, execution.OwnerFence) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.releaseCalls++
	return store.releaseErr
}

func (store *fakePhaseTwoOwnershipStore) Close() error { return nil }

type unavailableSlotCatalog struct{}

func (unavailableSlotCatalog) ReadInitialFrozenSchedule(context.Context, execution.QueryGroupIdentity) (execution.FrozenQueryGroupSchedule, error) {
	return execution.FrozenQueryGroupSchedule{}, errors.New("unexpected schedule read")
}

func (unavailableSlotCatalog) ReadFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error) {
	return execution.FrozenQueryGroupSchedule{}, errors.New("unexpected schedule read")
}

func (unavailableSlotCatalog) ReadScheduleRetirement(context.Context, execution.QueryGroupIdentity) (execution.EvaluationTime, bool, error) {
	return 0, false, errors.New("unexpected schedule read")
}

func (unavailableSlotCatalog) ReadSuccessorFrozenSchedule(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.FrozenQueryGroupSchedule, error) {
	return execution.FrozenQueryGroupSchedule{}, errors.New("unexpected schedule read")
}

func (unavailableSlotCatalog) NextSlotAfter(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.EvaluationTime, error) {
	return 0, errors.New("unexpected schedule read")
}

func (unavailableSlotCatalog) ReadSegmentRepair(context.Context, execution.QueryGroupIdentity, execution.EvaluationTime) (execution.SegmentRepair, bool, error) {
	return execution.SegmentRepair{}, false, errors.New("unexpected schedule read")
}

func (unavailableSlotCatalog) FreezeSlotContract(context.Context, execution.FreezeSlotContractRequest) (execution.FrozenSlotContractFact, error) {
	return execution.FrozenSlotContractFact{}, errors.New("unexpected schedule freeze")
}

type unavailableScheduleProgress struct{}

func (unavailableScheduleProgress) LoadProgress(context.Context, execution.ProgressIdentity) (execution.ProgressLoadResult, error) {
	return execution.ProgressLoadResult{}, errors.New("unexpected Progress read")
}

type fakePlanActivationSource struct {
	result execution.PlanActivationResult
}

func (source *fakePlanActivationSource) LoadActivations(
	context.Context,
	execution.PlanActivationRequest,
) (execution.PlanActivationResult, error) {
	return source.result, nil
}

// errRejectingExecutorReached is what rejectingSlotExecutor answers every
// Slot with, named so a case can tell a round that reached the executor from
// one that ended before it.
var errRejectingExecutorReached = errors.New("stale fence reached executor")

type rejectingSlotExecutor struct{}

func (rejectingSlotExecutor) Execute(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error) {
	return execution.SlotExecutionResult{}, errRejectingExecutorReached
}

type slotSourceFunc func(context.Context, execution.QueryGroupIdentity) (scheduler.FrozenSlot, bool, scheduler.SlotDueFacts, error)

func (function slotSourceFunc) Next(
	ctx context.Context,
	queryGroup execution.QueryGroupIdentity,
) (scheduler.FrozenSlot, bool, scheduler.SlotDueFacts, error) {
	return function(ctx, queryGroup)
}

type slotExecutorFunc func(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error)

func (function slotExecutorFunc) Execute(
	ctx context.Context,
	request execution.SlotExecutionRequest,
) (execution.SlotExecutionResult, error) {
	return function(ctx, request)
}

var _ scheduler.AssignmentStore = (*fakePhaseTwoOwnershipStore)(nil)
var _ ownership.LeaseStore = (*fakePhaseTwoOwnershipStore)(nil)

// steppingClock is a manual clock for renewal tests: TTL exhaustion is
// simulated by advancing it instead of waiting.
type steppingClock struct {
	mu  sync.Mutex
	now time.Time
}

func (clock *steppingClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return clock.now
}

func (clock *steppingClock) Advance(delta time.Duration) {
	clock.mu.Lock()
	clock.now = clock.now.Add(delta)
	clock.mu.Unlock()
}

type renewFailureSwitch struct {
	mu  sync.Mutex
	err error
}

func (failure *renewFailureSwitch) set(err error) {
	failure.mu.Lock()
	failure.err = err
	failure.mu.Unlock()
}

func (failure *renewFailureSwitch) get() error {
	failure.mu.Lock()
	defer failure.mu.Unlock()
	return failure.err
}

type renewalTestFixture struct {
	clock        *steppingClock
	store        *fakePhaseTwoOwnershipStore
	production   *productionPhaseTwoOwnership
	observations func() []observability.Observation
}

func newRenewalTestFixture(t *testing.T) renewalTestFixture {
	t.Helper()
	clock := &steppingClock{now: time.UnixMilli(1_700_000_000_000)}
	limits := validGoAccessRuntimeConfig().PhaseTwo.Scheduler.RecoveryLimits()
	flights, err := scheduler.NewFlightCoordinatorWithRecovery(limits, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	store := &fakePhaseTwoOwnershipStore{now: clock.Now(), renewed: make(chan struct{})}
	eligibility, err := scheduler.NewStaticWorkerEligibility(ownership.WorkerCompatibility{
		DeploymentProfile: "shadow", CapabilitiesDigest: "capabilities",
	})
	if err != nil {
		t.Fatal(err)
	}
	reconciler, err := scheduler.NewReconciler(scheduler.NewRouter(eligibility), store)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var observations []observability.Observation
	production, err := newProductionPhaseTwoOwnership(productionPhaseTwoOwnershipDependencies{
		Store: store, WorkerID: "worker-1", Catalog: unavailableSlotCatalog{},
		Progress: unavailableScheduleProgress{}, Executor: rejectingSlotExecutor{}, Now: clock.Now,
		ControlLeaderTTL: time.Minute, Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			mu.Lock()
			observations = append(observations, observation)
			mu.Unlock()
		}), Reconcile: reconciler, Flights: flights, RecoveryLimits: limits, PostRecoveryTerminalDelay: time.Minute,
		QueryDeadlineReserve: 5 * time.Second, SnapshotRetention: time.Hour, PublicationDelayAllowance: time.Minute, SettlingWait: 30 * time.Second, LeaseTTL: 30 * time.Second, ReconcileInterval: 5 * time.Second, ContentScopes: noContentScopes,
	})
	if err != nil {
		t.Fatalf("newProductionPhaseTwoOwnership() error = %v", err)
	}
	return renewalTestFixture{clock: clock, store: store, production: production, observations: func() []observability.Observation {
		mu.Lock()
		defer mu.Unlock()
		return append([]observability.Observation(nil), observations...)
	}}
}

func countLeaseRenewalObservations(observations []observability.Observation, result observability.Result, reason observability.ReasonCode) int {
	count := 0
	for _, observation := range observations {
		if observation.Component == observability.ComponentOwnership && observation.Stage == observability.StageLeaseRenewed &&
			observation.Result == result && observation.ReasonCode == reason {
			count++
		}
	}
	return count
}

func TestProductionMaintainLeaseRetriesTransientRenewFailureInsideTTL(t *testing.T) {
	fixture := newRenewalTestFixture(t)
	transient := errors.New("ownership store unreachable")
	failure := &renewFailureSwitch{}
	failure.set(transient)
	fixture.store.renewErr = failure.get
	runner, err := fixture.production.OpenQueryGroup(context.Background(), "query-group-1", fixture.clock.Now(), time.Minute)
	if err != nil {
		t.Fatalf("OpenQueryGroup() error = %v", err)
	}
	queryGroup := runner.(*productionPhaseTwoQueryGroup)
	leaseCtx, cancelLease := context.WithCancel(context.Background())
	defer cancelLease()
	leaseDone := make(chan error, 1)
	go func() { leaseDone <- runner.MaintainLease(leaseCtx, time.Millisecond, time.Minute) }()

	waitPhaseTwoCondition(t, "lease renewal retries", func() bool { return fixture.store.renewCount() >= 6 })
	select {
	case err := <-leaseDone:
		t.Fatalf("MaintainLease() returned %v while the lease was still inside its TTL", err)
	default:
	}
	if _, err := queryGroup.session.ValidateCurrent(context.Background(), fixture.clock.Now()); err != nil {
		t.Fatalf("ValidateCurrent(during transient renew failure) error = %v, want the fence still validated by the store", err)
	}
	if countLeaseRenewalObservations(fixture.observations(), observability.ResultFailed, phaseTwoControlDependencyReason) == 0 {
		t.Fatalf("observations = %+v, want retryable lease renewal failures", observedStages(fixture.observations()))
	}

	failure.set(nil)
	waitPhaseTwoCondition(t, "lease renewal recovery", func() bool {
		return countLeaseRenewalObservations(fixture.observations(), observability.ResultSuccess, observability.ReasonNone) > 0
	})
	// Every renewal line names the lease it is about: the Query Group and
	// the owner renewing it, failed and renewed alike.
	for _, observation := range fixture.observations() {
		if observation.Stage != observability.StageLeaseRenewed {
			continue
		}
		if observation.Trace.QueryGroupKey != "query-group-1" || observation.Trace.OwnerID == "" || observation.Trace.OwnerEpoch == 0 {
			t.Fatalf("lease renewal %s names %+v, want the Query Group and its owner", observation.Result, observation.Trace)
		}
	}
	select {
	case err := <-leaseDone:
		t.Fatalf("MaintainLease() returned %v after the store recovered", err)
	default:
	}

	failure.set(transient)
	fixture.clock.Advance(2 * time.Minute)
	select {
	case err := <-leaseDone:
		if !errors.Is(err, transient) {
			t.Fatalf("MaintainLease(TTL exhausted) error = %v, want the store error", err)
		}
	case <-testwait.Expired(t):
		t.Fatal("MaintainLease() kept running after the lease TTL was exhausted")
	}
	if _, err := queryGroup.session.ValidateCurrent(context.Background(), fixture.clock.Now()); !errors.Is(err, ownership.ErrStaleFence) {
		t.Fatalf("ValidateCurrent(after TTL exhausted) error = %v, want ErrStaleFence", err)
	}
}

func TestProductionMaintainLeaseReturnsAuthoritativeDecisionImmediately(t *testing.T) {
	fixture := newRenewalTestFixture(t)
	fixture.store.renewErr = func() error { return ownership.ErrStaleFence }
	runner, err := fixture.production.OpenQueryGroup(context.Background(), "query-group-1", fixture.clock.Now(), time.Minute)
	if err != nil {
		t.Fatalf("OpenQueryGroup() error = %v", err)
	}
	leaseDone := make(chan error, 1)
	go func() { leaseDone <- runner.MaintainLease(context.Background(), time.Millisecond, time.Minute) }()
	select {
	case err := <-leaseDone:
		if !errors.Is(err, ownership.ErrStaleFence) {
			t.Fatalf("MaintainLease(stale) error = %v, want ErrStaleFence", err)
		}
	case <-testwait.Expired(t):
		t.Fatal("MaintainLease() retried an authoritative stale fence decision")
	}
	if fixture.store.renewCount() != 1 {
		t.Fatalf("renew calls = %d, want a single call before giving up on a stale fence", fixture.store.renewCount())
	}
	if countLeaseRenewalObservations(fixture.observations(), observability.ResultFailed, phaseTwoControlDependencyReason) != 0 {
		t.Fatal("stale fence decision was reported as a retryable failure")
	}
}

func TestProductionMaintainControlLeaderRetriesTransientRenewFailureInsideTTL(t *testing.T) {
	fixture := newRenewalTestFixture(t)
	transient := errors.New("ownership store unreachable")
	failure := &renewFailureSwitch{}
	failure.set(transient)
	fixture.store.renewLeaderErr = failure.get
	leader, err := fixture.production.TryAcquireControlLeader(context.Background(), fixture.clock.Now(), time.Minute)
	if err != nil || !leader {
		t.Fatalf("TryAcquireControlLeader() leader=%v error=%v", leader, err)
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	leaderDone := make(chan error, 1)
	go func() {
		leaderDone <- fixture.production.MaintainControlLeader(leaderCtx, time.Millisecond, time.Minute)
	}()

	waitPhaseTwoCondition(t, "control leader renewal retries", func() bool {
		return fixture.store.renewLeaderCount() >= 6
	})
	select {
	case err := <-leaderDone:
		t.Fatalf("MaintainControlLeader() returned %v while the authority was still inside its TTL", err)
	default:
	}
	if _, err := fixture.production.ensureControlAuthority(context.Background(), fixture.clock.Now()); err != nil {
		t.Fatalf("ensureControlAuthority(during transient renew failure) error = %v", err)
	}
	if fixture.store.acquireLeaderCalls != 1 {
		t.Fatalf("acquire leader calls = %d, want the authority kept across transient renew failures", fixture.store.acquireLeaderCalls)
	}

	failure.set(nil)
	waitPhaseTwoCondition(t, "control leader renewal recovery", func() bool {
		return countLeaseRenewalObservations(fixture.observations(), observability.ResultSuccess, observability.ReasonNone) > 0
	})
	// The control leader's renewal lines name its lease too: the leader key
	// and the owner renewing it.
	for _, observation := range fixture.observations() {
		if observation.Stage != observability.StageLeaseRenewed {
			continue
		}
		if observation.Trace.QueryGroupKey == "" || observation.Trace.OwnerID == "" || observation.Trace.OwnerEpoch == 0 {
			t.Fatalf("control leader renewal %s names %+v, want the leader key and its owner", observation.Result, observation.Trace)
		}
	}

	failure.set(transient)
	fixture.clock.Advance(2 * time.Minute)
	select {
	case err := <-leaderDone:
		if !errors.Is(err, transient) {
			t.Fatalf("MaintainControlLeader(TTL exhausted) error = %v, want the store error", err)
		}
	case <-testwait.Expired(t):
		t.Fatal("MaintainControlLeader() kept running after the authority TTL was exhausted")
	}
	leader, err = fixture.production.TryAcquireControlLeader(context.Background(), fixture.clock.Now(), time.Minute)
	if err != nil || !leader || fixture.store.acquireLeaderCalls != 2 {
		t.Fatalf("TryAcquireControlLeader(after TTL exhausted) leader=%v error=%v acquires=%d, want a fresh acquisition",
			leader, err, fixture.store.acquireLeaderCalls)
	}
}

func TestProductionMaintainControlLeaderClearsAuthorityOnStaleDecision(t *testing.T) {
	fixture := newRenewalTestFixture(t)
	fixture.store.renewLeaderErr = func() error { return ownership.ErrStaleFence }
	leader, err := fixture.production.TryAcquireControlLeader(context.Background(), fixture.clock.Now(), time.Minute)
	if err != nil || !leader {
		t.Fatalf("TryAcquireControlLeader() leader=%v error=%v", leader, err)
	}
	leaderDone := make(chan error, 1)
	go func() {
		leaderDone <- fixture.production.MaintainControlLeader(context.Background(), time.Millisecond, time.Minute)
	}()
	select {
	case err := <-leaderDone:
		if !errors.Is(err, ownership.ErrStaleFence) {
			t.Fatalf("MaintainControlLeader(stale) error = %v, want ErrStaleFence", err)
		}
	case <-testwait.Expired(t):
		t.Fatal("MaintainControlLeader() retried an authoritative stale fence decision")
	}
	if fixture.store.renewLeaderCount() != 1 {
		t.Fatalf("renew leader calls = %d, want a single call before giving up on a stale fence", fixture.store.renewLeaderCount())
	}
	fixture.production.mu.Lock()
	authority := fixture.production.authority
	fixture.production.mu.Unlock()
	if authority.Fence.QueryGroup != "" {
		t.Fatalf("authority after stale decision = %+v, want cleared", authority)
	}
}

func hasObservedStage(observations []observability.Observation, stage observability.Stage) bool {
	for _, observation := range observations {
		if observation.Stage == stage {
			return true
		}
	}
	return false
}

func observedStages(observations []observability.Observation) []observability.Stage {
	stages := make([]observability.Stage, len(observations))
	for index, observation := range observations {
		stages[index] = observation.Stage
	}
	return stages
}

// Every refresh round is reported, and a failed one with where it stopped
// and what it said; the time of a succeeded round is persisted. Before this
// a failed round produced no observation of its own: the bundle reported the
// transition into the degraded state once, and a source that failed every
// round for hours was one increment and one line.
func TestProductionPhaseTwoControlReportsEveryRoundAndPersistsSuccess(t *testing.T) {
	publication := controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-current", PublicationEpoch: 2}
	failure := &controlplane.SourceRefreshFailure{Exit: controlplane.SourceRefreshExitActiveSetInvalidID,
		Err: errors.New("active strategy identity is not a canonical positive integer: element 3 of 979 is \"x\"")}
	reconciler := &fakeSourceReconciler{
		results: []controlplane.SourceRefreshResult{{}, {}, {Status: controlplane.SourceRefreshUnchanged, Observation: "observation-current", Publication: publication}},
		errs:    []error{failure, failure, nil},
	}
	repository := &fakeProductionCatalogRepository{activation: controlplane.ActivationState{
		RecordRevision: 2, Current: publication,
	}, snapshot: controlplane.PublishedSnapshot{Publication: publication,
		QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-healthy"}}}}
	activator := &fakeInitialScheduleActivator{state: repository.activation}
	var observations []observability.Observation
	now := time.Unix(1_700_000_000, 0)
	control, err := newProductionPhaseTwoControl(productionPhaseTwoControlDependencies{
		Source: fakeStrategySource{}, Planner: fakePrimaryQueryCompiler{}, Reconciler: reconciler,
		Activator: activator, Repository: repository, Schedules: &fakeScheduleProjection{},
		Progress: &fakeProductionProgressReader{}, Observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 2; index++ {
		result, err := control.Refresh(context.Background())
		if err != nil || result.Status != phaseTwoControlDegradedLastGood || !errors.Is(result.Cause, failure) {
			t.Fatalf("failed Refresh(%d)=(%#v,%v), want last good with the cause", index, result, err)
		}
	}
	if len(repository.successMarks) != 0 {
		t.Fatalf("success marks after two failed rounds = %v, want none", repository.successMarks)
	}
	result, err := control.Refresh(context.Background())
	if err != nil || result.Status != phaseTwoControlHealthy {
		t.Fatalf("succeeded Refresh()=(%#v,%v)", result, err)
	}
	if len(repository.successMarks) != 1 || !repository.successMarks[0].Equal(now) {
		t.Fatalf("success marks after a succeeded round = %v, want the round's time", repository.successMarks)
	}
	var rounds []observability.ControlSourceRoundFacts
	for _, observation := range observations {
		if observation.ControlSourceRound == nil {
			continue
		}
		if observation.Component != observability.ComponentControlPlane || observation.Stage != observability.StageSnapshotRefreshed {
			t.Fatalf("round fact on %s/%s", observation.Component, observation.Stage)
		}
		if observation.ControlSourceRound.Outcome == observability.ControlSourceRoundFailed &&
			(observation.Result != observability.ResultFailed || !errors.Is(observation.Err, failure)) {
			t.Fatalf("failed round observation = %#v, want the failure as its error", observation)
		}
		rounds = append(rounds, *observation.ControlSourceRound)
	}
	want := []observability.ControlSourceRoundFacts{
		{Outcome: observability.ControlSourceRoundFailed, Exit: "active_set_invalid_id"},
		{Outcome: observability.ControlSourceRoundFailed, Exit: "active_set_invalid_id"},
		{Outcome: observability.ControlSourceRoundSucceeded, Exit: "none"},
	}
	if !reflect.DeepEqual(rounds, want) {
		t.Fatalf("round facts = %+v, want %+v", rounds, want)
	}
	// A mark that cannot be written does not turn the round into a failure;
	// it is reported on its own, and the previous mark stands.
	reconciler.results = append(reconciler.results, controlplane.SourceRefreshResult{Status: controlplane.SourceRefreshUnchanged, Observation: "observation-current", Publication: publication})
	reconciler.errs = append(reconciler.errs, nil)
	repository.successMarkErr = errors.New("store down")
	before := len(observations)
	if result, err := control.Refresh(context.Background()); err != nil || result.Status != phaseTwoControlHealthy {
		t.Fatalf("Refresh() with the mark write failing = (%#v, %v), want healthy", result, err)
	}
	reported := false
	for _, observation := range observations[before:] {
		if observation.Result == observability.ResultFailed && observation.Err != nil && errors.Is(observation.Err, repository.successMarkErr) {
			reported = true
		}
	}
	if !reported {
		t.Fatal("the failed mark write was not reported")
	}
}

// countingCooldownStore holds no records and counts the reads.
type countingCooldownStore struct{ loads int }

func (store *countingCooldownStore) LoadQueryCooldown(context.Context, execution.QueryGroupIdentity) (scheduler.QueryCooldownRecord, bool, error) {
	store.loads++
	return scheduler.QueryCooldownRecord{}, false, nil
}

func (*countingCooldownStore) SaveQueryCooldown(context.Context, execution.OwnerFence, scheduler.QueryCooldownRecord) error {
	return nil
}

// Every query-free finalization names why no query ran, because the
// completion word does not: SNAPSHOT_UNAVAILABLE is a Slot that came after
// its recovery bound, a Snapshot that is corrupt, or one that could not be
// read until the bound passed. Each branch of the resolver, and each one's
// finalization is valid.
func TestEveryQueryFreeFinalizationNamesWhyNoQueryRan(t *testing.T) {
	plan := execution.PlanIdentity{TenantID: "tenant-a", BusinessID: "2", StrategyID: "101"}
	spec := execution.ScheduleSpec{EvaluationIntervalSeconds: 60, Alignment: 0, Timezone: "UTC"}
	planRevision, err := execution.DerivePlanScheduleRevision(spec)
	if err != nil {
		t.Fatal(err)
	}
	schedulePlan := execution.FrozenPlanSchedule{Identity: plan, ScheduleRevision: planRevision, Spec: spec}
	scheduleRevision, err := execution.DeriveQueryGroupScheduleRevision([]execution.FrozenPlanSchedule{schedulePlan})
	if err != nil {
		t.Fatal(err)
	}
	contractRef := execution.FrozenExecutionContractRef{
		Slot:             execution.SlotIdentity{QueryGroup: "query-group-1", EvaluationTime: 120},
		SnapshotRevision: "snapshot-1", QueryRevision: "query-1", ScheduleRevision: scheduleRevision,
		ScheduleSegmentStart: 60, DuePlanSetDigest: "due-1",
	}
	catalog := &fakeFrozenCatalog{
		schedule: execution.FrozenQueryGroupSchedule{Segment: execution.ScheduleSegmentFact{
			Publication: execution.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1},
			QueryGroup:  "query-group-1", QueryRevision: "query-1", ScheduleRevision: scheduleRevision, Start: 60,
		}, Plans: []execution.FrozenPlanSchedule{schedulePlan}},
		fact: execution.FrozenSlotContractFact{Contract: contractRef, DuePlans: []execution.DuePlan{{
			Identity: plan, ScheduleRevision: planRevision, ScheduleSpec: spec, CompletionDeadlineUnixMilli: 180_000,
		}}, Requirements: []execution.DataRequirement{{Consumers: []execution.DataRequirementConsumer{{
			Consumer: execution.ConsumerRef{Plan: plan}, ConsumerDeadlineUnixMilli: 180_000, DownstreamExecutionReserveMilliSec: 5_000,
		}}}}},
	}
	repository := &fakeProductionCatalogRepository{snapshot: controlplane.PublishedSnapshot{
		Publication: controlplane.SnapshotPublicationRef{SnapshotRevision: "snapshot-1", PublicationEpoch: 1},
		QueryGroups: []controlplane.QueryGroup{{Identity: "query-group-1", QueryPlan: execution.QueryPlanFacts{QueryRevision: "query-1"}}},
	}}
	// The clock answers each read with the next instant: before the bound,
	// then at it, so a resolve that outlasts the bound can be reached. A
	// request whose replay has not expired reads the clock once before the
	// resolve and once after it.
	var instants []int64
	resolver, err := newProductionFrozenExecution(catalog, repository, func() time.Time {
		at := instants[0]
		if len(instants) > 1 {
			instants = instants[1:]
		}
		return time.UnixMilli(at)
	})
	if err != nil {
		t.Fatal(err)
	}
	request := productionRequest(catalog.fact, execution.OperationNormal)
	before, bound := request.RecoveryUntilUnixMilli-1, request.RecoveryUntilUnixMilli
	for _, test := range []struct {
		name     string
		expired  bool
		readErr  error
		instants []int64
		mode     execution.FinalizationMode
		cause    execution.CompletionCause
	}{
		{"past the replay's reach", true, nil, []int64{before}, execution.FinalizationGapSkipped, execution.CauseExpiredReplay},
		{"after the bound, nothing resolved", false, nil, []int64{bound}, execution.FinalizationSnapshotUnavailable, execution.CauseExpiredReplay},
		{"resolved, but the bound passed meanwhile", false, nil, []int64{before, bound}, execution.FinalizationSnapshotUnavailable, execution.CauseExpiredReplay},
		{"a corrupt Snapshot, on a live Slot", false, &controlplane.PersistedSnapshotCorruptError{Err: errors.New("bad bytes")}, []int64{before}, execution.FinalizationSnapshotUnavailable, execution.CauseSnapshotCorrupt},
		{"a Snapshot unreadable until the bound", false, controlplane.ErrSnapshotUnavailable, []int64{before, bound}, execution.FinalizationSnapshotUnavailable, execution.CauseSnapshotUnavailablePastBound},
		{"another resolve failure until the bound", false, errors.New("store refused"), []int64{before, bound}, execution.FinalizationSnapshotUnavailable, execution.CauseResolveFailedPastBound},
	} {
		// The degraded pool having the Query Group, held or still to probe,
		// names a Slot given up as an expired replay the pool's; it changes
		// nothing a failed read decided.
		var outsidePool execution.QueryFreeFinalization
		for _, pool := range []struct{ held, probe bool }{{}, {held: true}, {probe: true}} {
			instants, catalog.readErr = test.instants, test.readErr
			request.ReplayExpired = test.expired
			request.QueryCooldownHeld, request.QueryCooldownProbe = pool.held, pool.probe
			want := test.cause
			if (pool.held || pool.probe) && want == execution.CauseExpiredReplay {
				want = execution.CauseQueryCooldown
			}
			finalization, err := resolver.ResolveFinalization(context.Background(), request)
			if err != nil || finalization.Mode != test.mode || finalization.Cause != want {
				t.Fatalf("%s, pool %+v: %+v, %v; want %s under %s", test.name, pool, finalization, err, test.mode, want)
			}
			if err := finalization.Validate(request); err != nil {
				t.Fatalf("%s, pool %+v: the finalization is not valid: %v", test.name, pool, err)
			}
			// The pool changes the cause and nothing written down: the
			// completion's word, and so the gap marker's, is the same.
			if !pool.held && !pool.probe {
				outsidePool = finalization
			} else if finalization.ReasonCode != outsidePool.ReasonCode || finalization.Mode != outsidePool.Mode {
				t.Fatalf("%s, pool %+v: %s %s, outside the pool %s %s", test.name, pool,
					finalization.Mode, finalization.ReasonCode, outsidePool.Mode, outsidePool.ReasonCode)
			}
		}
	}
}

// The completion line names whose the Slot is, from the request's due Plans:
// each strategy once, sorted and bounded, with the counts over every Plan.
// A request without Plans names none.
func TestTheSlotCompletionLineNamesItsStrategies(t *testing.T) {
	var observations []observability.Observation
	executor := observedProductionSlotExecutor{
		next: slotExecutorFunc(func(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error) {
			return execution.SlotExecutionResult{Completed: true, CompletionKind: execution.CompletionFull}, nil
		}),
		observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
			observations = append(observations, observation)
		}),
	}
	plan := func(business, strategy string, shard int) execution.PlanKey {
		return execution.PlanKey{PlanIdentity: execution.PlanIdentity{TenantID: "system", BusinessID: business, StrategyID: strategy}, ShardIndex: shard}
	}
	request := execution.SlotExecutionRequest{DuePlanTargets: execution.FrozenDuePlanTargets{Plans: []execution.PlanKey{
		plan("3", "17", 0), plan("2", "12", 0), plan("2", "11", 1), plan("3", "16", 0),
		plan("2", "11", 0), plan("3", "14", 0), plan("2", "15", 0), plan("3", "13", 0),
	}}}
	if _, err := executor.Execute(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if len(observations) != 2 || observations[1].Stage != observability.StageSlotCompleted {
		t.Fatalf("observations=%+v", observations)
	}
	scope := observations[1].PlanScope
	if scope == nil || !reflect.DeepEqual(scope.StrategyIDs, []string{"11", "12", "13", "14", "15"}) || scope.StrategyCount != 7 ||
		!reflect.DeepEqual(scope.BusinessIDs, []string{"2", "3"}) || scope.BusinessCount != 2 {
		t.Fatalf("slot_completed plan scope = %+v, want strategies 11-15 of 7 and businesses 2, 3 of 2", scope)
	}
	observations = nil
	if _, err := executor.Execute(context.Background(), execution.SlotExecutionRequest{}); err != nil {
		t.Fatal(err)
	}
	if len(observations) != 2 || observations[1].PlanScope != nil {
		t.Fatalf("a request without Plans scoped its line as %+v", observations[len(observations)-1].PlanScope)
	}
}

// The completion line names what its primary query had asked for when that
// query came back unavailable, from the result; a Slot whose queries
// answered names none.
func TestTheSlotCompletionLineNamesTheRequestTargetsOfAnUnavailableQuery(t *testing.T) {
	asked := &observability.RequestTargetsFacts{Count: 1, Digest: "0123456789abcdef",
		Targets: []observability.RequestTarget{{TableID: "system.cpu", FieldName: "usage", SpaceUID: "bkcc__2"}}}
	for _, test := range []struct {
		name   string
		result execution.SlotExecutionResult
		want   *observability.RequestTargetsFacts
	}{
		{"unavailable", execution.SlotExecutionResult{Completed: true, CompletionKind: execution.CompletionUnavailable,
			QueryAvailability: execution.QueryAvailabilityUnavailable, QueryUnavailableTargets: asked}, asked},
		{"answered", execution.SlotExecutionResult{Completed: true, CompletionKind: execution.CompletionFull,
			QueryAvailability: execution.QueryAvailabilityAvailable}, nil},
	} {
		var observations []observability.Observation
		executor := observedProductionSlotExecutor{
			next: slotExecutorFunc(func(context.Context, execution.SlotExecutionRequest) (execution.SlotExecutionResult, error) {
				return test.result, nil
			}),
			observer: observability.ObserverFunc(func(_ context.Context, observation observability.Observation) {
				observations = append(observations, observation)
			}),
		}
		if _, err := executor.Execute(context.Background(), execution.SlotExecutionRequest{}); err != nil {
			t.Fatal(err)
		}
		if len(observations) != 2 || observations[1].Stage != observability.StageSlotCompleted || observations[1].RequestTargets != test.want {
			t.Fatalf("%s: slot_completed request targets %+v, want %+v", test.name, observations[len(observations)-1].RequestTargets, test.want)
		}
	}
}
