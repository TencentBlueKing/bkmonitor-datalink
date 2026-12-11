// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"context"
	"errors"
	"testing"
	"time"

	"linkd/internal/domain"
)

func TestRenderTemplateAndJinjaRejection(t *testing.T) {
	lookup := func(k string) (any, bool) {
		m := map[string]any{
			"object":         "10.0.0.1",
			"count":          42,
			"flag":           false,
			"primary.object": "host-primary-01",
			"null_field":     nil,
		}
		v, ok := m[k]
		return v, ok
	}

	got, err := RenderTemplate("host={{object}}, n={{ count }}, flag={{flag}}, p={{primary.object}}", lookup)
	if err != nil {
		t.Fatalf("RenderTemplate failed: %v", err)
	}
	want := "host=10.0.0.1, n=42, flag=false, p=host-primary-01"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	// 缺失与显式 null 均返回 ErrTemplateVarMissing。
	for _, tmpl := range []string{"{{missing}}", "{{null_field}}"} {
		if _, err := RenderTemplate(tmpl, lookup); !errors.Is(err, ErrTemplateVarMissing) {
			t.Fatalf("template %q: expected ErrTemplateVarMissing, got %v", tmpl, err)
		}
	}

	// 严禁 Jinja / 函数调用 / 管道 / 嵌套大括号。
	badTemplates := []string{
		"{% if object %}yes{% endif %}",
		"{# comment #}",
		"{{ upper(object) }}",
		"{{ object | lower }}",
		"{{ a + b }}",
		"{{ a.b.c }}",
		"{{ other.field }}",
		"{{{object}}}",
		"{{unclosed",
		"stray }}",
		"{{}}",
	}
	for _, bad := range badTemplates {
		if _, err := ParseTemplate(bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for %q, got %v", bad, err)
		}
	}
}

