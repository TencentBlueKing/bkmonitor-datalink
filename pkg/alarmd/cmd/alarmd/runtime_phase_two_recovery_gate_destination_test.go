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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
)

// withoutTheLink is a deployment whose alerts do not go to the link: no
// phase_two.linkd block, on the given output protocol.
func withoutTheLink(protocol string) func(*config.Config, string) {
	return func(cfg *config.Config, address string) {
		cfg.PhaseTwo.Linkd = config.LinkdConfig{}
		cfg.PhaseTwo.Output.Protocol = protocol
		withCompatibilityOutput(cfg, address)
	}
}

// The recovery gate is keyed on the destination. Where the link is the
// destination (a phase_two.linkd block, which does not load without its
// control plane) it reads the link's copy, and keeps no record of its own.
// Where it is not, it answers from the record alarmd keeps of the alerts it
// opened: a RECOVERY of one passes, whichever process opened it; one of an
// alert not in the record is held and counted (held_no_open_alert); and a
// Plan on the Python-compatible format is not gated at all
// (protocol_not_gated), and has no record.
//
// The process says which at startup, on recovery_gate_source: copy with the
// link, own without it.
//
// Host B is absent in round 1 and its no-data alert is raised; in round 2
// its data is back and the round decides the closing RECOVERY - in the
// process that raised it ("own"), or in another that took the Plan over
// from the same store: after the first stopped and handed over what its
// gate held of the Query Group in its ledger ("handed", 014 B4 H5), after
// the first left no ledger - a crash - but its alert on alarmd's own record
// of open episodes, which the link's gate reads as it takes the Query Group
// over, or in its record of open alerts, which the gate without the link
// reads ("foreign", 019), or after it left neither: no alert of it is known
// ("unknown").
func TestTheRecoveryGateAnswersByTheDestination(t *testing.T) {
	for name, test := range map[string]struct {
		configure    func(*config.Config, string)
		unrevisioned bool
		// own, handed, foreign and unknown are the gate's outcome for the RECOVERY;
		// written is whether the own RECOVERY reaches the sink, and the
		// handed one with it where it passes; recorded is whether alarmd
		// keeps a record of the alert.
		own, handed, foreign, unknown string
		written, recorded             bool
	}{
		"the link, native": {own: "passed", handed: "passed", foreign: "passed", unknown: "held_no_open_alert", written: true},
		"no link, native": {configure: withoutTheLink(config.OutputProtocolNative),
			own: "passed", handed: "passed", foreign: "passed", unknown: "held_no_open_alert", written: true, recorded: true},
		"no link, auto, revisioned": {configure: withoutTheLink(config.OutputProtocolAuto),
			own: "passed", handed: "passed", foreign: "passed", unknown: "held_no_open_alert", written: true, recorded: true},
		"no link, auto, unrevisioned": {configure: withoutTheLink(config.OutputProtocolAuto), unrevisioned: true,
			own: "protocol_not_gated", handed: "protocol_not_gated", foreign: "protocol_not_gated", unknown: "protocol_not_gated"},
		"no link, legacy": {configure: withoutTheLink(config.OutputProtocolLegacy),
			own: "protocol_not_gated", handed: "protocol_not_gated", foreign: "protocol_not_gated", unknown: "protocol_not_gated"},
	} {
		t.Run(name, func(t *testing.T) {
			options := roundsOptions{hosts: true, configure: test.configure, unrevisioned: test.unrevisioned}
			open := func(fixture *roundsFixture) string {
				t.Helper()
				fixture.run(1)
				raised, _ := eventsAbout(fixture.written(), "bk_target_ip", followsHostB)
				if len(raised) != 1 || raised[0].EventKind != contract.TriggerEventAbnormal {
					t.Fatalf("round 1 sent host B's no-data events %+v, want the anomaly that opens its alert", raised)
				}
				return raised[0].RecordRef.DimensionIdentityDigest
			}

			fixture := startRoundsFixture(t, options)
			gate, other := "copy", "own"
			if test.configure != nil {
				gate, other = "own", "copy"
			}
			if got := recoveryGateSources(t, fixture.recorder); !reflect.DeepEqual(got, map[string]float64{gate: 1, other: 0}) {
				t.Fatalf("recovery_gate_source %v, want %s alone", got, gate)
			}
			series := open(fixture)
			if records := openAlertRecords(t, fixture.redis); (len(records) == 1) != test.recorded || len(records) > 1 {
				t.Fatalf("the records of open alerts are %v, want one = %t", records, test.recorded)
			}
			if _, served := servedSample(t, fixture.recorder, "alarmd_open_alert_record_alerts", map[string]string{"kind": "known"}); served != (gate == "own") {
				t.Fatalf("open_alert_record_alerts is served = %t, want it where the gate answers from own alone", served)
			}
			fixture.report(ipSeries(followsHostA), ipSeries(followsHostB))
			mark, sent := fixture.mark(), len(fixture.written())
			fixture.run(2)
			closed, _ := eventsAbout(fixture.written()[sent:], "bk_target_ip", followsHostB)
			if wrote := len(closed) == 1 && closed[0].EventKind == contract.TriggerEventRecovery; wrote != test.written {
				t.Fatalf("own: round 2 wrote host B's no-data events %+v, want the RECOVERY written %t", closed, test.written)
			}
			if got, want := fixture.openAlertGatesFor(mark, series), []observability.OpenAlertGateFact{{Outcome: observability.OpenAlertGateOutcome(test.own), Records: 1}}; !reflect.DeepEqual(got, want) {
				t.Fatalf("own: the gate answered %+v, want %+v", got, want)
			}

			for _, takeover := range []struct {
				name, outcome string
				// lost is what the first process kept that is deleted before
				// the next takes the Query Group over.
				lost []string
			}{{"handed", test.handed, nil}, {"foreign", test.foreign, []string{"*handover*"}},
				{"unknown", test.unknown, []string{"*handover*", "*:openepisodes:v1:*"}}} {
				first := startRoundsFixture(t, options)
				series = open(first)
				first.stopBundle()
				for _, pattern := range takeover.lost {
					for _, key := range first.redis.Keys(context.Background(), pattern).Val() {
						first.redis.Del(context.Background(), key)
					}
				}
				if takeover.name == "unknown" {
					emptiedOpenAlertRecords(t, first.redis)
				}
				agedOpenAlertRecords(t, first.redis)
				next := options
				next.address, next.client, next.base = first.address, first.redis, first.base
				taken := startRoundsFixture(t, next)
				taken.report(ipSeries(followsHostA), ipSeries(followsHostB))
				mark = taken.mark()
				taken.run(2)
				closing, _ := eventsAbout(taken.written(), "bk_target_ip", followsHostB)
				switch {
				case takeover.outcome == "held_no_open_alert" && len(closing) != 0:
					t.Fatalf("%s: round 2 wrote host B's no-data events %+v; this process knows of no alert of it", takeover.name, closing)
				case takeover.outcome == "passed" && (len(closing) != 1 || closing[0].EventKind != contract.TriggerEventRecovery):
					t.Fatalf("%s: round 2 wrote host B's no-data events %+v, want the RECOVERY of the alert handed over", takeover.name, closing)
				}
				if got, want := taken.openAlertGatesFor(mark, series), []observability.OpenAlertGateFact{{Outcome: observability.OpenAlertGateOutcome(takeover.outcome), Records: 1}}; !reflect.DeepEqual(got, want) {
					t.Fatalf("%s: the gate answered %+v, want %+v", takeover.name, got, want)
				}
			}
		})
	}
}

