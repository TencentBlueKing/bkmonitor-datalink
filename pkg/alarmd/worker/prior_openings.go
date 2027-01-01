// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"context"
	"fmt"
	"strconv"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

func priorHigh(view execution.RuntimeStateView) bool {
	if len(view.History) == 0 {
		return false
	}
	last := view.History[len(view.History)-1]
	return len(last.Levels) == 1 && last.Levels[0].Result == execution.LevelFactAnomalous
}

// PriorHigh keeps the bound of one series even when another series
// shares its Linkd fingerprint. ConfirmPriorOpenings fills Confirmed.
type PriorHigh struct {
	Fingerprint string
	At          int64
	Confirmed   bool
	PeerACK     bool
}

// A prior high in the retained state is a reason to check, never proof
// that the consumer still has the alert. Only a real recovery asks.
type priorOpenings interface {
	contract.OpenAlertSet
	contract.OpenLevelSet
	Linked() bool
	CurrentOpening(context.Context, string, string, string, int64) (current, later bool)
	ConfirmPriorOpenings(context.Context, string, string, []PriorHigh)
}

type priorGate struct {
	port                  priorOpenings
	ctx                   context.Context
	prior                 int64
	tenant, strategy, key string
	confirmed             bool
	vetoOnly, peerOnly    bool
}

func (g *priorGate) Contains(tenant, strategy, key string) bool {
	if g.confirmed {
		return g.key == key && g.tenant == tenant && g.strategy == strategy
	}
	current, later := g.port.CurrentOpening(g.ctx, tenant, strategy, key, g.prior)
	if later {
		return false
	}
	if g.peerOnly && g.port.Contains(tenant, strategy, key) {
		return true
	}
	if current || g.vetoOnly {
		return g.port.Contains(tenant, strategy, key)
	}
	g.tenant, g.strategy, g.key = tenant, strategy, key
	return false
}

func (g *priorGate) OpenLevels(tenant, strategy, key string) ([]uint32, bool) {
	if g.confirmed {
		return nil, false
	}
	return g.port.OpenLevels(tenant, strategy, key)
}

// Check on the batch's goroutine, outside Contains, before the result
// lands. No future query or successor has to reconstruct this low.
func confirmPrior(ctx context.Context, jobs []*seriesEvaluation, evaluate func(*seriesEvaluation), store execution.AlertWindowStore, slot execution.SlotIdentity) error {
	type scope struct{ tenant, strategy string }
	var groups map[scope][]*seriesEvaluation
	for _, job := range jobs {
		g, ok := job.request.OpenAlerts.(*priorGate)
		if !ok || g.key == "" || job.err != nil || job.invalid != nil {
			continue
		}
		if groups == nil {
			groups = make(map[scope][]*seriesEvaluation)
		}
		k := scope{g.tenant, g.strategy}
		groups[k] = append(groups[k], job)
	}
	for k, batch := range groups {
		highs := make([]PriorHigh, len(batch))
		for i, job := range batch {
			g := job.request.OpenAlerts.(*priorGate)
			highs[i] = PriorHigh{Fingerprint: g.key, At: g.prior}
		}
		if store != nil {
			previous := slot
			previous.EvaluationTime -= execution.RealtimePeriodSeconds
			var grouped map[execution.AlertWindow][]int
			for i, j := range batch {
				if w, ok := alertWindow(previous, j.entry.due); ok {
					if grouped == nil {
						grouped = map[execution.AlertWindow][]int{}
					}
					grouped[w] = append(grouped[w], i)
				}
			}
			for w, indices := range grouped {
				offers := make([]execution.AlertChoice, len(indices))
				for j, i := range indices {
					offers[j] = execution.AlertChoice{Fingerprint: highs[i].Fingerprint, ReadACK: true}
				}
				times, err := readPeerReceipts(ctx, store, w, offers)
				if err != nil {
					return err
				}
				for j, i := range indices {
					at := times[j]
					if at > 0 && at <= highs[i].At {
						highs[i].PeerACK = true
						highs[i].At = at
					}
				}
			}
		}
		// Quiet series without a local high and without a peer ACK never
		// enter the active-alert query. A negative active view alone is
		// insufficient to disprove an acknowledged debounce count.
		n := 0
		for i, h := range highs {
			if batch[i].request.OpenAlerts.(*priorGate).peerOnly && !h.PeerACK {
				continue
			}
			batch[n], highs[n] = batch[i], h
			n++
		}
		if n == 0 {
			continue
		}
		batch, highs = batch[:n], highs[:n]
		batch[0].request.OpenAlerts.(*priorGate).port.ConfirmPriorOpenings(ctx, k.tenant, k.strategy, highs)
		for i, job := range batch {
			g := job.request.OpenAlerts.(*priorGate)
			if highs[i].Confirmed {
				g.confirmed = true
				job.observed, job.validated, job.sized = false, false, false
				evaluate(job)
			}
		}
	}
	return nil
}

// Retry a transient read once for the affected batch. No State for that
// batch may pass a low on an unknown answer. The normal Slot deadline
// and the existing supplement budget still bound a prolonged outage.
func readPeerReceipts(ctx context.Context, store execution.AlertWindowStore, w execution.AlertWindow, offers []execution.AlertChoice) ([]int64, error) {
	ids, _, err := store.SelectAlerts(ctx, w, offers, false)
	if err != nil && ctx.Err() == nil {
		ids, _, err = store.SelectAlerts(ctx, w, offers, false)
	}
	if err != nil {
		return nil, fmt.Errorf("alarmd worker: read prior alert receipts: %w", err)
	}
	if len(ids) != len(offers) {
		return nil, fmt.Errorf("alarmd worker: %d receipts for %d highs", len(ids), len(offers))
	}
	times := make([]int64, len(ids))
	for i, value := range ids {
		if value == "" {
			continue
		}
		at, err := strconv.ParseInt(value, 10, 64)
		if err != nil || at <= 0 {
			return nil, fmt.Errorf("alarmd worker: invalid alert receipt time")
		}
		times[i] = at
	}
	return times, nil
}