func TestTriStateAlertExprEvaluation(t *testing.T) {
	ctx := context.Background()
	bindings := []FieldBinding{
		{Key: "name", Path: "title", Type: "text", Method: "path"},
		{Key: "content", Path: "content", Type: "text", Method: "path"},
		{Key: "null_f", Path: "extra_data.null_f", Type: "text", Method: "path"},
		{Key: "empty_f", Path: "extra_data.empty_f", Type: "text", Method: "path"},
		{Key: "zero_f", Path: "extra_data.zero_f", Type: "number", Method: "path"},
		{Key: "false_f", Path: "extra_data.false_f", Type: "boolean", Method: "path"},
		{Key: "missing_f", Path: "extra_data.missing_f", Type: "text", Method: "path"},
		{Key: "inst_id", Path: "subject_id", Type: "number", Method: "path"},
		{Key: "object", Path: "object", Type: "text", Method: "path"},
	}

	view := NewMapFieldView(map[string]any{
		"title":      "CPU high on host-1",
		"content":    "Host host-primary is unreachable",
		"subject_id": int64(1001),
		"extra_data": map[string]any{
			"null_f":  nil,
			"empty_f": "",
			"zero_f":  0,
			"false_f": false,
		},
	}, bindings)

	primaryView := NewMapFieldView(map[string]any{
		"subject_id": float64(1001), // 不同数值类型应按数值精确相等
		"object":     "host-primary",
	}, bindings)

	cases := []struct {
		name            string
		expr            AlertExpr
		allowPrimaryRef bool
		want            TriState
	}{
		{name: "eq_match", expr: AlertExpr{Field: "name", Op: OpEq, Value: "CPU high on host-1", HasValue: true}, want: TriTrue},
		{name: "neq_match", expr: AlertExpr{Field: "name", Op: OpNeq, Value: "other", HasValue: true}, want: TriTrue},
		{name: "in_match", expr: AlertExpr{Field: "zero_f", Op: OpIn, Values: []any{0, 1}, HasValues: true}, want: TriTrue},
		{name: "not_in_match", expr: AlertExpr{Field: "zero_f", Op: OpNotIn, Values: []any{"0", false, nil}, HasValues: true}, want: TriTrue},
		{name: "contains_match", expr: AlertExpr{Field: "name", Op: OpContains, Value: "host-1", HasValue: true}, want: TriTrue},
		{name: "not_contains_false", expr: AlertExpr{Field: "name", Op: OpNotContains, Value: "host-1", HasValue: true}, want: TriFalse},
		{name: "regex_match", expr: AlertExpr{Field: "name", Op: OpRegex, Value: "^CPU.*host-[0-9]+$", HasValue: true}, want: TriTrue},

		// 严格区分 null / "" / 0 / false / 缺失
		{name: "null_eq_null", expr: AlertExpr{Field: "null_f", Op: OpEq, Value: nil, HasValue: true}, want: TriTrue},
		{name: "null_eq_empty_str_false", expr: AlertExpr{Field: "null_f", Op: OpEq, Value: "", HasValue: true}, want: TriFalse},
		{name: "empty_str_eq_empty", expr: AlertExpr{Field: "empty_f", Op: OpEq, Value: "", HasValue: true}, want: TriTrue},
		{name: "zero_eq_false_false", expr: AlertExpr{Field: "zero_f", Op: OpEq, Value: false, HasValue: true}, want: TriFalse},
		{name: "zero_eq_str_zero_false", expr: AlertExpr{Field: "zero_f", Op: OpEq, Value: "0", HasValue: true}, want: TriFalse},
		{name: "false_eq_false", expr: AlertExpr{Field: "false_f", Op: OpEq, Value: false, HasValue: true}, want: TriTrue},

		// 缺失字段全部返回 Unknown，且经 neq / not_in / not_contains / not 绝不翻转为 True！
		{name: "missing_eq_unknown", expr: AlertExpr{Field: "missing_f", Op: OpEq, Value: "x", HasValue: true}, want: TriUnknown},
		{name: "missing_neq_unknown", expr: AlertExpr{Field: "missing_f", Op: OpNeq, Value: "x", HasValue: true}, want: TriUnknown},
		{name: "missing_not_in_unknown", expr: AlertExpr{Field: "missing_f", Op: OpNotIn, Values: []any{"x"}, HasValues: true}, want: TriUnknown},
		{name: "missing_not_contains_unknown", expr: AlertExpr{Field: "missing_f", Op: OpNotContains, Value: "x", HasValue: true}, want: TriUnknown},
		{name: "not_missing_stays_unknown", expr: AlertExpr{Not: &AlertExpr{Field: "missing_f", Op: OpEq, Value: "x", HasValue: true}}, want: TriUnknown},

		// Kleene 组合真值表：False 吸收 Unknown，True 吸收 Unknown
		{name: "all_false_absorbs_unknown", expr: AlertExpr{All: []*AlertExpr{
			{Field: "missing_f", Op: OpEq, Value: "x", HasValue: true},
			{Field: "name", Op: OpEq, Value: "wrong", HasValue: true},
		}}, want: TriFalse},
		{name: "any_true_absorbs_unknown", expr: AlertExpr{Any: []*AlertExpr{
			{Field: "missing_f", Op: OpEq, Value: "x", HasValue: true},
			{Field: "name", Op: OpContains, Value: "CPU", HasValue: true},
		}}, want: TriTrue},

		// 双告警上下文 valueRef（保留原类型）与 valueTemplate
		{name: "primary_valueRef_typed_eq", allowPrimaryRef: true, expr: AlertExpr{Field: "inst_id", Op: OpEq, ValueRef: "$primary.inst_id"}, want: TriTrue},
		{name: "primary_valueTemplate_contains", allowPrimaryRef: true, expr: AlertExpr{Field: "content", Op: OpContains, ValueTemplate: "Host {{primary.object}} is unreachable"}, want: TriTrue},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ic issueCollector
			refs := map[string]struct{}{}
			compiled := compileAlertExpr(&tc.expr, "/alert", tc.allowPrimaryRef, refs, &ic)
			if err := ic.err(); err != nil {
				t.Fatalf("compileAlertExpr failed: %v", err)
			}
			got, _ := compiled.Evaluate(ctx, EvaluateContext{View: view, Primary: primaryView})
			if got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestFieldViewOverwriteAndDomainAdapters(t *testing.T) {
	bindings := []FieldBinding{
		{Key: "name", Path: "title", Type: "text", Method: "path"},
		{Key: "zero_f", Path: "extra_data.zero_f", Type: "number", Method: "path"},
		{Key: "false_f", Path: "extra_data.false_f", Type: "boolean", Method: "path"},
		{Key: "empty_f", Path: "extra_data.empty_f", Type: "text", Method: "path"},
		{Key: "null_f", Path: "extra_data.null_f", Type: "text", Method: "path"},
		{Key: "missing_f", Path: "extra_data.missing_f", Type: "text", Method: "path"},
		{Key: "alarm_time", Path: "", Type: "date", Method: "builtin"},
	}

	v := NewMapFieldView(map[string]any{
		"title": "orig",
		"extra_data": map[string]any{
			"zero_f":  0,
			"false_f": false,
			"empty_f": "",
			"null_f":  nil,
		},
	}, bindings)

	// overwrite=false 不得覆写合法 0 与 false。
	if changed, _, _, err := v.Set("zero_f", 99, false); err != nil || changed {
		t.Fatalf("expected zero_f preserved, changed=%v err=%v", changed, err)
	}
	if changed, _, _, err := v.Set("false_f", true, false); err != nil || changed {
		t.Fatalf("expected false_f preserved, changed=%v err=%v", changed, err)
	}
	// overwrite=false 对 ""、null、缺失均生效。
	if changed, _, _, err := v.Set("empty_f", "filled", false); err != nil || !changed {
		t.Fatalf("expected empty_f overwritten, changed=%v err=%v", changed, err)
	}
	if changed, _, _, err := v.Set("null_f", "filled", false); err != nil || !changed {
		t.Fatalf("expected null_f overwritten, changed=%v err=%v", changed, err)
	}
	if changed, _, _, err := v.Set("missing_f", "filled", false); err != nil || !changed {
		t.Fatalf("expected missing_f set, changed=%v err=%v", changed, err)
	}
	// 多次覆写同一字段，raw_overrides 始终保留首次修改前原值。
	_, _, _, _ = v.Set("name", "v1", true)
	_, _, _, _ = v.Set("name", "v2", true)
	if v.RawOverrides()["title"] != "orig" {
		t.Fatalf("raw_overrides[title] = %v, want orig", v.RawOverrides()["title"])
	}

	// 验证 Event 与 Alert 适配器及 builtin alarm_time。
	occurred := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	begin := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	ev := &domain.Event{Title: "ev-title", OccurredAt: occurred}
	evView := NewEventFieldView(ev, "critical", bindings)
	if val, ok, _ := evView.Get("alarm_time"); !ok || val != occurred.Format(time.RFC3339Nano) {
		t.Fatalf("event alarm_time = %v (ok=%v)", val, ok)
	}
	al := &domain.Alert{Title: "al-title", BeginAt: begin}
	alView := NewAlertFieldView(al, bindings)
	if val, ok, _ := alView.Get("alarm_time"); !ok || val != begin.Format(time.RFC3339Nano) {
		t.Fatalf("alert alarm_time = %v (ok=%v)", val, ok)
	}
}

func TestScheduleAndCalendarSafety(t *testing.T) {
	ctx := context.Background()
	shanghai, _ := time.LoadLocation("Asia/Shanghai")

	sched, err := CompileSchedule(&ScheduleSpec{
		Windows: []ScheduleWindow{
			{Type: WindowWeekly, DaysOfWeek: []int{1, 2, 3, 4, 5}, StartTime: "09:00:00", EndTime: "18:00:00"},
			{Type: WindowMonthly, DaysOfMonth: []int{31}, StartTime: "20:00:00", EndTime: "22:00:00"},
			{Type: WindowOnce, StartAt: "2026-12-08T20:00:00+08:00", EndAt: "2026-12-09T02:00:00+08:00"},
		},
		Calendar: &CalendarRef{Ref: "cal-holiday", Mode: CalendarExclude},
	}, "Asia/Shanghai")
	if err != nil {
		t.Fatalf("CompileSchedule failed: %v", err)
	}

	// 2026-12-01 是周二，09:00:00 与 18:00:00 两端包含。
	tueStart := time.Date(2026, 12, 1, 9, 0, 0, 0, shanghai)
	tueEnd := time.Date(2026, 12, 1, 18, 0, 0, 0, shanghai)
	tueAfter := time.Date(2026, 12, 1, 18, 0, 1, 0, shanghai)

	// 1. 日历不可达（nil provider）在 exclude 模式下绝不能误放行，必须返回 TriUnknown！
	if state, _ := EvaluateSchedule(ctx, "t1", sched, tueStart, nil); state != TriUnknown {
		t.Fatalf("exclude with nil calendar must be TriUnknown, got %s", state)
	}

	// 2. 日历超出覆盖范围返回 TriUnknown。
	calProvider := &StaticCalendarProvider{
		Snapshots: map[string]CalendarSnapshot{
			"t1|cal-holiday": {
				Ref:            "cal-holiday",
				CoveredFrom:    time.Date(2026, 12, 1, 0, 0, 0, 0, shanghai),
				CoveredThrough: time.Date(2026, 12, 31, 23, 59, 59, 0, shanghai),
				Intervals: []CalendarInterval{
					{
						Start: time.Date(2026, 12, 2, 0, 0, 0, 0, shanghai),
						End:   time.Date(2026, 12, 2, 23, 59, 59, 0, shanghai),
					},
				},
			},
		},
	}

	if state, _ := EvaluateSchedule(ctx, "t1", sched, tueStart, calProvider); state != TriTrue {
		t.Fatalf("expected TriTrue at exact start boundary, got %s", state)
	}
	if state, _ := EvaluateSchedule(ctx, "t1", sched, tueEnd, calProvider); state != TriTrue {
		t.Fatalf("expected TriTrue at exact end boundary, got %s", state)
	}
	if state, _ := EvaluateSchedule(ctx, "t1", sched, tueAfter, calProvider); state != TriFalse {
		t.Fatalf("expected TriFalse after end boundary, got %s", state)
	}

	// 2026-12-02 在排除日历中 -> TriFalse。
	wedHoliday := time.Date(2026, 12, 2, 10, 0, 0, 0, shanghai)
	if state, _ := EvaluateSchedule(ctx, "t1", sched, wedHoliday, calProvider); state != TriFalse {
		t.Fatalf("expected TriFalse on excluded holiday, got %s", state)
	}

	// once 窗口跨天本身合法（startAt < endAt），2026-12-09 01:30 命中。
	onceHit := time.Date(2026, 12, 9, 1, 30, 0, 0, shanghai)
	if state, _ := EvaluateSchedule(ctx, "t1", sched, onceHit, calProvider); state != TriTrue {
		t.Fatalf("expected TriTrue inside once window, got %s", state)
	}

	// include 模式验证交集。
	schedInclude, err := CompileSchedule(&ScheduleSpec{
		Windows:  []ScheduleWindow{{Type: WindowDaily, StartTime: "00:00:00", EndTime: "23:59:59"}},
		Calendar: &CalendarRef{Ref: "cal-holiday", Mode: CalendarInclude},
	}, "Asia/Shanghai")
	if err != nil {
		t.Fatalf("CompileSchedule include failed: %v", err)
	}
	if state, _ := EvaluateSchedule(ctx, "t1", schedInclude, wedHoliday, calProvider); state != TriTrue {
		t.Fatalf("expected TriTrue in include calendar, got %s", state)
	}
	if state, _ := EvaluateSchedule(ctx, "t1", schedInclude, tueStart, calProvider); state != TriFalse {
		t.Fatalf("expected TriFalse outside include calendar, got %s", state)
	}
}

type stubTargetResolver struct {
	state TriState
	err   error
}

func (s stubTargetResolver) MatchTarget(_ context.Context, _ TargetMatchInput, _ *TargetSpec) (TriState, error) {
	return s.state, s.err
}

func TestEvaluateTargetSelectors(t *testing.T) {
	ctx := context.Background()
	p, err := ParsePolicyYAML([]byte(`
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: t-sel, name: target test, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        target:
          model: cw-Host
          selectors:
            - type: instances
              instances:
                - { model_id: "cw-Host", model_inst_id: "1001", entity_uid: "cw-Host|1001" }
            - type: dynamic_group
              provider: kingeye
              dynamic_group_id: "dg-1"
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then: { decision: shield, reason: "maint" }
`))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	target := p.Spec.Rules[0].When.Target

	// 命中静态 instances 直接返回 TriTrue（无需动态 resolver）。
	if s, _ := EvaluateTarget(ctx, TargetMatchInput{TenantID: "t1", ModelID: "cw-Host", InstanceID: "1001"}, target, nil); s != TriTrue {
		t.Fatalf("expected TriTrue for static instance hit, got %s", s)
	}
	// 未命中静态 instances 且无动态 resolver -> TriUnknown。
	if s, _ := EvaluateTarget(ctx, TargetMatchInput{TenantID: "t1", ModelID: "cw-Host", InstanceID: "2002"}, target, nil); s != TriUnknown {
		t.Fatalf("expected TriUnknown without dynamic TargetResolver, got %s", s)
	}
	// 提供动态 resolver 命中 -> TriTrue。
	if s, _ := EvaluateTarget(ctx, TargetMatchInput{TenantID: "t1", ModelID: "cw-Host", InstanceID: "2002"}, target, stubTargetResolver{state: TriTrue}); s != TriTrue {
		t.Fatalf("expected TriTrue from dynamic TargetResolver, got %s", s)
	}
	// 模型不匹配 -> TriFalse。
	if s, _ := EvaluateTarget(ctx, TargetMatchInput{TenantID: "t1", ModelID: "cw-Switch", InstanceID: "1001"}, target, nil); s != TriFalse {
		t.Fatalf("expected TriFalse on model mismatch, got %s", s)
	}
}