// openAlertRecords is the keys of alarmd's records of its open alerts.
func openAlertRecords(t *testing.T, client *redis.Client) []string {
	t.Helper()
	keys, err := client.Keys(context.Background(), "*:ownalerts:v1:*").Result()
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

// agedOpenAlertRecords has every strategy's record begin long ago: what the
// gate passes then is in the record, not unknown to it.
func agedOpenAlertRecords(t *testing.T, client *redis.Client) {
	t.Helper()
	for _, key := range openAlertRecords(t, client) {
		if err := client.HSet(context.Background(), key, "_since", 1).Err(); err != nil {
			t.Fatal(err)
		}
	}
}

// emptiedOpenAlertRecords takes every alert out of the records, which stay.
func emptiedOpenAlertRecords(t *testing.T, client *redis.Client) {
	t.Helper()
	for _, key := range openAlertRecords(t, client) {
		for _, field := range client.HKeys(context.Background(), key).Val() {
			if field != "_since" {
				client.HDel(context.Background(), key, field)
			}
		}
	}
}

// recoveryGateSources is recorder's recovery_gate_source, by source.
func recoveryGateSources(t *testing.T, recorder *metric.Recorder) map[string]float64 {
	t.Helper()
	families, err := recorder.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "alarmd_recovery_gate_source" {
			continue
		}
		for _, sample := range family.GetMetric() {
			for _, label := range sample.GetLabel() {
				if label.GetName() == "source" {
					sources[label.GetValue()] = sample.GetGauge().GetValue()
				}
			}
		}
	}
	return sources
}

