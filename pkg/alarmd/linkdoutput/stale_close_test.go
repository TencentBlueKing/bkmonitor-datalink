// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package linkdoutput

import (
	"encoding/json"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/i18n"
)

// staleClose is the decision's level recovered closed and ended by its series' absence, on an absent series' event,
// as trigger.BuildAbsentStaleCloseV1 builds it.
func staleClose(event *contract.TriggerEventV1) {
	event.EventKind = contract.TriggerEventRecovery
	event.RecordRef.Absent = true
	event.Observed.Values = map[string]json.RawMessage{}
	event.LevelResults[0].Result = contract.LevelResultRecovery
	event.LevelResults[0].DetectEvidence = nil
	event.LevelResults[0].DecisionWindow.Recovery.EndedBy = contract.RecoveryEndedBySeriesAbsent
	event.LevelResults[0].DecisionWindow.Recovery.End = contract.RecoveryEndClose
}

// A series' absence closes its alert at every level (016 B16 section 5): one evaluation, the link's reserved severity
// __ALL__ with closed (standard-event.md: "__ALL__ 是 alarmd 全级别关闭使用的保留标记 ... 只允许与 action: closed 一起使用"),
// its reason alarmd's machine-readable "alarmd: strategy N series absent", which the alert center's mapping reads
// (system_close_reason.py, "alarmd: strategy ([1-9][0-9]*) (.+)"). The title is the level's close; the content the
// platform's own sentence for an expired alert (checker/close.py:320), in English the upstream catalog's translation of
// it (django.po:414-415), verbatim. No value.
func TestASeriesAbsenceClosesItsAlertAtEveryLevelInThePlatformsWords(t *testing.T) {
	for _, cell := range []struct {
		language       i18n.Language
		title, content string
	}{
		{i18n.Chinese, `"策略 123 级别 2 关闭"`, `"在恢复检测周期内无数据上报，告警已失效"`},
		{i18n.English, `"Strategy 123 level 2 closed"`, `"No recovery in the detection data reporting period, the alarm is turned off"`},
	} {
		message := convertIn(t, cell.language, decision(staleClose))
		assertFields(t, message, map[string]string{
			"evaluations": `[{"severity":"__ALL__","action":"closed","action_reason":"alarmd: strategy 123 series absent"}]`,
			"title":       cell.title,
			"content":     cell.content,
		})
		if _, valued := message["values"]; valued {
			t.Fatalf("%s: a series' absence close carries values: %s", cell.language, message["values"])
		}
	}
}

// Only the absence ending closes at every level: a no-data end of the same absent series is still its level's own,
// recovered as it was written.
func TestANoDataEndIsStillItsLevelsOwn(t *testing.T) {
	message := convertIn(t, i18n.Chinese, decision(func(event *contract.TriggerEventV1) {
		staleClose(event)
		event.LevelResults[0].DecisionWindow.Recovery.EndedBy = contract.RecoveryEndedByNoData
		event.LevelResults[0].DecisionWindow.Recovery.End = ""
	}))
	assertFields(t, message, map[string]string{
		"evaluations": `[{"severity":"warning","action":"resolved","action_reason":""}]`,
		"content":     `"在恢复检测周期内无数据上报，告警已恢复"`,
	})
}
