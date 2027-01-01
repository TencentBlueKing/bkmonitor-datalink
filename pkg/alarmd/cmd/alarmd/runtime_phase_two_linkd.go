// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/activecopy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/linkdmanage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/newopens"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/openepisodes"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/worker"
)

// The link's control plane is the one way alarmd reads or closes the link's
// alerts: its search and its close by filter, called with the management
// Internal-Token (linkdmanage). The recovery gate and the no-data end read
// alarmd's own copy, refreshed by fingerprint through the search
// (activecopy); every close the leader or an owner decides goes through the
// filter (filterclose). A deployment that names no control plane reads and
// closes nothing at the link, and says so at startup; a link that answers
// 501 is filtered close unsupported, counted and warned, with no other path.

// effectiveTimeFailureLine is the warning a failing effective-time refresh
// writes, once per failure class change.
func effectiveTimeFailureLine(logger *observability.Logger) func(dependency, class string, failures uint64) {
	return func(dependency, class string, failures uint64) {
		logger.WarnEvent("effective_time_refresh_failed", "failed", 0, slog.String("dependency", dependency),
			slog.String("class", class), slog.Uint64("failures", failures))
	}
}

// newLinkdManage is the link's management client for a deployment that
// names the control plane and its secret; nil otherwise.
func newLinkdManage(cfg config.Config, now func() time.Time) (*linkdmanage.Client, error) {
	plane := cfg.PhaseTwo.Linkd.ControlPlane
	if !plane.Configured() {
		return nil, nil
	}
	return linkdmanage.New(linkdmanage.Options{BaseURL: plane.URL, Secret: plane.JWTSecret, Username: plane.Username(),
		Client: &http.Client{Timeout: filterCloseHTTPTimeout}, Now: now})
}

// linkdUnsupportedWarning is the line written when the link answers that it
// cannot search or close by filter (501, or 404/405 from a link older than
// the routes): nothing reads or closes the link's alerts until it can.
func linkdUnsupportedWarning(logger *observability.Logger, part string) func(error) {
	return func(err error) {
		if logger == nil {
			return
		}
		logger.WarnEvent("linkd_filter_close_unsupported", "degraded", 0, slog.String("part", part),
			slog.String("error", err.Error()))
	}
}

// linkdRefusedWarning is the line written when the link starts refusing
// alarmd's credential (401, 403): nothing is read from the link until the
// secret is the link's again. Once per run of refusals.
func linkdRefusedWarning(logger *observability.Logger, part string) func(error) {
	return func(err error) {
		if logger == nil {
			return
		}
		logger.WarnEvent("linkd_credential_refused", "degraded", 0, slog.String("part", part),
			slog.String("error", err.Error()))
	}
}

// warnLinkdUnconfigured writes, at startup, that a deployment whose alerts
// do not go to the link (no phase_two.linkd block; one with the block does
// not load without its control plane) reads and closes nothing there, and
// that its recovery gate answers from the alerts this process opened.
func warnLinkdUnconfigured(cfg config.Config, logger *observability.Logger) {
	if logger == nil || cfg.PhaseTwo.Linkd.ControlPlane.Configured() {
		return
	}
	logger.WarnEvent("linkd_control_plane_unconfigured", "degraded", 0,
		slog.String("detail", "no phase_two.linkd block: alerts are not read back from or closed at the link; the recovery gate "+
			"passes a RECOVERY only for an alert in alarmd's own record of the ones it opened, and no edit, absent, inactive or scope close is made"))
}

// newActiveCopy is the copy for a deployment with the link's management
// client; nil otherwise.
func newActiveCopy(cfg config.Config, client *linkdmanage.Client, now func() time.Time, logger *observability.Logger) (*activecopy.Copy, error) {
	if client == nil {
		return nil, nil
	}
	return activecopy.New(activecopy.Options{Link: client, EventSourceID: cfg.PhaseTwo.Linkd.ControlPlane.Source(), Now: now,
		Warn: linkdUnsupportedWarning(logger, "active_copy"), Refused: linkdRefusedWarning(logger, "active_copy"),
		Held: recoveriesHeldWarning(logger)})
}

// recoveriesHeldWarning is the line that names the alerts whose RECOVERY the
// gate still holds after the one round it means to: whose they are, since
// when, and whether the link's search found them active.
func recoveriesHeldWarning(logger *observability.Logger) func(activecopy.HeldRecoveries) {
	return func(held activecopy.HeldRecoveries) {
		if logger == nil {
			return
		}
		samples := make([]string, 0, len(held.Samples))
		for _, sample := range held.Samples {
			samples = append(samples, fmt.Sprintf("strategy(%s) %s since %s, %d rounds, link active %t", sample.StrategyID,
				sample.Fingerprint, sample.Since.UTC().Format(time.RFC3339), sample.Rounds, sample.Open))
		}
		logger.WarnEvent("recoveries_held", "degraded", 0, slog.Int("held", held.Again), slog.Int("link_active", held.AgainOpen),
			slog.Int64("oldest_seconds", int64(held.AgainOldest/time.Second)), slog.Any("samples", samples))
	}
}

