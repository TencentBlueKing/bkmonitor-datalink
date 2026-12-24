// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"errors"
	"fmt"
	"slices"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// ProviderRealtime is a Query Group whose input is not queried: its result
// table's realtime items are read from the inner Kafka topic Databus cleans
// them into, one period a Slot (016). Its Slot's source is the period
// source, not a query provider.
const ProviderRealtime ProviderKind = "realtime"

// RealtimePeriodSeconds is the period a realtime Query Group's Slot is: the
// one aggregation interval a realtime item may have (016 section 5.4, any
// other refused REALTIME_INTERVAL_UNSUPPORTED).
const RealtimePeriodSeconds = 60

// RealtimeCompletionDeadlineOffsetSeconds is how long after its evaluation
// time a realtime Plan's Slot is due (ScheduleSpec.CompletionDeadlineOffsetSeconds),
// two of its periods: its period [s, s+60) closes by the
// clock at s+150 at the latest (realtimeperiod.PeriodClosing, L 30 s and
// Lmax 60 s), which for a Slot T reading [T-60, T) is T+90, past the T+60
// a period's offset would leave it. Due by T+120 it still reads that period
// as a live round, the downstream reserve and the evaluation within the
// 30 s left, rather than past its deadline as a replay or not at all.
const RealtimeCompletionDeadlineOffsetSeconds = 2 * RealtimePeriodSeconds

// RealtimeInputFacts is a realtime Query Group's input
// (QueryPlanFacts.Realtime): the topic of one result table.
type RealtimeInputFacts struct {
	// ResultTableID is the result table whose realtime items the group's
	// Plans are.
	ResultTableID string
	// Cluster is the Kafka cluster the table's channel record names; its
	// brokers and credentials are the deployment's, from its values and
	// Secret, never from the record.
	Cluster string
	// Topic is the inner topic the table's rows are cleaned into.
	Topic string
	// SourceKind is the clean rules the table's rows were written by, one of
	// contract.RealtimeSourceKinds: how a row projects to its series'
	// labels. A channel whose source is not resolved yet is not compiled.
	SourceKind string
	// PeriodSeconds is the period one Slot of the group is
	// (RealtimePeriodSeconds).
	PeriodSeconds uint32
	// Partitions is the topic's partitions, P, for a group split by salt (016 section 4): what each of its pieces reads
	// the partitions of (SaltPartitions). Zero for every other group, and left out of its encoding, so a group that is
	// not split by salt keeps its identity whatever the topic's partitions.
	Partitions int32 `json:",omitempty"`
	// The metrics the group references are not here: they are its Plans'
	// own (EvaluationPlanV2.Realtime.Metric), and change with every item
	// added or removed, which would move the group's revision with them.
}

// Validate reports why facts cannot be a realtime Query Group's input, nil
// when they can be.
func (facts RealtimeInputFacts) Validate() error {
	switch {
	case facts.ResultTableID == "" || facts.Cluster == "" || facts.Topic == "":
		return errors.New("alarmd execution: a realtime input names its result table, cluster and topic")
	case !slices.Contains(contract.RealtimeSourceKinds(), facts.SourceKind):
		return fmt.Errorf("alarmd execution: realtime source kind %q is not one of %v", facts.SourceKind, contract.RealtimeSourceKinds())
	case facts.PeriodSeconds != RealtimePeriodSeconds:
		return fmt.Errorf("alarmd execution: realtime period %d s, want %d s", facts.PeriodSeconds, RealtimePeriodSeconds)
	case facts.Partitions < 0:
		return fmt.Errorf("alarmd execution: realtime topic of %d partitions", facts.Partitions)
	}
	return nil
}

// realtimeFacts reports why facts are not a realtime Query Group's
// (BuildQueryPlanFacts): its provider is ProviderRealtime exactly when it
// carries a realtime input, the input holds (RealtimeInputFacts.Validate),
// it names its tenant and business, and it carries none of what a query
// provider is asked - nothing reads them, and a group that set them would
// read as a query it is not.
func (facts QueryPlanFacts) realtimeFacts() error {
	switch {
	case facts.Provider != ProviderRealtime || facts.Realtime == nil:
		return errors.New("alarmd execution: a realtime input is the realtime provider's, and the realtime provider's input is one")
	case facts.TenantID == "" || facts.BusinessID == "":
		return errors.New("alarmd execution: a realtime query group names its tenant and business")
	case facts.ProviderRouteRef != "" || len(facts.QueryList) != 0 || facts.PromQL != nil || len(facts.TSDBMap) != 0 ||
		facts.MetricMerge != "" || facts.NamedOutputs != nil || facts.QueryStepMillis != 0:
		return errors.New("alarmd execution: a realtime query group carries no query a provider is asked")
	}
	return facts.Realtime.Validate()
}

// The proof a realtime Plan's point-threshold levels carry (016 section 11,
// first item): a level that judges each point against its thresholds alone
// proves a point abnormal from the points that arrived, whatever did not
// arrive, so a period its source read PARTIAL still opens its alert. The
// period source's PARTIAL evidence is the kind already defined for that
// claim - only points that did not arrive are missing, and the records that
// did will not change (PartialEvidenceOmissionStable) - at
// RealtimePartialEvidenceVersion; the period source and the compile both read
// these, so the proof and the evidence agree by construction.
const (
	RealtimePointThresholdRuleID      = "realtime_point_threshold"
	RealtimePointThresholdRuleVersion = 1
	RealtimePartialEvidenceVersion    = 1
	realtimePartialProofDomain        = "alarmd-realtime-partial-proof-v1"
)

// realtimePartialProof is the proof, its digest over the rule and the
// evidence it is checked against.
var realtimePartialProof = func() PartialProofRef {
	proof := PartialProofRef{EvidenceKind: PartialEvidenceOmissionStable, EvidenceVersion: RealtimePartialEvidenceVersion,
		RuleID: RealtimePointThresholdRuleID, RuleVersion: RealtimePointThresholdRuleVersion}
	digest, err := contract.DeriveCanonicalDigestV2(realtimePartialProofDomain, struct {
		RuleID          string `json:"rule_id"`
		RuleVersion     uint32 `json:"rule_version"`
		EvidenceKind    string `json:"evidence_kind"`
		EvidenceVersion uint32 `json:"evidence_version"`
	}{proof.RuleID, proof.RuleVersion, proof.EvidenceKind, proof.EvidenceVersion})
	if err != nil {
		panic("alarmd execution: realtime partial proof: " + err.Error())
	}
	proof.ProofDigest = digest
	return proof
}()

// RealtimePointThresholdProof is the proof a realtime Plan's point-threshold
// level carries with PartialProvableAbnormalOnly.
func RealtimePointThresholdProof() PartialProofRef { return realtimePartialProof }
