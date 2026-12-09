package controlplane

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategy"
)

// ScheduleActivationReconciler is called only by the current Control Leader.
// It turns each confirmed publication into one atomic activation and Schedule
// timeline transition. Workers only read the persisted winner.
type ScheduleActivationReconciler struct {
	repository     *RedisCatalogRepository
	compiler       RuntimePlanCompiler
	stateSemantics strategy.StateSemantics
	progress       ScheduleActivationProgressReader
	now            func() time.Time
	// scopes, when set, is told which Query Groups change content and to
	// what before the cutover is written (decision-016 batch 3). See
	// ContentScopeWriter and WithContentScopeWriter.
	scopes ContentScopeWriter
	// repairs, when set, names the Query Groups the Workers report meeting
	// an unreadable timeline for; the reconciler reads each again and
	// rewrites the ones it cannot decode either. See WithTimelineRepairs.
	repairs TimelineRepairSource
}

type ScheduleActivationProgressReader interface {
	LoadProgress(context.Context, execution.ProgressIdentity) (execution.ProgressLoadResult, error)
}

// ContentScopeWriter writes the content each changing Query Group is about
// to be published with into its Assignment record, before the Segment that
// carries that content is cut. A Slot frozen from the new Segment declares
// the new digest; if the record still named only the old one the fence would
// refuse it (CONTENT_MOVED) until the next reconcile round caught up, which
// is one round's worth of refused Slots on every publication. Written first,
// the record already names the new content (pending under a live lease, and
// the fence admits the pending scope) by the time any Segment says it.
//
// It is advisory to the cutover: an error is reported by the implementation
// and the activation proceeds, because the reconcile round writes the same
// scopes within one round and a publication must not fail for it. What
// counts as declaring, and whether the fleet takes part at all, is the
// implementation's to decide -- it is the same gate the reconcile round
// uses, so the two never disagree on whether a scope is written.
type ContentScopeWriter interface {
	PublishContentScopes(context.Context, map[execution.QueryGroupIdentity]execution.ObjectDigest)
}

// WithContentScopeWriter attaches the writer the cutover tells first.
func (reconciler *ScheduleActivationReconciler) WithContentScopeWriter(writer ContentScopeWriter) *ScheduleActivationReconciler {
	if reconciler != nil {
		reconciler.scopes = writer
	}
	return reconciler
}

// contentChanges is what the new publication says about each Query Group
// whose content differs from the previous activation's, or which the
// previous activation did not have: the digest its Segment is about to
// carry. Unchanged Query Groups are left out; their records already name it.
func contentChanges(published PublishedContent, previous map[execution.QueryGroupIdentity]execution.ObjectDigest) map[execution.QueryGroupIdentity]execution.ObjectDigest {
	changes := make(map[execution.QueryGroupIdentity]execution.ObjectDigest)
	for identity, entry := range published.Groups {
		if entry.Digest == "" {
			continue
		}
		if old, had := previous[identity]; had && old == entry.Digest {
			continue
		}
		changes[identity] = entry.Digest
	}
	return changes
}

const maxReappearedQueryGroupFailureSamples = 8

func NewScheduleActivationReconciler(
	repository *RedisCatalogRepository,
	compiler RuntimePlanCompiler,
	stateSemantics strategy.StateSemantics,
	now func() time.Time,
) (*ScheduleActivationReconciler, error) {
	if repository == nil || compiler == nil || now == nil || !validStateSemantics(stateSemantics) {
		return nil, errors.New("alarmd controlplane: invalid Schedule activation reconciler")
	}
	return &ScheduleActivationReconciler{repository: repository, compiler: compiler,
		stateSemantics: stateSemantics, now: now}, nil
}

func NewScheduleActivationReconcilerWithProgress(
	repository *RedisCatalogRepository,
	compiler RuntimePlanCompiler,
	stateSemantics strategy.StateSemantics,
	progress ScheduleActivationProgressReader,
	now func() time.Time,
) (*ScheduleActivationReconciler, error) {
	reconciler, err := NewScheduleActivationReconciler(repository, compiler, stateSemantics, now)
	if err != nil {
		return nil, err
	}
	if progress == nil {
		return nil, errors.New("alarmd controlplane: Schedule activation Progress reader is required")
	}
	reconciler.progress = progress
	return reconciler, nil
}

// Ensure activates the publication. A cutover refused because an open
// Segment it would close starts at or after the boundary (the activation
// before was cut in the same second, or on a clock ahead of this one) is
// cut once more at the first boundary past every such Segment: the
// activation boundary only moves forward, so a Query Group the publication
// leaves is retired at a boundary after its open Segment starts, and drains.
func (reconciler *ScheduleActivationReconciler) Ensure(
	ctx context.Context,
	publication SnapshotPublicationRef,
) (ActivationState, error) {
	state, err := reconciler.ensure(ctx, publication, 0)
	var behind *boundaryBehindError
	if errors.As(err, &behind) {
		return reconciler.ensure(ctx, publication, behind.floor)
	}
	return state, err
}