// openAlertCopyPort adapts the copy to the worker's port: the worker speaks
// in Plan identities, the copy in strategy keys. A nil copy is a deployment
// whose alerts do not go to the link (no phase_two.linkd block; one with the
// block does not load without the control plane): never linked, so the
// worker keeps no no-data end index, and the gate answers from own, the
// record of the alerts alarmd opened.
type openAlertCopyPort struct {
	logger    *observability.Logger
	replayAge time.Duration
	copy      *activecopy.Copy
	// own answers the gate when there is no copy, from the record alarmd keeps
	// in Redis; nil beside a copy.
	own *activecopy.Own
	// registerOwned also tells the effective-time maintenance which Plans
	// this process evaluates; nil in tests that need only the copy.
	registerOwned func(execution.QueryGroupIdentity, []execution.PlanIdentity)
	// record hears what each acknowledged batch opened and ended, as the
	// copy judges it (openepisodes); nil without the link's control plane.
	record *openepisodes.Writer
	// episodes is the record as a round's stale closes read it
	// (execution.OpenEpisodeWord); nil without the link's control plane, and
	// every round tracks every series.
	episodes *openepisodes.Gate
	// opens counts each strategy's opens in the hour, as the copy judges
	// them (newopens); nil in tests that need only the copy.
	opens *newopens.Counter
	// handover hears which strategies each Query Group's Slots evaluate, to
	// hand own's alerts of them over with the Query Group; nil beside a copy.
	handover *productionHandoverLedger
}

// OpenEpisodes is the record's word on the strategy's open episodes
// (execution.OpenEpisodeWord): not known without the gate.
func (port openAlertCopyPort) OpenEpisodes(tenantID, strategyID string) (map[string]struct{}, bool) {
	return port.episodes.Word(openepisodes.Key{TenantID: tenantID, StrategyID: strategyID})
}

// ForgetEpisodes takes episodes the consumer's set judged not open out of the
// record (execution.OpenEpisodeForgetter).
func (port openAlertCopyPort) ForgetEpisodes(tenantID, strategyID string, fingerprints []string) {
	port.episodes.Forget(openepisodes.Key{TenantID: tenantID, StrategyID: strategyID}, fingerprints...)
}

// EpisodeDetail is what the link holds of an open episode, as the gate read
// it (execution.OpenEpisodeDetails).
func (port openAlertCopyPort) EpisodeDetail(tenantID, strategyID, fingerprint string) (map[string]json.RawMessage, string, bool) {
	detail, ok := port.episodes.Detail(openepisodes.Key{TenantID: tenantID, StrategyID: strategyID}, fingerprint)
	return detail.Dimensions, detail.BusinessID, ok
}

// WantEpisodeDetails asks the gate to read open episodes' details.
func (port openAlertCopyPort) WantEpisodeDetails(tenantID, strategyID string, fingerprints []string) {
	port.episodes.WantDetails(openepisodes.Key{TenantID: tenantID, StrategyID: strategyID}, fingerprints...)
}

// Linked says whether a link stands behind the copy (execution.OpenAlertLink).
func (port openAlertCopyPort) Linked() bool { return port.copy.Linked() }

// Holds is the copy's judged membership (execution.OpenAlertJudge).
func (port openAlertCopyPort) Holds(tenantID, strategyID, fingerprint string) (bool, bool) {
	return port.copy.Holds(tenantID, strategyID, fingerprint)
}

// RecoveryExcluded checks both sources the preceding Slot can use: a
// search result alone does not exclude a recorded opening on takeover.
func (port openAlertCopyPort) RecoveryExcluded(holding uint64, tenant, strategy, fingerprint string, deadline time.Time) bool {
	episodes, known := port.OpenEpisodes(tenant, strategy)
	_, listed := episodes[fingerprint]
	return known && !listed && port.copy.ExcludesRecovery(holding, tenant, strategy, fingerprint, deadline.Add(port.replayAge))
}

// Contains is the recovery gate's question: the link copy's answer where
// the link is the destination, the record of alarmd's own opens where it is
// not.
func (port openAlertCopyPort) Contains(tenantID, strategyID, fingerprint string) bool {
	if port.copy == nil {
		return port.own.Contains(tenantID, strategyID, fingerprint)
	}
	return port.copy.Contains(tenantID, strategyID, fingerprint)
}

