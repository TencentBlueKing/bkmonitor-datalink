// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"context"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// QueryProvider is the only external query boundary. The phase-two Access
// module provides the UQ implementation without importing UQ server modules.
type QueryProvider interface {
	Execute(context.Context, QueryAttempt, ProviderSeriesSink) (ProviderCompletion, error)
}

// QueryExecutionSource streams one frozen execution to the Coordinator. Access
// never receives evaluation or side-effect ports.
type QueryExecutionSource interface {
	Execute(context.Context, QueryExecutionRequest, QueryExecutionConsumer) (QueryExecutionCompletion, error)
}

// DimensionValuesSource is a QueryExecutionSource that can also list the
// values the dimensions of a frozen execution's Query Group hold, as its
// provider lists them, at most limit of each, keyed by dimension: what a
// Query Group whose read whole the provider timed out, no value of it ever
// delivered, is cut by at its cold start (015 C2 section 4.9, (d)). The
// values are a shape, never a completeness: a list may be cut short without
// saying so, or name values no series holds now.
//
// budget bounds the listing on the clock its queries are timed on, so a
// listing and the reads after it share one clock.
type DimensionValuesSource interface {
	DimensionValues(ctx context.Context, request QueryExecutionRequest, dimensions []string, limit int, budget time.Duration) (map[string][]string, error)
}

// DimensionValuesProvider is a QueryProvider that can list the values the
// dimensions of a physical query's series hold (DimensionValuesSource).
type DimensionValuesProvider interface {
	DimensionValues(ctx context.Context, spec PhysicalQuerySpec, dimensions []string, limit int, budget time.Duration) (map[string][]string, error)
}

type SequencingScope struct {
	Slot      SlotIdentity
	StateKeys []StateKeyIdentity
	GapKeys   []PlanGapIdentity
}

type SideEffectSequencer interface {
	Sequence(context.Context, SequencingScope, func(context.Context) error) error
}

type Evaluator interface {
	Evaluate(context.Context, EvaluationRequest) (EvaluationResult, error)
}

// SideEffectAdmitter checks current ownership and activation facts. Its result
// is intentionally not a reusable ticket; the worker checks it again before
// publishing events.
type SideEffectAdmitter interface {
	Check(context.Context, SideEffectAdmissionRequest) (SideEffectAdmissionResult, error)
	// CheckActivation is Check without the owner fence: the activation facts
	// alone. It is for an admission whose next write runs the full fence in
	// its own script -- the Progress commit -- so the fence is read once, at
	// the write, rather than once before it and again inside it.
	CheckActivation(context.Context, SideEffectAdmissionRequest) (SideEffectAdmissionResult, error)
	// CheckOwnerFence is Check without the activation: the owner fence
	// alone. It is for a write whose own script does not run the fence - a
	// gap statement, an event, the no-data memory and its ends - checked
	// just before it, the activation having been read where the step was
	// admitted (CheckActivation).
	CheckOwnerFence(context.Context, FrozenExecutionContractRef, OwnerFence) error
}

type GapGuardStore interface {
	LoadGaps(context.Context, GapLoadRequest) (GapLoadResult, error)
	// LoadGapsInto emits one validated fact at a time, in request order. It
	// does not retain emitted facts and stops before the next read when accept
	// fails or the context is canceled. The caller owns accepted references.
	LoadGapsInto(context.Context, GapLoadRequest, func(GapGuardSnapshot) error) error
	ApplyGap(context.Context, GapGuardApplyRequest) (GapGuardApplyResult, error)
}

// HostBusiness answers which business the CMDB index holds a host under.
//
// One host per call rather than a batch, because the index is an in-process
// snapshot and the call is a map read: a batch interface would suggest a round
// trip that is not there and would need its own partial-answer semantics for a
// failure that cannot happen.
//
// The three answers are distinct and the caller needs all three. A host CMDB
// holds under this business is expected; one it holds under another has left,
// which is what stops a departed host being reported absent forever; and one it
// does not hold is neither - not expected, and not something that left.
type HostBusiness interface {
	// LookupHostBusiness returns the business the host identity belongs to, and
	// false when the index does not hold it. The identity is "address|cloud".
	LookupHostBusiness(identity string) (string, bool)
	// HostIndexResolved reports whether this process holds an index it can
	// answer from at all.
	//
	// It is separate from the lookup because the lookup cannot carry it. "Not
	// held" is the safe answer for one host -- a host nobody has heard of is
	// not expected -- but the same answer given to every host, because no
	// index has been built, is not an answer about hosts at all, and a caller
	// that cannot tell the two apart reads a cold index as a target that
	// resolved to nobody. It is a method rather than a field on the answer so
	// that a caller asking about a whole target asks once.
	//
	// hosts is how many the caller is asking about. An index that cannot be
	// answered from is a dependency down for a caller with hosts to ask about,
	// and nothing at all for one with none: a no-data Plan of a tenant without
	// hosts asks this every round.
	HostIndexResolved(hosts int) bool
}

// TenantHostBusiness is a HostBusiness that answers each tenant from its own
// CMDB cache: a Plan's hosts are its tenant's, and another tenant's are under
// keys of their own.
type TenantHostBusiness interface {
	HostBusiness
	ForTenant(tenant string) HostBusiness
}