// ensure is Ensure with the boundary of a new publication's cutover at the
// clock's second or floor, whichever is later.
func (reconciler *ScheduleActivationReconciler) ensure(
	ctx context.Context,
	publication SnapshotPublicationRef,
	floor execution.EvaluationTime,
) (state ActivationState, err error) {
	failureStage := ActivationFailureStageActivationLoad
	failureClass := ActivationFailureClassOther
	failureCounts := ActivationFailure{}
	defer func() { err = wrapActivationFailure(failureStage, failureClass, err, failureCounts) }()

	if reconciler == nil || reconciler.repository == nil || reconciler.compiler == nil || reconciler.now == nil || publication.validate() != nil {
		return ActivationState{}, errors.New("alarmd controlplane: valid Schedule activation publication is required")
	}
	failureClass = ActivationFailureClassDependencyIO
	// A body without its header reads as an activation to every reader, and
	// every guarded write compares against the header: without it each
	// cutover below is refused on every round. It is written back first, as
	// the body describes it; with both gone this does nothing and the first
	// activation below takes over, as before.
	if _, err := reconciler.repository.RebuildActivationHeader(ctx); err != nil {
		return ActivationState{}, err
	}
	previous, err := reconciler.repository.LoadActivation(ctx)
	if errors.Is(err, ErrActivationBodyMissing) {
		// The header is here without its body. The first activation refuses
		// any header, so taking that path left every round refused for as
		// long as the header stayed - it has no TTL. The body is recovered
		// instead, then this round goes on as it would have.
		outcome, rebuildErr := reconciler.repository.RebuildActivationBody(ctx)
		if outcome != "" {
			reconciler.repository.rebuilds.add(outcome)
		}
		if rebuildErr != nil {
			return ActivationState{}, rebuildErr
		}
		previous, err = reconciler.repository.LoadActivation(ctx)
	}
	if errors.Is(err, ErrActivationUnavailable) {
		failureStage, failureClass = ActivationFailureStageCompile, ActivationFailureClassOther
		initial, buildErr := NewInitialScheduleActivator(
			reconciler.repository, reconciler.compiler, reconciler.stateSemantics, reconciler.now,
		)
		if buildErr != nil {
			return ActivationState{}, buildErr
		}
		return initial.Ensure(ctx, publication)
	}
	if err != nil {
		return ActivationState{}, err
	}
	if previous.SchemaVersion != activationSchemaVersion {
		failureStage, failureClass = ActivationFailureStageCurrentRecovery, ActivationFailureClassProjectionConflict
		return ActivationState{}, fmt.Errorf("alarmd controlplane: activation schema %q is not one this build activates from", previous.SchemaVersion)
	}
	reported := reconciler.reportedTimelines()
	// A Query Group the activation read left out because its timeline did
	// not decode, or its key was gone, is named as the Workers name theirs:
	// its records are not in previous.Plans, which says it is unread, never
	// that it left. Under the current publication only those two are rebuilt
	// and rewritten or opened again below; a cutover to a new publication
	// reads every one of them and rewrites or reopens only those, leaving one
	// another schema wrote as it is.
	rebuildable := rebuildableSkipped(previous.SkippedTimelines)
	if len(previous.SkippedTimelines) > 0 {
		merged := make(map[execution.QueryGroupIdentity]struct{}, len(reported)+len(previous.SkippedTimelines))
		for queryGroup := range reported {
			merged[queryGroup] = struct{}{}
		}
		for _, skipped := range previous.SkippedTimelines {
			merged[skipped.QueryGroup] = struct{}{}
		}
		reported = merged
	}
	if previous.Current == publication {
		failureStage, failureClass = ActivationFailureStageCurrentRecovery, ActivationFailureClassProjectionConflict
		active, loadErr := reconciler.repository.LoadActiveQueryGroupSet(ctx, previous.ActiveQGSetRef)
		if loadErr != nil {
			return ActivationState{}, loadErr
		}
		// A reported unreadable timeline is looked at first, on the current
		// publication: without a new one nothing else reads it again. The
		// held reactivation below then starts from whatever this wrote; the
		// two are separate writes because they answer separate facts, and a
		// round has both only while both are pending.
		repairing := withoutNewerFormat(reported, previous.SkippedTimelines)
		if len(repairing) > 0 {
			failureStage, failureClass = ActivationFailureStageCurrentRecovery, ActivationFailureClassDependencyIO
			boundary := execution.EvaluationTime(reconciler.now().Unix())
			if boundary <= 0 {
				return ActivationState{}, errors.New("alarmd controlplane: Schedule activation clock must produce a positive Unix second")
			}
			candidate, rebuildErr := reconciler.rebuildSkippedRecords(ctx, previous, active, rebuildable, boundary)
			if rebuildErr != nil {
				return ActivationState{}, rebuildErr
			}
			if _, repairErr := reconciler.repository.RepairUnreadableTimelines(ctx, candidate, active, repairing, boundary); repairErr != nil {
				return ActivationState{}, repairErr
			}
			// Whatever the repair did - wrote, lost to another writer, or
			// found nothing to write - the activation is read back, so the
			// reactivation is fenced on the one that is there.
			if previous, err = reconciler.repository.LoadActivation(ctx); err != nil {
				return ActivationState{}, err
			}
			if previous.Current != publication {
				return previous, nil
			}
		}
		if len(previous.Draining) == 0 {
			return previous, nil
		}
		failureStage, failureClass = ActivationFailureStageReactivation, ActivationFailureClassDependencyIO
		return reconciler.reactivateHeld(ctx, previous)
	}
	if publication.PublicationEpoch < previous.Current.PublicationEpoch {
		return previous, nil
	}
	if publication.PublicationEpoch == previous.Current.PublicationEpoch {
		return ActivationState{}, ErrActivationEpochCollision
	}
	failureStage, failureClass = ActivationFailureStageCandidateLoad, ActivationFailureClassDependencyIO
	published, err := reconciler.repository.loadPublishedGroups(ctx, publication)
	if err != nil {
		return ActivationState{}, err
	}
	failureStage, failureClass = ActivationFailureStageCompile, ActivationFailureClassOther
	boundary := max(execution.EvaluationTime(reconciler.now().Unix()), floor)
	if boundary <= 0 {
		return ActivationState{}, errors.New("alarmd controlplane: Schedule activation clock must produce a positive Unix second")
	}
	failureClass = ActivationFailureClassCorrupt
	newGroups := published.groups
	failureStage, failureClass = ActivationFailureStageCurrentRecovery, ActivationFailureClassProjectionConflict
	// The population the current activation runs comes from its manifest
	// when one is stored: the reconciler needs the identities, not the
	// content, and the manifest is a fraction of the Snapshot's size.
	previousContent, err := reconciler.repository.loadActivatedContent(ctx, previous)
	if err != nil {
		return ActivationState{}, err
	}
	oldGroups := previousContent.groups
	failureStage, failureClass = ActivationFailureStageReactivation, ActivationFailureClassDependencyIO
	failureCounts = activationReconciliationCounts(previous.Draining, newGroups)
	reactivating, err := reconciler.reactivatingQueryGroups(ctx, previous.Draining, newGroups, boundary)
	if err != nil {
		return ActivationState{}, err
	}
	returning, err := reconciler.repository.retiredQueryGroupsReturning(ctx, oldGroups, newGroups, boundary)
	if err != nil {
		return ActivationState{}, err
	}
	failureClass = ActivationFailureClassProjectionConflict
	draining, err := expectedDrainingProjection(
		previous.Draining, oldGroups, newGroups, reactivating, boundary,
		reconciler.repository.drainingRetirement(ctx, reconciler.progress, boundary),
	)
	if err != nil {
		return ActivationState{}, err
	}
	failureStage, failureClass = ActivationFailureStageCompile, ActivationFailureClassCorrupt
	// Query Groups whose content the previous activation already acted on
	// keep their records; only the rest are read from the object catalog
	// and compiled.
	records, compile, err := carriedActivationRecords(published, previous, previousContent, returning, reactivating)
	if err != nil {
		return ActivationState{}, err
	}
	failureClass = ActivationFailureClassDependencyIO
	if err := reconciler.repository.materialize(ctx, published, compile); err != nil {
		return ActivationState{}, err
	}
	failureClass = ActivationFailureClassCorrupt
	changed, err := published.loaded(compile)
	if err != nil {
		return ActivationState{}, err
	}
	compiled, _, err := compilePublishedGroups(ctx, reconciler.compiler, reconciler.stateSemantics, publication, changed,
		published.content.Groups, boundary)
	if err != nil {
		return ActivationState{}, err
	}
	records = append(records, compiled...)
	failureStage, failureClass = ActivationFailureStageCurrentRecovery, ActivationFailureClassCoverageConflict
	previousRecords, err := activationRecordMap(previous.Plans)
	if err != nil {
		return ActivationState{}, err
	}
	previousPieces := activationRecordsByPlan(previous.Plans)
	// Which Query Group each previous piece ran in, for the sources a piece
	// that changed names (pieceSourcesOf): the previous content's groups.
	previousGroupOf := make(map[execution.PlanKey]execution.QueryGroupIdentity)
	for identity, group := range previousContent.groups {
		for _, plan := range group.Plans {
			previousGroupOf[execution.PlanKeyOf(plan.Identity, execution.ShardOf(plan.Shard))] = identity
		}
	}
	changedPlans := make(map[execution.PlanKey]changedPlan)
	for _, group := range changed {
		for _, plan := range group.Plans {
			changedPlans[plan.Key()] = changedPlan{plan: plan, group: group.Identity, dataset: group.QueryPlan.Normalization.DatasetContract}
		}
	}
	// A Query Group the activation read left out has no previous records, which
	// is not having left: when its content is the one it was activated with,
	// its Plans' generations are the ones it ran, and it is as continuously
	// active as any carried one - it does not warm again.
	unreadContinuing := make(map[execution.PlanKey]struct{})
	for _, skipped := range previous.SkippedTimelines {
		entry, remains := published.content.Groups[skipped.QueryGroup]
		if digest, known := previousContent.digests[skipped.QueryGroup]; !remains || !known || digest != entry.Digest {
			continue
		}
		for _, plan := range entry.Plans {
			unreadContinuing[plan] = struct{}{}
		}
	}
	carries := make(map[int]*execution.StateCarry)
	carryOutcomes := make(map[int]string)
	noDataCarries := make(map[int]*execution.NoDataCarry)
	// The outcomes that carry nothing, and the no-data ones, wait for the
	// cutover to commit with the carries, for the same reason (see
	// observeCarries).
	var uncarried, noDataOutcomes []string
	for index := range records {
		previousRecord, continuouslyActive := previousRecords[records[index].Fact.Key()]
		if _, unread := unreadContinuing[records[index].Fact.Key()]; unread && !continuouslyActive {
			previousRecord, continuouslyActive = records[index], true
		}
		if !continuouslyActive && !continuousAcrossPieces(previousPieces[records[index].Fact.Plan], records[index]) ||
			continuouslyActive && previousRecord.Fact.Selected.StateGeneration != records[index].Fact.Selected.StateGeneration {
			records[index].Fact.Selected.ForceWarming = true
		}
		records[index].Fact.Selected.ShardSources = pieceSourcesOf(records[index], previousPieces[records[index].Fact.Plan], previousGroupOf, boundary)
		// Only a Plan that was not active before may be one that never ran;
		// one whose generation moved under it ran, and warms up. Nor is one
		// the previous content listed: without a previous record only because
		// its Query Group's records were not read - its timeline left out of
		// the read, or the group held back - it was there, whatever its
		// content now, and no Worker may take it for one that never ran. The
		// list is the activated publication's manifest, already read.
		_, listed := previousContent.contexts[records[index].Fact.Plan]
		records[index].Fact.Selected.Arrived = !continuouslyActive && !listed
		// A generation that moved under a Plan that stayed active: what of
		// its state is still the same facts. See stateCarry.
		if continuouslyActive && previousRecord.Fact.Selected.StateGeneration != records[index].Fact.Selected.StateGeneration {
			// Compiled here: a record carried from previous keeps the
			// generation it had, and only a changed group's are compiled.
			current := changedPlans[records[index].Fact.Key()]
			// The no-data state is decided on its own: a detection edit that
			// warms the Plan up whole changes nothing about it.
			if noData, outcome := reconciler.noDataCarry(ctx, previousRecord, previousContent, current); outcome != "" {
				if noData != nil {
					noDataCarries[index] = noData
				}
				noDataOutcomes = append(noDataOutcomes, outcome)
			}
			carry, outcome := reconciler.stateCarry(ctx, previousRecord, previousContent, current)
			if carry != nil {
				carries[index], carryOutcomes[index] = carry, outcome
				continue
			}
			uncarried = append(uncarried, outcome)
		}
	}
	// A Query Group that reopens a retired timeline restarts through WARMING
	// every Plan it carries that was absent with it - the activation before
	// held no record of it - and carries nothing across the hole: such a
	// Plan is not new either, its State left under the same identity and
	// generation. A Plan the activation before held, running all along under
	// another Query Group, came back without a hole: its State, its gap
	// marker and its no-data memory are keyed by the Plan and its generation,
	// not the group (execution.StateKeyIdentity, GapIdentity, NoDataIdentity),
	// and the other group kept them; it is activated as any Plan continuously
	// active is (016 B7 section 4.2). The set is read from the persisted
	// timelines rather than from the Draining projection, which forgets a
	// drained Query Group before its timeline expires; the CAS side appends
	// to the same timelines.
	returned := make(map[int]struct{})
	if len(returning) > 0 {
		planGroups := make(map[execution.PlanKey]execution.QueryGroupIdentity)
		for identity, group := range newGroups {
			for _, plan := range group.Plans {
				planGroups[plan.Key()] = identity
			}
		}
		for index := range records {
			if _, back := returning[planGroups[records[index].Fact.Key()]]; !back {
				continue
			}
			if _, active := previousRecords[records[index].Fact.Key()]; active {
				continue
			}
			records[index].Fact.Selected.ForceWarming = true
			records[index].Fact.Selected.Arrived = false
			returned[index] = struct{}{}
		}
	}
	_, discontinuous := applyStateCarries(records, carries, returned)
	applyNoDataCarries(records, noDataCarries, returned)
	// Each carry put on its record is counted by what stateCarry decided -
	// carried, or carried_detect_changed - not as one kind, and only once the
	// cutover commits: an attempt that does not has activated nothing, and the
	// retry would count the same activation again. The same
	// holds for every outcome of this activation: what carried nothing, and
	// the no-data decisions.
	observeCarries := func() {
		for _, outcome := range uncarried {
			reconciler.observeStateCarry(ctx, outcome)
		}
		for _, outcome := range noDataOutcomes {
			reconciler.observeNoDataCarry(ctx, outcome)
		}
		for index := range carries {
			if _, back := returned[index]; !back {
				reconciler.observeStateCarry(ctx, carryOutcomes[index])
			}
		}
		for ; discontinuous > 0; discontinuous-- {
			reconciler.observeStateCarry(ctx, StateCarryDiscontinuous)
		}
	}
	sort.Slice(records, func(i, j int) bool { return lessPlanIdentity(records[i].Fact.Plan, records[j].Fact.Plan) })
	next := ActivationState{RecordRevision: previous.RecordRevision + 1, Current: publication,
		Plans: records, Draining: draining}
	expected := ActivationExpectation{RecordRevision: previous.RecordRevision, Current: previous.Current, Pending: previous.Pending}
	// The records first, the Segments second: by the time a worker freezes a
	// Slot from a Segment that names the new content, its Assignment record
	// already does.
	if reconciler.scopes != nil {
		if changes := contentChanges(published.content, previousContent.digests); len(changes) > 0 {
			reconciler.scopes.PublishContentScopes(ctx, changes)
		}
	}
	failureStage, failureClass = ActivationFailureStageScheduleCutover, ActivationFailureClassScheduleConflict
	if applyErr := reconciler.repository.compareAndSetPublicationScheduleActivation(
		ctx, expected, next, boundary, reconciler.progress, reported,
	); applyErr != nil {
		failureStage, failureClass = ActivationFailureStagePersist, ActivationFailureClassDependencyIO
		winner, loadErr := reconciler.repository.LoadActivation(ctx)
		if loadErr == nil {
			if winner.Current == publication || winner.Current.PublicationEpoch > publication.PublicationEpoch {
				return winner, nil
			}
			if winner.Current.PublicationEpoch == publication.PublicationEpoch {
				return ActivationState{}, ErrActivationEpochCollision
			}
		}
		if errors.Is(applyErr, ErrActivationConflict) && loadErr != nil {
			return ActivationState{}, loadErr
		}
		failureStage, failureClass = ActivationFailureStageScheduleCutover, ActivationFailureClassScheduleConflict
		return ActivationState{}, applyErr
	}
	observeCarries()
	failureStage, failureClass = ActivationFailureStagePersist, ActivationFailureClassDependencyIO
	return reconciler.repository.LoadActivation(ctx)
}