func (port openAlertCopyPort) TrackPlans(ctx context.Context, qg execution.QueryGroupIdentity, plans []execution.TrackedPlan) {
	keys := make([]activecopy.StrategyKey, 0, len(plans))
	identities := make([]execution.PlanIdentity, 0, len(plans))
	var first []openepisodes.Key
	var gated []activecopy.StrategyKey
	for _, plan := range plans {
		key := activecopy.StrategyKey{TenantID: plan.Identity.TenantID, StrategyID: plan.Identity.StrategyID}
		port.copy.Track(plan.Period, key)
		unread := port.episodes.Track(string(qg), plan.Period, openepisodes.Key{TenantID: key.TenantID, StrategyID: key.StrategyID})
		if plan.Gated {
			first, gated = append(first, unread...), append(gated, key)
			port.own.Track(plan.Period, key)
		}
		keys, identities = append(keys, key), append(identities, plan.Identity)
	}
	for key, fingerprints := range port.episodes.Opened(ctx, first) {
		port.copy.Recorded(activecopy.StrategyKey{TenantID: key.TenantID, StrategyID: key.StrategyID}, fingerprints)
	}
	port.own.Load(ctx, string(qg), gated...)
	port.handover.notePlans(qg, keys)
	if port.registerOwned != nil {
		port.registerOwned(qg, identities)
	}
}

// Acknowledged tells the copy, then the record what the copy says changed.
// Neither waits on I/O: the record's writes are queued.
func (port openAlertCopyPort) Acknowledged(events []contract.TriggerEventV1) {
	port.AcknowledgedIn(context.Background(), events)
}

func (port openAlertCopyPort) CurrentOpening(ctx context.Context, tenant, strategy, fingerprint string, prior int64) (current, later bool) {
	lifecycle, _ := realtimeruntime.LifecycleOf(ctx)
	current, _, later = port.copy.Sent(uint64(lifecycle), tenant, strategy, fingerprint, prior)
	return current, later
}

func (port openAlertCopyPort) ConfirmPriorOpenings(ctx context.Context, tenant, strategy string, highs []worker.PriorHigh) {
	// One query per batch of fingerprints. A manual close and reopen
	// may put the opening between two series' last highs.
	keys := make([]string, 0, len(highs))
	seen := make(map[string]bool, len(highs))
	for _, high := range highs {
		if !seen[high.Fingerprint] {
			seen[high.Fingerprint] = true
			keys = append(keys, high.Fingerprint)
		}
	}
	found := port.copy.PriorOpenings(ctx, tenant, strategy, keys)
	var missing int
	var samples []string
	for i, high := range highs {
		key, at := high.Fingerprint, high.At
		// An absent active alert may still have a debounce count to clear.
		// Read the send again after I/O in case a newer ACK arrived meanwhile.
		_, sent, later := port.copy.Sent(0, tenant, strategy, key, at)
		highs[i].Confirmed = !later && found[key] <= at && (sent || high.PeerACK || found[key] > 0)
		if !later && !sent && !high.PeerACK && found[key] == 0 {
			missing++
			if len(samples) < activecopy.MaxHeldSamples {
				samples = append(samples, fmt.Sprintf("%s@%d", key, at))
			}
		}
	}
	if port.logger != nil && missing > 0 {
		port.logger.WarnEvent("realtime_prior_opening_unconfirmed", "degraded", missing, slog.String("bk_tenant_id", tenant), slog.String("strategy_id", strategy), slog.Int("requested", len(keys)), slog.Any("fingerprint_prior_time", samples))
	}
}

func (port openAlertCopyPort) AcknowledgedIn(ctx context.Context, events []contract.TriggerEventV1) {
	lifecycle, _ := realtimeruntime.LifecycleOf(ctx)
	changed := port.copy.AcknowledgedBy(uint64(lifecycle), events)
	port.own.Acknowledged(events)
	port.record.AcknowledgedBy(uint64(lifecycle), events, changed)
	port.opens.Note(changed)
}

// KeepOpening and KeepAcknowledged keep own's record in Redis
// (execution.OpenAlertKeeper); beside a copy there is no own and they do
// nothing.
func (port openAlertCopyPort) KeepOpening(ctx context.Context, events []contract.TriggerEventV1) {
	port.own.Opening(ctx, events)
}

func (port openAlertCopyPort) KeepAcknowledged(ctx context.Context, events []contract.TriggerEventV1) {
	port.own.Settle(ctx, events)
}

// OpenLevels is the copy's word on which Levels of the series' alert are
// open (contract.OpenLevelSet); not known without a copy.
func (port openAlertCopyPort) OpenLevels(tenantID, strategyID, fingerprint string) ([]uint32, bool) {
	return port.copy.OpenLevels(tenantID, strategyID, fingerprint)
}

// NewOpens is the strategy's opens in the hour (worker.NewOpensReporter).
func (port openAlertCopyPort) NewOpens(key newopens.Key) (newopens.Report, bool) {
	return port.opens.Report(key)
}
