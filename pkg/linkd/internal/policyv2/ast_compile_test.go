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
	"errors"
	"strings"
	"testing"
)

func standardBindings() []FieldBinding {
	return []FieldBinding{
		{Key: "name", Path: "title", Type: "text", Method: "path"},
		{Key: "content", Path: "content", Type: "text", Method: "path"},
		{Key: "severity", Path: "severity", Type: "text", Method: "path", Writable: BoolPtr(false)},
		{Key: "object", Path: "object", Type: "text", Method: "path"},
		{Key: "model_inst_id", Path: "subject_id", Type: "text", Method: "path"},
		{Key: "source_name", Path: "event_source_id", Type: "text", Method: "path", Writable: BoolPtr(false)},
		{Key: "custom_region", Path: "extra_data.region", Type: "text", Method: "path"},
		{Key: "custom_component", Path: "extra_data.component", Type: "text", Method: "path"},
		{Key: "custom_port", Path: "extra_data.port", Type: "text", Method: "path"},
		{Key: "item_id", Path: "", Type: "text", Method: "builtin"},
	}
}

func TestParseAndCompileAllFiveKindsYAML(t *testing.T) {
	bindings := standardBindings()
	digest := ComputeBindingsDigest(bindings)

	cases := []struct {
		name      string
		yaml      string
		wantKind  Kind
		wantRules int
	}{
		{
			name:      "AlertEnrichPolicy_cmdb_and_normal",
			wantKind:  KindEnrich,
			wantRules: 2,
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertEnrichPolicy
metadata:
  id: enrich-demo-src
  name: 示例来源丰富策略
  enabled: true
scope:
  source: src_demo_kafka
spec:
  rules:
    - id: r-normal-first-in-yaml
      name: 字段标准化与提取
      stage: normal
      enabled: true
      when:
        alert:
          all:
            - { field: name, op: contains, value: "MySQL" }
      then:
        mode: transform
        steps:
          - id: s-set
            type: set
            targetField: custom_component
            value: "mysql-{{custom_region}}"
            overwrite: true
          - id: s-extract
            type: extract
            sourceField: content
            pattern: "port=([0-9]+)"
            group: 1
            targetField: custom_port
            overwrite: true
          - id: s-replace
            type: replace
            sourceField: name
            pattern: "^\\[TEST\\]\\s*"
            replacement: ""
            targetField: name
            overwrite: true
    - id: r-cmdb-host
      name: 主机实例定位与属性补全
      stage: cmdb
      enabled: true
      when:
        alert:
          all:
            - { field: object, op: contains, value: "192.0.2." }
      then:
        mode: lookup_cmdb
        model: cw-Host
        instanceMatch:
          all:
            - { alertField: object, op: eq, modelAttr: bk_host_innerip }
        mappings:
          - { targetField: object, modelAttr: bk_host_innerip, overwrite: true }
          - { targetField: custom_region, modelAttr: bk_region, overwrite: false }
`,
		},
		{
			name:      "AlertSuppressionPolicy_debounce",
			wantKind:  KindSuppression,
			wantRules: 1,
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertSuppressionPolicy
metadata:
  id: suppress-cpu-jitter
  name: CPU 抖动防抖抑制
  enabled: true
scope:
  space: "0"
spec:
  timezone: Asia/Shanghai
  timeBasis: processed_at
  rules:
    - id: r-debounce
      when:
        target:
          model: cw-Host
          selectors:
            - type: instances
              instances:
                - { model_id: "cw-Host", model_inst_id: "1001", entity_uid: "cw-Host|1001" }
            - type: topo_node
              provider: cmdb_mainline
              bk_biz_id: 2
              topology_node_id: "set|12"
            - type: dynamic_group
              provider: kingeye
              dynamic_group_id: "dg-001"
        alert:
          all:
            - { field: name, op: contains, value: "CPU" }
        schedule:
          windows:
            - { type: daily, startTime: "00:00:00", endTime: "23:59:59" }
      then:
        decision: debounce
        debounce:
          window: { value: 30, unit: hour }
          threshold: 3
`,
		},
		{
			name:      "AlertShieldPolicy_time_shield",
			wantKind:  KindShield,
			wantRules: 1,
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata:
  id: shield-night-maint
  name: 夜间变更维护屏蔽
  enabled: true
scope:
  space: "2"
spec:
  timezone: Asia/Shanghai
  timeBasis: ingested_at
  rules:
    - id: r-maint
      when:
        target:
          model: cw-Host
        alert:
          all:
            - { field: severity, op: in, values: ["warning", "info"] }
        schedule:
          windows:
            - { type: daily, startTime: "01:00:00", endTime: "05:00:00" }
            - { type: once, startAt: "2026-12-08T20:00:00+08:00", endAt: "2026-12-09T02:00:00+08:00" }
      then:
        decision: shield
        reason: "例行维护窗口屏蔽"
        addTags: ["tag-maint", "tag-night", "tag-maint"]
`,
		},
		{
			name:      "AlertConvergencePolicy_custom_dependency",
			wantKind:  KindConvergence,
			wantRules: 1,
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy
metadata:
  id: conv-host-agent
  name: 宿主机宕机收敛 Agent 失联
  enabled: true
scope:
  space: "2"
spec:
  rules:
    - id: r-custom-dep
      when:
        schedule:
          windows:
            - { type: weekly, daysOfWeek: [1, 2, 3, 4, 5], startTime: "00:00:00", endTime: "23:59:59" }
      then:
        decision: converge
        scheme:
          type: custom_dependency
          window: { value: 5, unit: minute }
          primary:
            alert:
              all:
                - { field: name, op: contains, value: "主机不可达" }
          child:
            alert:
              all:
                - { field: name, op: contains, value: "Agent 心跳丢失" }
                - { field: model_inst_id, op: eq, valueRef: "$primary.model_inst_id" }
                - { field: content, op: contains, valueTemplate: "宿主 {{primary.object}} 不可达" }
`,
		},
		{
			name:      "AlertConvergencePolicy_cmdb_dependency",
			wantKind:  KindConvergence,
			wantRules: 1,
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy
metadata:
  id: conv-switch-cmdb
  name: 交换机中断收敛下游
  enabled: true
scope:
  space: "2"
spec:
  rules:
    - id: r-cmdb-dep
      when:
        schedule:
          windows:
            - { type: daily, startTime: "00:00:00", endTime: "23:59:59" }
      then:
        decision: converge
        scheme:
          type: cmdb_dependency
          window: { value: 1440, unit: minute }
          primary:
            model: cw-Switch
            alert:
              all:
                - { field: name, op: contains, value: "交换机端口中断" }
          targets:
            - model: cw-Host
              relation:
                asstId: "switch_connect_host"
              alert:
                all:
                  - { field: name, op: contains, value: "主机不可达" }
`,
		},
		{
			name:      "AlertConvergencePolicy_aggregate",
			wantKind:  KindConvergence,
			wantRules: 1,
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy
metadata:
  id: conv-agg
  name: 主机告警聚合
  enabled: true
scope:
  space: "0"
spec:
  rules:
    - id: r-agg
      when:
        target:
          model: cw-Host
        schedule:
          windows:
            - { type: monthly, daysOfMonth: [1, 15, 31], startTime: "00:00:00", endTime: "04:00:00" }
      then:
        decision: converge
        scheme:
          type: aggregate
          window: { value: 5, unit: minute }
          groupBy: ["model_inst_id", "source_name"]
`,
		},
		{
			name:      "AlertHandlePolicy_dispatch_with_preSteps_and_calendar",
			wantKind:  KindHandle,
			wantRules: 1,
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy
metadata:
  id: handle-core-dispatch
  name: 核心业务致命告警分派
  enabled: true
scope:
  space: "2"
spec:
  timezone: Asia/Shanghai
  priority: 10
  rules:
    - id: r-dispatch
      when:
        target:
          model: cw-Host
        alert:
          all:
            - { field: severity, op: eq, value: "critical" }
        schedule:
          windows:
            - { type: daily, startTime: "00:00:00", endTime: "23:59:59" }
          calendar:
            ref: "cal-workday"
            mode: include
      then:
        action: dispatch
        preSteps:
          - id: pre-ai-diag
            type: ai_analysis
            params: { topK: 3 }
        assignees:
          dutyGroups: ["duty-sre-oncall"]
          users: []
          groups: []
          departments: []
        remark: "请优先排查对象 {{object}}"
        notify:
          delaySeconds: 0
          methods: ["wecom", "mail"]
          robots:
            - { channel: qy_weixin_robot, robotId: "robot-ops", atType: at_dispatch }
          notResponseRemindMinutes: 15
          notCloseRemindMinutes: 60
          upgrade:
            afterMinutes: 30
            assignees:
              groups: ["group-ops-lead"]
`,
		},
		{
			name:      "AlertHandlePolicy_auto_close_ticket_heal",
			wantKind:  KindHandle,
			wantRules: 3,
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy
metadata:
  id: handle-multi-actions
  name: 多动作验证
  enabled: true
scope:
  space: "2"
spec:
  priority: 999
  rules:
    - id: r-close
      when:
        alert: { field: severity, op: eq, value: "info" }
        schedule:
          windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }]
      then:
        action: auto_close
        reason: "低优自动关闭"
        notify: { scenes: ["auto_resolve"], methods: ["mail"] }
    - id: r-ticket
      when:
        alert: { field: severity, op: eq, value: "warning" }
        schedule:
          windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }]
      then:
        action: create_ticket
        ticketSystemId: "itsm-prod"
        ticketFlowId: "flow-01"
        closeAlertOnFinish: true
        params: { summary: "[{{severity}}] {{name}} - {{object}}" }
    - id: r-heal
      when:
        alert: { field: severity, op: eq, value: "critical" }
        schedule:
          windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }]
      then:
        action: auto_heal
        healFlowId: "heal-restart"
        needApproval: true
        approvers: { dutyGroups: ["duty-sre"] }
        retryTimes: 2
        closeAlertOnFinish: true
        params: { target_ip: "{{object}}" }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := ParsePolicy([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("ParsePolicy failed: %v", err)
			}
			compiled, err := Compile(p, CompileOptions{
				FieldBindings:         bindings,
				BindingsDigest:        digest,
				RequireFieldBindings:  true,
				RequireBindingsDigest: true,
			})
			if err != nil {
				t.Fatalf("Compile failed: %v", err)
			}
			if compiled.Policy.Kind != tc.wantKind {
				t.Fatalf("kind = %q, want %q", compiled.Policy.Kind, tc.wantKind)
			}
			if len(compiled.Rules) != tc.wantRules {
				t.Fatalf("rules = %d, want %d", len(compiled.Rules), tc.wantRules)
			}
			if tc.wantKind == KindEnrich {
				// 验证 Enrich 规则已按 cmdb 优先于 normal 排序。
				if compiled.Rules[0].Raw.Stage != EnrichStageCMDB || compiled.Rules[1].Raw.Stage != EnrichStageNormal {
					t.Fatalf("enrich rule ordering mismatch: got %q then %q", compiled.Rules[0].Raw.Stage, compiled.Rules[1].Raw.Stage)
				}
			}
			if tc.wantKind == KindShield {
				// 验证 addTags 去重。
				if len(compiled.Rules[0].Shield.AddTags) != 2 {
					t.Fatalf("addTags not deduplicated: %v", compiled.Rules[0].Shield.AddTags)
				}
			}
		})
	}
}

func TestStrictParseRejectsUnknownFieldsAndDuplicateKeys(t *testing.T) {
	t.Run("unknown_top_field_json", func(t *testing.T) {
		raw := `{"apiVersion":"kac.kingeye.io/v1alpha1","kind":"AlertShieldPolicy","extraField":1}`
		if _, err := ParsePolicyJSON([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid, got %v", err)
		}
	})

	t.Run("unknown_then_field_yaml", func(t *testing.T) {
		raw := `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: test, enabled: true }
scope: { space: "0" }
spec:
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then:
        decision: shield
        reason: "maint"
        unknownActionField: true
`
		if _, err := ParsePolicyYAML([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for unknown then field, got %v", err)
		}
	})

	t.Run("duplicate_key_json", func(t *testing.T) {
		raw := `{"apiVersion":"kac.kingeye.io/v1alpha1","kind":"AlertShieldPolicy","kind":"AlertShieldPolicy"}`
		if _, err := ParsePolicyJSON([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for duplicate JSON key, got %v", err)
		}
	})

	t.Run("duplicate_key_yaml", func(t *testing.T) {
		raw := "apiVersion: kac.kingeye.io/v1alpha1\nkind: AlertShieldPolicy\nkind: AlertShieldPolicy\n"
		if _, err := ParsePolicyYAML([]byte(raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("expected ErrInvalid for duplicate YAML key, got %v", err)
		}
	})
}

func TestCompileValidationBoundaries(t *testing.T) {
	bindings := standardBindings()
	digest := ComputeBindingsDigest(bindings)

	long81 := strings.Repeat("a", 81)
	long51 := strings.Repeat("中", 51)
	long31 := strings.Repeat("规", 31)
	long501 := strings.Repeat("因", 501)

	cases := []struct {
		name     string
		yaml     string
		opts     *CompileOptions
		wantCode string
	}{
		{
			name:     "id_over_80",
			wantCode: "invalid_id",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: ` + long81 + `, name: ok, enabled: true }
scope: { space: "0" }
spec:
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
		{
			name:     "space_policy_name_over_50",
			wantCode: "invalid_name",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: "` + long51 + `", enabled: true }
scope: { space: "0" }
spec:
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
		{
			name:     "enrich_rule_name_over_30",
			wantCode: "invalid_enrich_rule_name",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertEnrichPolicy
metadata: { id: e1, name: ok, enabled: true }
scope: { source: src_1 }
spec:
  rules:
    - id: r1
      name: "` + long31 + `"
      stage: normal
      then:
        mode: transform
        steps:
          - { id: s1, type: set, targetField: custom_region, value: "gz", overwrite: true }
`,
		},
		{
			name:     "target_selectors_without_model",
			wantCode: "invalid_target_model",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        target:
          selectors:
            - type: dynamic_group
              provider: kingeye
              dynamic_group_id: dg-1
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
		{
			name:     "target_selector_entity_uid_mismatch",
			wantCode: "invalid_target_selectors",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: ok, enabled: true }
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
                - { model_id: "cw-Host", model_inst_id: "1001", entity_uid: "wrong" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
		{
			name:     "periodic_cross_midnight_forbidden",
			wantCode: "cross_midnight_forbidden",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "22:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
		{
			name:     "once_startAt_not_before_endAt",
			wantCode: "invalid_time_range",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: once, startAt: "2026-12-09T02:00:00+08:00", endAt: "2026-12-09T02:00:00+08:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
		{
			name:     "invalid_re2_regex_lookahead_rejected",
			wantCode: "invalid_regex",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        alert: { field: name, op: regex, value: "(?=foo)bar" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
		{
			name:     "jinja_rejected_in_enrich_set",
			wantCode: "invalid_template",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertEnrichPolicy
metadata: { id: e1, name: ok, enabled: true }
scope: { source: src_1 }
spec:
  rules:
    - id: r1
      name: bad-tmpl
      stage: normal
      then:
        mode: transform
        steps:
          - { id: s1, type: set, targetField: custom_region, value: "{% if true %}gz{% endif %}", overwrite: true }
`,
		},
		{
			name:     "function_call_rejected_in_handle_remark",
			wantCode: "invalid_template",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy
metadata: { id: h1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  priority: 10
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        action: dispatch
        remark: "{{ upper(object) }}"
`,
		},
		{
			name:     "enrich_same_step_overlapping_write_targets",
			wantCode: "write_target_conflict",
			opts: &CompileOptions{
				FieldBindings: []FieldBinding{
					{Key: "extra_a", Path: "extra_data.a", Type: "object", Method: "path"},
					{Key: "extra_a_b", Path: "extra_data.a.b", Type: "text", Method: "path"},
				},
			},
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertEnrichPolicy
metadata: { id: e1, name: ok, enabled: true }
scope: { source: src_1 }
spec:
  rules:
    - id: r1
      name: overlap-cmdb
      stage: cmdb
      then:
        mode: lookup_cmdb
        model: cw-Host
        mappings:
          - { targetField: extra_a, modelAttr: a, overwrite: true }
          - { targetField: extra_a_b, modelAttr: b, overwrite: true }
`,
		},
		{
			name:     "enrich_readonly_system_field_rejected",
			wantCode: "readonly_system_field",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertEnrichPolicy
metadata: { id: e1, name: ok, enabled: true }
scope: { source: src_1 }
spec:
  rules:
    - id: r1
      name: write-fp
      stage: normal
      then:
        mode: transform
        steps:
          - { id: s1, type: set, targetField: fingerprint, value: "fake", overwrite: true }
`,
		},
		{
			name:     "suppression_window_over_30_days",
			wantCode: "window_exceeds_limit",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertSuppressionPolicy
metadata: { id: sup1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  timeBasis: processed_at
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        decision: debounce
        debounce: { window: { value: 721, unit: hour }, threshold: 3 }
`,
		},
		{
			name:     "suppression_threshold_over_10000",
			wantCode: "out_of_range",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertSuppressionPolicy
metadata: { id: sup1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  timeBasis: processed_at
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        decision: debounce
        debounce: { window: { value: 5, unit: minute }, threshold: 10001 }
`,
		},
		{
			name:     "shield_reason_over_500",
			wantCode: "invalid_reason",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: sh1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  timeBasis: ingested_at
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then: { decision: shield, reason: "` + long501 + `" }
`,
		},
		{
			name:     "convergence_window_over_1440m",
			wantCode: "window_out_of_range",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy
metadata: { id: c1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        target: { model: cw-Host }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        decision: converge
        scheme:
          type: aggregate
          window: { value: 1441, unit: minute }
          groupBy: ["model_inst_id"]
`,
		},
		{
			name:     "handle_priority_out_of_range",
			wantCode: "out_of_range",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy
metadata: { id: h1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  priority: 1000
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then: { action: auto_close, reason: "ok" }
`,
		},
		{
			name:     "handle_auto_heal_missing_approvers",
			wantCode: "required",
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy
metadata: { id: h1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  priority: 10
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "23:59:59" }] }
      then:
        action: auto_heal
        healFlowId: "f1"
        needApproval: true
`,
		},
		{
			name:     "bindings_digest_mismatch",
			wantCode: "bindings_digest_mismatch",
			opts: &CompileOptions{
				FieldBindings:         bindings,
				BindingsDigest:        "sha256:0000",
				RequireFieldBindings:  true,
				RequireBindingsDigest: true,
			},
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        alert: { field: name, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
		{
			name:     "missing_field_binding",
			wantCode: "missing_field_binding",
			opts: &CompileOptions{
				FieldBindings:         bindings,
				BindingsDigest:        digest,
				RequireFieldBindings:  true,
				RequireBindingsDigest: true,
			},
			yaml: `
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata: { id: s1, name: ok, enabled: true }
scope: { space: "2" }
spec:
  rules:
    - id: r1
      when:
        alert: { field: undeclared_field, op: eq, value: "x" }
        schedule: { windows: [{ type: daily, startTime: "00:00:00", endTime: "06:00:00" }] }
      then: { decision: shield, reason: "maint" }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := ParsePolicyYAML([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			opts := CompileOptions{}
			if tc.opts != nil {
				opts = *tc.opts
			}
			_, err = Compile(p, opts)
			if err == nil {
				t.Fatalf("expected validation error with code %q, got nil", tc.wantCode)
			}
			var verr *ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("expected *ValidationError, got %T: %v", err, err)
			}
			found := false
			for _, issue := range verr.Issues {
				if issue.Code == tc.wantCode {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected issue code %q, got issues: %+v", tc.wantCode, verr.Issues)
			}
		})
	}
}