// reactivatingQueryGroups says which of the Draining Query Groups the
// publication brings back may be reactivated by this activation. The ones
// that have not drained are held: they stay in Draining, get no Segment and
// no activated Plans, and the activation goes ahead for everyone else. One
// undrained Query Group used to fail the whole activation, and on a
// deployment of any size there is nearly always one. A held Query Group
// comes back through reactivateHeld once it has drained.
func (reconciler *ScheduleActivationReconciler) reactivatingQueryGroups(
	ctx context.Context,
	draining []DrainingQueryGroup,
	newGroups map[execution.QueryGroupIdentity]QueryGroup,
	boundary execution.EvaluationTime,
) (map[execution.QueryGroupIdentity]struct{}, error) {
	reactivating, held, reappeared, err := reconciler.repository.partitionReactivations(ctx, draining, newGroups, boundary, reconciler.progress)
	if err != nil {
		return nil, err
	}
	reconciler.repository.observeActivationHold(ctx, reappeared, held, boundary)
	return reactivating, nil
}

// reactivateHeld runs on every reconcile of a publication that is already
// current and still lists Query Groups as draining. Those that are in the
// publication were held out of it; the ones that have drained since are
// brought back without a new publication: the record revision advances, they
// leave Draining, their Segment opens and their Plans join the activation
// restarting through WARMING. The held set is reported on every attempt, so
// the gauge follows it down to zero.
func (reconciler *ScheduleActivationReconciler) reactivateHeld(
	ctx context.Context,
	previous ActivationState,
) (ActivationState, error) {
	published, err := reconciler.repository.loadPublishedGroups(ctx, previous.Current)
	if err != nil {
		return ActivationState{}, err
	}
	groups := published.groups
	boundary := execution.EvaluationTime(reconciler.now().Unix())
	if boundary <= 0 {
		return ActivationState{}, errors.New("alarmd controlplane: Schedule activation clock must produce a positive Unix second")
	}
	reactivating, held, reappeared, err := reconciler.repository.partitionReactivations(ctx, previous.Draining, groups, boundary, reconciler.progress)
	if err != nil {
		return ActivationState{}, err
	}
	if reappeared == 0 {
		return previous, nil
	}
	reconciler.repository.observeActivationHold(ctx, reappeared, held, boundary)
	if len(reactivating) == 0 {
		return previous, nil
	}
	reactivated := make([]execution.QueryGroupIdentity, 0, len(reactivating))
	for identity := range reactivating {
		reactivated = append(reactivated, identity)
	}
	if err := reconciler.repository.materialize(ctx, published, reactivated); err != nil {
		return ActivationState{}, err
	}
	changed, err := published.loaded(reactivated)
	if err != nil {
		return ActivationState{}, err
	}
	compiled, _, err := compilePublishedGroups(ctx, reconciler.compiler, reconciler.stateSemantics, previous.Current, changed,
		published.content.Groups, boundary)
	if err != nil {
		return ActivationState{}, err
	}
	returningPlans := make(map[execution.PlanKey]struct{})
	for identity := range reactivating {
		for _, plan := range groups[identity].Plans {
			returningPlans[plan.Key()] = struct{}{}
		}
	}
	next := previous
	next.RecordRevision = previous.RecordRevision + 1
	next.Plans = append([]PlanActivationRecord(nil), previous.Plans...)
	for _, record := range compiled {
		if _, returning := returningPlans[record.Fact.Key()]; !returning {
			continue
		}
		// Freshly compiled, the record carries no Arrived mark: held and back,
		// it warms up whatever the Worker finds of it.
		record.Fact.Selected.ForceWarming = true
		// Held and back: the hold is a hole, so nothing is carried across it.
		record.Fact.Selected.Carry = nil
		record.Fact.Selected.NoDataCarry = nil
		next.Plans = append(next.Plans, record)
	}
	sort.Slice(next.Plans, func(i, j int) bool { return lessPlanIdentity(next.Plans[i].Fact.Plan, next.Plans[j].Fact.Plan) })
	next.Draining = make([]DrainingQueryGroup, 0, len(previous.Draining))
	for _, projection := range previous.Draining {
		if _, reactivated := reactivating[projection.QueryGroup]; reactivated {
			continue
		}
		next.Draining = append(next.Draining, projection)
	}
	expected := ActivationExpectation{RecordRevision: previous.RecordRevision, Current: previous.Current, Pending: previous.Pending}
	if err := reconciler.repository.CompareAndSetHeldReactivation(ctx, expected, next, reactivating, boundary, reconciler.progress); err != nil {
		winner, loadErr := reconciler.repository.LoadActivation(ctx)
		if loadErr == nil && winner.RecordRevision > previous.RecordRevision {
			return winner, nil
		}
		return ActivationState{}, err
	}
	return reconciler.repository.LoadActivation(ctx)
}

