// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

func TestQueryAvailabilityEvidence(t *testing.T) {
	type input struct {
		role         execution.InputRole
		completeness execution.Completeness
		streamed     bool
	}
	p := execution.InputRolePrimary
	u, f, partial := execution.CompletenessUnavailable, execution.CompletenessFull, execution.CompletenessPartial
	for _, test := range []struct {
		name   string
		inputs []input
		want   execution.QueryAvailability
	}{
		{"no queries", nil, execution.QueryAvailabilityUnknown},
		{"all unavailable shared consumers", []input{{p, u, false}, {p, u, false}}, execution.QueryAvailabilityUnavailable},
		{"full empty", []input{{p, f, false}}, execution.QueryAvailabilityAvailable},
		{"mixed primary", []input{{p, u, false}, {p, f, false}}, execution.QueryAvailabilityAvailable},
		{"dependency availability cannot mask primary failure", []input{{p, u, false}, {execution.InputRoleAlgorithmDependency, f, true}}, execution.QueryAvailabilityUnavailable},
		{"partial empty", []input{{p, partial, false}}, execution.QueryAvailabilityUnknown},
		{"partial usable stream", []input{{p, partial, true}, {p, u, false}}, execution.QueryAvailabilityAvailable},
		{"unavailable invalidates provisional stream", []input{{p, u, true}}, execution.QueryAvailabilityUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			var evidence queryAvailabilityEvidence
			for _, item := range test.inputs {
				evidence.observe(execution.NamedInputBinding{Role: item.role, Disposition: execution.AccessAvailable}, execution.PhysicalQueryCompletion{Completeness: item.completeness}, item.streamed, true)
			}
			if got := evidence.availability(); got != test.want {
				t.Fatalf("availability=%v, want %v", got, test.want)
			}
		})
	}
}

func TestMixedBackendAndLocalFailureDoesNotCooldown(t *testing.T) {
	var evidence queryAvailabilityEvidence
	binding := execution.NamedInputBinding{Role: execution.InputRolePrimary}
	physical := execution.PhysicalQueryCompletion{Completeness: execution.CompletenessUnavailable}
	evidence.observe(binding, physical, false, true)
	evidence.observe(binding, physical, false, false)
	if got := evidence.availability(); got != execution.QueryAvailabilityUnknown {
		t.Fatalf("mixed backend/local availability=%v", got)
	}
	physical.Completeness = execution.CompletenessFull
	evidence.observe(binding, physical, false, false)
	if got := evidence.availability(); got != execution.QueryAvailabilityAvailable {
		t.Fatalf("healthy sibling availability=%v", got)
	}
}

// The reason handed out is the first unavailable primary's own, as its
// binding attributes it; a dependency's never, and none when the query was
// not unavailable.
func TestTheUnavailableReasonIsThePrimarysOwn(t *testing.T) {
	unavailable := execution.PhysicalQueryCompletion{Completeness: execution.CompletenessUnavailable}
	var evidence queryAvailabilityEvidence
	evidence.observe(execution.NamedInputBinding{Role: execution.InputRoleAlgorithmDependency, ReasonCode: contract.ReasonQueryTimeout}, unavailable, false, true)
	evidence.observe(execution.NamedInputBinding{Role: execution.InputRolePrimary, ReasonCode: contract.ReasonQueryTargetMissing}, unavailable, false, true)
	evidence.observe(execution.NamedInputBinding{Role: execution.InputRolePrimary, ReasonCode: contract.ReasonQueryUnavailable}, unavailable, false, true)
	if got := evidence.unavailableReason(); got != contract.ReasonQueryTargetMissing {
		t.Fatalf("reason = %q, want the first primary's %s", got, contract.ReasonQueryTargetMissing)
	}
	var unattributed queryAvailabilityEvidence
	unattributed.observe(execution.NamedInputBinding{Role: execution.InputRolePrimary, ReasonCode: contract.ReasonQueryUnavailable,
		UnavailableAttribution: execution.UnavailableNoAttemptReason}, unavailable, false, true)
	if got := unattributed.unavailableReason(); got != execution.ReasonQueryReasonUnrecorded {
		t.Fatalf("reason = %q, want %s for a code no attempt named", got, execution.ReasonQueryReasonUnrecorded)
	}
	unattributed.observe(execution.NamedInputBinding{Role: execution.InputRolePrimary}, execution.PhysicalQueryCompletion{Completeness: execution.CompletenessFull}, false, true)
	if got := unattributed.unavailableReason(); got != "" {
		t.Fatalf("reason = %q for an available query, want none", got)
	}
}

// A round is missed by its primary queries alone: one that a later read may
// answer, and none refused as it is written - a round with both would be
// refused again however often it is asked for.
func TestARoundIsMissedByWhyItsPrimaryFailed(t *testing.T) {
	primary, dependency := execution.InputRolePrimary, execution.InputRoleAlgorithmDependency
	timeout := []execution.RouteAttemptFact{{Result: execution.RouteAttemptFailed, HTTPStatus: 504}}
	refused := []execution.RouteAttemptFact{{Result: execution.RouteAttemptFailed, HTTPStatus: 422}}
	type query struct {
		role     execution.InputRole
		reason   string
		attempts []execution.RouteAttemptFact
		answered bool
	}
	for name, test := range map[string]struct {
		queries []query
		want    bool
	}{
		"timed out":                             {[]query{{role: primary, attempts: timeout}}, true},
		"refused":                               {[]query{{role: primary, attempts: refused}}, false},
		"one of each":                           {[]query{{role: primary, attempts: timeout}, {role: primary, attempts: refused}}, false},
		"one answered, one timed out":           {[]query{{role: primary, answered: true}, {role: primary, attempts: timeout}}, true},
		"only a history query timed out":        {[]query{{role: primary, answered: true}, {role: dependency, attempts: timeout}}, false},
		"a history query refused beside it":     {[]query{{role: primary, attempts: timeout}, {role: dependency, attempts: refused}}, true},
		"no time left to send it":               {[]query{{role: primary, reason: contract.ReasonExecutionBudgetExhausted}}, true},
		"set aside before it was sent":          {[]query{{role: primary, reason: contract.ReasonReadinessBudgetInvalid}}, false},
		"set aside beside one that timed out":   {[]query{{role: primary, reason: contract.ReasonReadinessBudgetInvalid}, {role: primary, attempts: timeout}}, true},
		"answered":                              {[]query{{role: primary, answered: true}}, false},
		"answered after a failed attempt at it": {[]query{{role: primary, attempts: timeout, answered: true}}, false},
	} {
		var evidence queryAvailabilityEvidence
		for _, asked := range test.queries {
			physical := execution.PhysicalQueryCompletion{Completeness: execution.CompletenessUnavailable}
			if asked.answered {
				physical.Completeness = execution.CompletenessFull
			}
			physical.RouteFacts.Attempts = asked.attempts
			evidence.observe(execution.NamedInputBinding{Role: asked.role, ReasonCode: execution.ReasonCode(asked.reason)}, physical, false, true)
		}
		if got := evidence.roundMissed(); got != test.want {
			t.Errorf("%s: missed %t, want %t", name, got, test.want)
		}
	}
}