// HostBusinessFor is the tenant's view of hosts: its own answers when hosts
// answers per tenant, hosts itself otherwise.
func HostBusinessFor(hosts HostBusiness, tenant string) HostBusiness {
	if tenants, ok := hosts.(TenantHostBusiness); ok {
		return tenants.ForTenant(tenant)
	}
	return hosts
}

// PlanNoDataStore holds what each Plan remembers about absence between Slots.
// A Slot's round reads it in parts (PlanNoDataRosterReader); LoadNoData reads
// a record whole, for the readers that want one whole and small.
type PlanNoDataStore interface {
	PlanNoDataRosterReader
	LoadNoData(context.Context, NoDataLoadRequest) (NoDataLoadResult, error)
	ApplyNoData(context.Context, NoDataApplyRequest) (NoDataApplyResult, error)
}

// NoDataManualCloseReader reads, for some fingerprints, the time a user's
// manual close of each was recorded (decision-024); absent when none was.
type NoDataManualCloseReader interface {
	ReadNoDataManualCloses(ctx context.Context, tenantID, strategyID string, fingerprints []string) (map[string]int64, error)
}

type EventSink interface {
	// WriteBatch returns nil only after the whole batch has received its
	// broker ACK. A non-nil error means that ACK is unknown; callers must not
	// advance Runtime State or Progress.
	WriteBatch(context.Context, []contract.TriggerEventV1) error
}

// OpenAlertCopy is the process copy of the alert consumer's open alert set,
// as the worker drives it: the trigger asks it through contract.OpenAlertSet
// on every evaluation, the worker tells it once a Slot which Plans it
// evaluates, those it has no series of too, so their strategies are in its
// next read, or read at once when the Query Group is new here, and tells it
// which envelopes the sink took so it can keep itself current while the
// consumer's publication is unavailable.
type OpenAlertCopy interface {
	contract.OpenAlertSet
	TrackPlans(context.Context, QueryGroupIdentity, []TrackedPlan)
	Acknowledged([]contract.TriggerEventV1)
}

// TrackedPlan is a Plan a Slot evaluates and how often: what is known of its
// strategy's alerts is kept for as long as its next Slot may take to come.
type TrackedPlan struct {
	Identity PlanIdentity
	Period   time.Duration
	// Gated is a Plan whose RECOVERYs ask the set before they go: one on the
	// consumer's protocol. Another's has no use for what is open.
	Gated bool
}

// OpenAlertKeeper is an OpenAlertCopy whose record of the open alerts is kept
// outside the process, where the consumer's own set cannot be read: the
// worker has it written before the alerts a Slot opens are sent and after the
// ones it ends were taken; it is read as the Slot's Plans are tracked. None of
// it fails a Slot. Optional: a copy that does not implement it keeps nothing.
type OpenAlertKeeper interface {
	KeepOpening(context.Context, []contract.TriggerEventV1)
	KeepAcknowledged(context.Context, []contract.TriggerEventV1)
}

type StateStore interface {
	LoadRuntime(context.Context, StatePreflightRequest) (StatePreflightResult, error)
	AdmitRuntime(context.Context, StateApplyRequest) (StateAdmissionResult, error)
	ApplyRuntime(context.Context, StateApplyRequest) (StateApplyResult, error)
	// RenewFrozenRuntime keeps alive the keys of series that were read and will
	// not be written this Slot.
	//
	// Required rather than an optional extension a store may be asserted for.
	// A key life is exactly the kind of guarantee that fails silently when one
	// implementation quietly lacks the method: every test double would have it,
	// production would not, and the only symptom would be the state loss this
	// exists to stop, arriving months later and looking like a warming series.
	RenewFrozenRuntime(context.Context, FrozenStateRenewalRequest) (FrozenStateRenewalResult, error)
	// ReleaseSlotWitnesses lets go of what the Slot's preflights kept for its
	// writes once its attempt is done applying: the witnesses of the series it
	// left unwritten are taken by no write. Required for the same reason
	// RenewFrozenRuntime is: a store that lacked it would hold a round's worth
	// between rounds, and nothing would say so.
	ReleaseSlotWitnesses(SlotIdentity)
	// ReleaseRuntimeWitnesses lets go of what the Slot's preflights kept of
	// the keys a window read, once the window has landed: its writes took
	// theirs, and nothing of the attempt takes the rest. Required for the
	// same reason: a store that lacked it would hold every key the Slot
	// leaves unwritten to the attempt's end, beside the share the Slot is
	// cut by (014 next9, the skip-on cell of ④ §7 item 4).
	ReleaseRuntimeWitnesses(SlotIdentity, []StateKeyIdentity)
}

type ProgressStore interface {
	LoadProgress(context.Context, ProgressIdentity) (ProgressLoadResult, error)
	BeginSlot(context.Context, ProgressBeginRequest) (ProgressBeginResult, error)
	CommitProgress(context.Context, ProgressCommitRequest) (ProgressCommitResult, error)
}

type Observer = observability.Observer