// observeActivationHold reports the reappearing Query Groups an activation
// attempt found, and which of them had not drained, as ActivationHoldFacts.
// It is emitted on every attempt that reached the check, with zero counts
// when nothing was held, so the gauge it feeds goes back to zero on its own.
func (repository *RedisCatalogRepository) observeActivationHold(
	ctx context.Context,
	reappeared int,
	held []DrainingQueryGroup,
	boundary execution.EvaluationTime,
) {
	facts := &observability.ActivationHoldFacts{Reappeared: reappeared, Held: len(held)}
	samples := make([]string, 0, len(held))
	for _, projection := range held {
		if age := int64(boundary - projection.RetiredBoundary); age > facts.MaxAgeSeconds {
			facts.MaxAgeSeconds = age
		}
		samples = append(samples, string(projection.QueryGroup))
	}
	sort.Strings(samples)
	if len(samples) > observability.MaxActivationHoldSamples {
		samples = samples[:observability.MaxActivationHoldSamples]
		facts.Truncated = true
	}
	facts.Samples = samples
	repository.observe(ctx, observability.Observation{
		Component: observability.ComponentControlPlane, Stage: observability.StageActivationHold,
		Result: observability.ResultSuccess, ActivationHold: facts,
	})
}

func activationReconciliationCounts(
	draining []DrainingQueryGroup,
	newGroups map[execution.QueryGroupIdentity]QueryGroup,
) ActivationFailure {
	reappeared := make([]execution.QueryGroupIdentity, 0)
	for _, projection := range draining {
		if _, exists := newGroups[projection.QueryGroup]; exists {
			reappeared = append(reappeared, projection.QueryGroup)
		}
	}
	sort.Slice(reappeared, func(i, j int) bool { return reappeared[i] < reappeared[j] })
	samples := reappeared
	truncated := len(samples) > maxReappearedQueryGroupFailureSamples
	if truncated {
		samples = samples[:maxReappearedQueryGroupFailureSamples]
	}
	return ActivationFailure{
		DrainingQueryGroups: len(draining), CandidateQueryGroups: len(newGroups),
		ReappearedQueryGroups:                len(reappeared),
		ReappearedQueryGroupSamples:          append([]execution.QueryGroupIdentity(nil), samples...),
		ReappearedQueryGroupSamplesTruncated: truncated,
	}
}

