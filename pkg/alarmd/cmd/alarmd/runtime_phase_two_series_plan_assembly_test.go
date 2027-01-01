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
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
)

// seriesPlanReads is how many reads of the realtime groups' series-plan readings the process behind recorder made,
// whatever each came to.
func seriesPlanReads(t *testing.T, process *electionProcess) float64 {
	t.Helper()
	total := 0.0
	for _, result := range []string{controlplane.SeriesPlanReadOK, controlplane.SeriesPlanReadFailed,
		controlplane.SeriesPlanReadOwnersUnknown} {
		total += counterValue(t, process.recorder, "alarmd_realtime_series_plan_reads_total", map[string]string{"result": result})
	}
	return total
}

// The Leader reads each realtime group's series-plan reading from its owner every round its realtime input is
// admitted (016 B9 section 11, 3c), whichever way the process running the Leader's rounds is assembled: a control
// process of its own beside its Workers, every role in one process, or a Worker
// leading for want of a control process. A process assembled without the reading splits no group further, however
// low piece_series_plans_cap is set. The processes are opened the way production opens them.
func TestTheLeaderReadsTheSeriesPlanReadingsWhateverItsProcessRuns(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix string
		leader roles.Set
		beside []roles.Set
	}{
		{name: "a control process of its own", prefix: "alarmd-series-plans-split", leader: roles.Set{roles.Control},
			beside: []roles.Set{{roles.Worker}}},
		{name: "every role in one process", prefix: "alarmd-series-plans-all", leader: roles.Set{roles.Control, roles.Worker, roles.Channel}},
		{name: "a worker leading for want of a control process", prefix: "alarmd-series-plans-worker", leader: roles.Set{roles.Worker}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newElectionFixture(t, 1, tc.prefix)
			fixture.controlLeaderTTL = time.Hour
			fixture.configure = func(cfg *config.Config) {
				if cfg.Roles.Has(roles.Worker) {
					cfg.PhaseTwo.RealtimeInput = config.RealtimeInputConfig{Clusters: map[string]*config.KafkaClusterConfig{
						switchCluster: {Brokers: []string{"192.0.2.20:9092"}, SASL: enginekafka.SASLNone}}}
				}
			}
			leader := fixture.open("leader", tc.leader, true)
			for index, set := range tc.beside {
				fixture.open("beside-"+string(rune('a'+index)), set, true)
			}
			for round := 0; round < 6 && seriesPlanReads(t, leader) == 0; round++ {
				for _, process := range fixture.alive() {
					_ = process.bundle.refreshAndReconcile(fixture.ctx, true)
				}
				fixture.advance(5 * time.Second)
			}
			if reads := seriesPlanReads(t, leader); reads == 0 {
				t.Fatalf("the Leader in %s read no series-plan reading in six rounds: its groups are never split", tc.name)
			}
		})
	}
}