// The existing bk-monitor deployment's shape, end to end: a Control and
// channel process and a Worker process with no phase_two.linkd block, on
// auto (its source publishes no strategy_revision, so every Plan is on the
// Python-compatible format) and on native (a revisioned strategy, on the
// standard raw event, the platform's own alert pipeline). Each role set
// loads from a file; the bundle builds and activates the Plan, owns its
// Query Group, and holds no RECOVERY of an alert it opened.
func TestTheExistingDeploymentShapeStartsActivatesAndHoldsNoOwnRecovery(t *testing.T) {
	application := validGoAccessApplicationYAML()
	if !strings.Contains(application, applicationLinkdControlPlaneYAML) {
		t.Fatal("the application fixture states no linkd block; removing it would prove nothing")
	}
	application = strings.Replace(application, applicationLinkdControlPlaneYAML, "", 1)
	for name, test := range map[string]struct {
		protocol     string
		unrevisioned bool
		own          string
	}{
		"auto, unrevisioned": {protocol: config.OutputProtocolAuto, unrevisioned: true, own: "protocol_not_gated"},
		"native, revisioned": {protocol: config.OutputProtocolNative, own: "passed"},
	} {
		t.Run(name, func(t *testing.T) {
			contents := strings.Replace(application, "phase_two:\n", "phase_two:\n  output:\n    protocol: "+test.protocol+"\n", 1)
			path := filepath.Join(t.TempDir(), "alarmd.yaml")
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, selected := range []roles.Set{{roles.Control, roles.Channel}, {roles.Worker}} {
				loaded, err := config.LoadWithCredentials(path, selected, config.CredentialsForRoles)
				if err != nil {
					t.Fatalf("roles %v: %v, want the deployment to load", selected, err)
				}
				if loaded.PhaseTwo.Linkd.Present() || loaded.OutputProtocol() != test.protocol {
					t.Fatalf("roles %v: link present %t, protocol %q", selected, loaded.PhaseTwo.Linkd.Present(), loaded.OutputProtocol())
				}
			}
			fixture := startRoundsFixture(t, roundsOptions{hosts: true, unrevisioned: test.unrevisioned,
				configure: withoutTheLink(test.protocol)})
			fixture.run(1)
			raised, _ := eventsAbout(fixture.written(), "bk_target_ip", followsHostB)
			if len(raised) != 1 || raised[0].EventKind != contract.TriggerEventAbnormal {
				t.Fatalf("round 1 sent host B's no-data events %+v, want its anomaly", raised)
			}
			fixture.report(ipSeries(followsHostA), ipSeries(followsHostB))
			mark := fixture.mark()
			fixture.run(2)
			want := []observability.OpenAlertGateFact{{Outcome: observability.OpenAlertGateOutcome(test.own), Records: 1}}
			if got := fixture.openAlertGatesFor(mark, raised[0].RecordRef.DimensionIdentityDigest); !reflect.DeepEqual(got, want) {
				t.Fatalf("the gate answered %+v for the RECOVERY of an alert this process opened, want %+v", got, want)
			}
		})
	}
}