// withoutNewerFormat is named without the Query Groups the activation read
// left out because another schema wrote their timelines: the repair under
// the current publication would only read them again to leave them alone.
func withoutNewerFormat(named map[execution.QueryGroupIdentity]struct{}, skipped []SkippedTimeline) map[execution.QueryGroupIdentity]struct{} {
	var newer map[execution.QueryGroupIdentity]struct{}
	for _, entry := range skipped {
		if entry.Reason == SkippedTimelineNewerFormat {
			if newer == nil {
				newer = make(map[execution.QueryGroupIdentity]struct{}, len(skipped))
			}
			newer[entry.QueryGroup] = struct{}{}
		}
	}
	if len(newer) == 0 {
		return named
	}
	kept := make(map[execution.QueryGroupIdentity]struct{}, len(named))
	for queryGroup := range named {
		if _, isNewer := newer[queryGroup]; !isNewer {
			kept[queryGroup] = struct{}{}
		}
	}
	return kept
}

// rebuildSkippedRecords is previous with records for the active Query Groups
// of skipped compiled again from the publication the activation runs: their
// records went with the bytes the activation read could not decode, or with
// the key that is gone, and the repair that rewrites or reopens those
// timelines needs records to carry. Only those Query Groups' records are
// added; every other record is previous's.
//
// The rebuilt records are the lost ones in all but the epoch, and they do
// not warm again. The state generation is the compiled Plan's
// StateCompatibilityHash, and compiling refuses one that differs from the
// generation the publication stores for the Plan; the Query Group's content
// has not changed since it was activated, or a cutover would have rewritten
// the timeline. So the State on file is read on as before, and the event
// identity, which carries the generation, and the alert's dedupe, which does
// not, are the ones the Query Group already had: an ABNORMAL folds into the
// alert it had, and an open alert recovers from the next evaluation that
// finds the series normal. The epoch is the current publication's, which a
// carried record may have had older; a newer epoch only orders writes after
// the old ones. The Slots between the Worker's cursor and the rewrite are
// recorded as the rewrite's skip, as for a timeline whose records were read.
//
// A Query Group whose content cannot be compiled gets no records and is left
// to the repair, which counts it as failed and names it; the others go
// ahead. Reading the publication is the store's and fails the round as any
// read does.
func (reconciler *ScheduleActivationReconciler) rebuildSkippedRecords(
	ctx context.Context,
	previous ActivationState,
	active []execution.QueryGroupIdentity,
	skipped map[execution.QueryGroupIdentity]struct{},
	boundary execution.EvaluationTime,
) (ActivationState, error) {
	if len(skipped) == 0 {
		return previous, nil
	}
	published, err := reconciler.repository.loadPublishedGroups(ctx, previous.Current)
	if err != nil {
		return ActivationState{}, err
	}
	rebuilt := make([]execution.QueryGroupIdentity, 0, len(skipped))
	for _, queryGroup := range active {
		if _, unread := skipped[queryGroup]; !unread {
			continue
		}
		if _, published := published.groups[queryGroup]; published {
			rebuilt = append(rebuilt, queryGroup)
		}
	}
	if len(rebuilt) == 0 {
		return previous, nil
	}
	sort.Slice(rebuilt, func(i, j int) bool { return rebuilt[i] < rebuilt[j] })
	if err := reconciler.repository.materialize(ctx, published, rebuilt); err != nil {
		return ActivationState{}, err
	}
	candidate := previous
	candidate.Plans = append([]PlanActivationRecord(nil), previous.Plans...)
	for _, queryGroup := range rebuilt {
		groups, loadErr := published.loaded([]execution.QueryGroupIdentity{queryGroup})
		if loadErr != nil {
			reconciler.repository.observeTimelineRepairFailure(ctx, queryGroup, loadErr)
			continue
		}
		records, _, compileErr := compilePublishedGroups(ctx, reconciler.compiler, reconciler.stateSemantics, previous.Current,
			groups, published.content.Groups, boundary)
		if compileErr != nil {
			reconciler.repository.observeTimelineRepairFailure(ctx, queryGroup, compileErr)
			continue
		}
		candidate.Plans = append(candidate.Plans, records...)
	}
	sort.Slice(candidate.Plans, func(i, j int) bool {
		return lessPlanIdentity(candidate.Plans[i].Fact.Plan, candidate.Plans[j].Fact.Plan)
	})
	return candidate, nil
}

