// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package i18n

import "testing"

// A configured value names English when it is English in any of the ways the platform writes it, and Chinese
// otherwise: simplified as written by the platform's environment ("zh_hans") or its setting ("zh-hans"), traditional
// (which the product only labels), another language, and nothing at all.
func TestAValueNamesEnglishOrElseChinese(t *testing.T) {
	for value, want := range map[string]Language{
		"en": English, "EN": English, " en ": English, "en-US": English, "en_us": English,
		"zh_hans": Chinese, "zh-hans": Chinese, "zh-cn": Chinese, "zh-hant": Chinese, "ja": Chinese, "": Chinese, "english": Chinese,
	} {
		if got := Normalize(value); got != want {
			t.Errorf("Normalize(%q) = %s, want %s", value, got, want)
		}
	}
	if got := Provider(nil).Current(); got != Chinese {
		t.Fatalf("no provider: %s, want Chinese", got)
	}
	if got := Provider(func() Language { return "en_US" }).Current(); got != English {
		t.Fatalf("a provider answering en_US: %s, want English", got)
	}
}

// Every sentence the platform writes is the platform's: the Chinese from alarm_backends, the English from the upstream
// monitor's catalog (bkmonitor/locale/en/LC_MESSAGES/django.po), verbatim, both at bk-monitor 6cad961f36. The
// expectations are copied from those files.
func TestThePlatformsSentencesAreItsOwnInEachLanguage(t *testing.T) {
	for name, cell := range map[string]struct {
		text             func(Language) string
		chinese, english string
	}{
		"no data ended, recovered": {func(l Language) string { return NoDataEndContent(l, false) },
			"在恢复检测周期内无数据上报，告警已恢复", "Number of data reporting in the restoration detection cycle, the alarm has Recover"},
		"no data ended, closed": {func(l Language) string { return NoDataEndContent(l, true) },
			"在恢复检测周期内无数据上报，告警已关闭", "Number of data reporting in the restoration detection cycle, the alarm has Close"},
		"a no-data name": {func(l Language) string { return NoDataName(l, "cpu usage") }, "[无数据] cpu usage", "[No Data] cpu usage"},
		"a no-data description": {func(l Language) string { return NoDataDescription(l, "CPU使用率", 7) },
			"当前指标(CPU使用率)已经有7个周期无数据上报", "Current Metric (CPU使用率) 7 have no data reporting cycle"},
		"inputs joined": {func(l Language) string { return InputsJoined(l, []string{"a=1", "b=2"}) }, "a=1 且 b=2", "a=1 and b=2"},
	} {
		if got := cell.text(Chinese); got != cell.chinese {
			t.Errorf("%s in Chinese: %q, want %q", name, got, cell.chinese)
		}
		if got := cell.text(English); got != cell.english {
			t.Errorf("%s in English: %q, want %q", name, got, cell.english)
		}
	}
}

// alarmd's own texts are written in each language; the English ones are what alarmd wrote before it wrote Chinese.
func TestAlarmdsOwnTextsAreWrittenInEachLanguage(t *testing.T) {
	for name, cell := range map[string]struct {
		text             func(Language) string
		chinese, english string
	}{
		"title":           {func(l Language) string { return Title(l, 123, 2, "triggered") }, "策略 123 级别 2 触发", "Strategy 123 level 2 triggered"},
		"title, resolved": {func(l Language) string { return Title(l, 123, 2, "resolved") }, "策略 123 级别 2 恢复", "Strategy 123 level 2 resolved"},
		"title, closed":   {func(l Language) string { return Title(l, 123, 2, "closed") }, "策略 123 级别 2 关闭", "Strategy 123 level 2 closed"},
		"window": {func(l Language) string { return WindowContent(l, "value=92.5%", "2025-09-01T00:00:00Z", 3, 5) },
			"value=92.5%（2025-09-01T00:00:00Z）；窗口内 5 个点中有 3 个异常",
			"value=92.5% at 2025-09-01T00:00:00Z; 3 of 5 points in the window were anomalous"},
		"no value": {NoValue, "无值", "no value"},
		"no data": {func(l Language) string { return NoDataContent(l, "5", "2025-09-01T00:00:00Z") },
			"已经有5个周期无数据上报，截至 2025-09-01T00:00:00Z", "no data for 5 periods, as of 2025-09-01T00:00:00Z"},
		"no data, uncounted": {func(l Language) string { return NoDataContent(l, "", "2025-09-01T00:00:00Z") },
			"已经有若干个周期无数据上报，截至 2025-09-01T00:00:00Z", "no data for an unknown number of periods, as of 2025-09-01T00:00:00Z"},
		"data again": {func(l Language) string { return DataAgainContent(l, "2025-09-01T00:00:00Z") },
			"数据已重新上报，截至 2025-09-01T00:00:00Z", "data reported again, as of 2025-09-01T00:00:00Z"},
		"anomaly": {func(l Language) string { return AnomalyDescription(l, "ANOMALY", "cpu", "usage", "2", "92.5") },
			"alarmd ANOMALY：cpu / usage，级别=2，当前值=92.5", "alarmd ANOMALY: cpu / usage, level=2, value=92.5"},
	} {
		if got := cell.text(Chinese); got != cell.chinese {
			t.Errorf("%s in Chinese: %q, want %q", name, got, cell.chinese)
		}
		if got := cell.text(English); got != cell.english {
			t.Errorf("%s in English: %q, want %q", name, got, cell.english)
		}
	}
}