// activationRecordsByPlan is records by the Plan each is a record of, every piece of a split one together.
func activationRecordsByPlan(records []PlanActivationRecord) map[execution.PlanIdentity][]PlanActivationRecord {
	byPlan := make(map[execution.PlanIdentity][]PlanActivationRecord, len(records))
	for _, record := range records {
		byPlan[record.Fact.Plan] = append(byPlan[record.Fact.Plan], record)
	}
	return byPlan
}

// continuousAcrossPieces says record, whose key the previous activation did not hold, is of a Plan continuously
// active all the same: a piece of it - any - was active before with the same State generation (016 B9 section 6).
// Its key moved with its piece only: its strategy split into another number of pieces, by series hash or by a
// matcher, and its series moved to a piece of another index. A series' State is keyed by the Plan, its generation
// and the series, not the piece (execution.StateKeyIdentity), so a series judged by its piece before up to the
// boundary is judged by its new piece from the boundary on with its history whole: warming it up would read a
// window it has as one it has not, and its Levels UNKNOWN until filled again. A generation moved, or no piece of the
// Plan active before, warms it up as before.
func continuousAcrossPieces(previous []PlanActivationRecord, record PlanActivationRecord) bool {
	for _, piece := range previous {
		if piece.Fact.Selected.StateGeneration == record.Fact.Selected.StateGeneration {
			return true
		}
	}
	return false
}

// pieceSourcesOf names, on record, the pieces its series were judged under
// before its piece changed under the same state generation, for the Worker to
// read its gap marker and no-data memory from (016 B9 section 6.1).
//
// A piece unchanged from the activation before - its key and its ShardRef the
// same - carries the sources that activation named, since when it named them,
// so its record does not change for them, and the Worker still reads from
// them if the piece ran no Slot in between; under a moved generation it
// carries none, the state of its old generation not its. A changed piece
// names, at level 0, the pieces of the activation before under its generation
// that share series with it, and a level up each level of their own sources,
// every level kept to the pieces that share its series, at most
// MaxShardSourceLevels; since this activation, from its cutover boundary.
// Sources once written are not changed in place: a piece that stayed carries
// the pointer the record before held, and the two records share it. A source
// whose Query Group the
// previous content does not name is left out: its state cannot be addressed.
func pieceSourcesOf(record PlanActivationRecord, previous []PlanActivationRecord,
	groupOf map[execution.PlanKey]execution.QueryGroupIdentity, boundary execution.EvaluationTime) *execution.ShardSourceLevels {
	selected := record.Fact.Selected
	mine, splittable := seriesHashPiece(record.Fact.Shard)
	if !splittable {
		return nil
	}
	var sharing []PlanActivationRecord
	for _, before := range previous {
		if before.Fact.Key() == record.Fact.Key() && execution.ShardsEqual(before.Fact.Shard, record.Fact.Shard) {
			if before.Fact.Selected.StateGeneration != selected.StateGeneration {
				return nil
			}
			return before.Fact.Selected.ShardSources
		}
		if before.Fact.Selected.StateGeneration != selected.StateGeneration {
			continue
		}
		if theirs, ok := seriesHashPiece(before.Fact.Shard); ok && theirs.shares(mine) {
			sharing = append(sharing, before)
		}
	}
	var levels [][]execution.ShardSource
	var direct []execution.ShardSource
	for _, before := range sharing {
		if group, named := groupOf[before.Fact.Key()]; named {
			direct = append(direct, execution.ShardSource{QueryGroup: group, Shard: before.Fact.Shard})
		}
	}
	if len(direct) == 0 {
		return nil
	}
	levels = append(levels, direct)
	for level := 0; len(levels) < execution.MaxShardSourceLevels; level++ {
		var up []execution.ShardSource
		// A source two of the pieces it is reached through both name is one
		// source: keyed by its group and its piece.
		type sourceKey struct {
			group execution.QueryGroupIdentity
			piece hashPiece
		}
		seen := map[sourceKey]struct{}{}
		for _, before := range sharing {
			theirs := before.Fact.Selected.ShardSources
			if theirs == nil || level >= len(theirs.Levels) {
				continue
			}
			for _, source := range theirs.Levels[level] {
				piece, ok := seriesHashPiece(source.Shard)
				key := sourceKey{group: source.QueryGroup, piece: piece}
				if _, again := seen[key]; again || !ok || !piece.shares(mine) {
					continue
				}
				seen[key] = struct{}{}
				up = append(up, source)
			}
		}
		if len(up) == 0 {
			break
		}
		levels = append(levels, up)
	}
	return &execution.ShardSourceLevels{Levels: levels, Since: selected.StateApplyEpoch, From: boundary}
}

// hashPiece is a piece of a Plan split by series hash, the unsplit Plan its
// one piece of one.
type hashPiece struct{ index, count int }

// seriesHashPiece is shard as a series-hash piece, ok false for a piece of
// another dimension, which shares nothing by the hash.
func seriesHashPiece(shard *execution.ShardRef) (hashPiece, bool) {
	if shard == nil || shard.IsZero() {
		return hashPiece{index: 0, count: 1}, true
	}
	if shard.Dimension != execution.SeriesHashDimension {
		return hashPiece{}, false
	}
	return hashPiece{index: shard.Index, count: shard.Count}, true
}

// shares says two pieces hold series in common: of counts that are powers of
// two, the one of the smaller count holds every series of the other whose
// index it is modulo that count.
func (piece hashPiece) shares(other hashPiece) bool {
	return execution.SeriesHashPiecesShare(piece.index, piece.count, other.index, other.count)
}
