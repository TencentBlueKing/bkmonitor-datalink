// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package i18n is the language alarmd writes the text a user reads in - an alert's title and content on the alert
// link, and a legacy event's name and description - and every such text in each language. The language is the
// platform's default language at the moment of writing (platformsettings, FieldDefaultLanguage); what was written
// stays as it was.
//
// The reason an alert is closed with is not here: alarmd writes it in its own machine-readable form ("alarmd:
// strategy N <decision>"), which the alert center reads and words in the reader's language.
//
// Where a sentence is one the platform already writes, it is the platform's: its Chinese, and its English as the
// upstream monitor's catalog translates it (bkmonitor/locale/en/LC_MESSAGES/django.po), both at bk-monitor
// 6cad961f36, where every line cited here is. Each text says which. A text the platform has no sentence for is
// alarmd's own, in both languages.
package i18n

import (
	"fmt"
	"strings"
)

// Language is a language alarmd writes in. The set is closed: the product's catalogs carry these two.
type Language string

const (
	// Chinese is simplified Chinese, the platform's default and every value that names no other.
	Chinese Language = "zh-hans"
	// English is English.
	English Language = "en"
)

// Languages is the closed set.
func Languages() []Language { return []Language{Chinese, English} }

// Normalize is the language a configured value names, written as the platform writes its setting ("zh_hans",
// "zh-hans", "en", "en-US"): English for a value that names English, Chinese for every other - traditional Chinese,
// which the product only labels, and the absent value included.
func Normalize(value string) Language {
	value = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(value, "_", "-")))
	if value == "en" || strings.HasPrefix(value, "en-") {
		return English
	}
	return Chinese
}

// Provider is where a writer reads the language of the moment it writes. The nil Provider is Chinese.
type Provider func() Language

// Current is the language to write in now.
func (provider Provider) Current() Language {
	if provider == nil {
		return Chinese
	}
	return Normalize(string(provider()))
}

func pick(language Language, chinese, english string) string {
	if language == English {
		return english
	}
	return chinese
}

// --- The alert link's title and content ---

// Title is an alert's title: its strategy, level and what happened (new: alarmd's own, as it was in English).
func Title(language Language, strategyID int64, levelID uint32, action string) string {
	if language == English {
		return fmt.Sprintf("Strategy %d level %d %s", strategyID, levelID, action)
	}
	return fmt.Sprintf("策略 %d 级别 %d %s", strategyID, levelID, chineseAction(action))
}

// chineseAction is an action word in Chinese; one of another word is written as it is.
func chineseAction(action string) string {
	switch action {
	case "triggered":
		return "触发"
	case "resolved":
		return "恢复"
	case "closed":
		return "关闭"
	}
	return action
}

// WindowContent is a judged value's content: the values, when, and how many points of the window were anomalous
// (new: alarmd's own, as it was in English).
func WindowContent(language Language, values, at string, anomalies, size uint32) string {
	if language == English {
		return fmt.Sprintf("%s at %s; %d of %d points in the window were anomalous", values, at, anomalies, size)
	}
	return fmt.Sprintf("%s（%s）；窗口内 %d 个点中有 %d 个异常", values, at, size, anomalies)
}

// NoValue stands for the values of a decision that carries none (new).
func NoValue(language Language) string {
	return pick(language, "无值", "no value")
}

// InputsJoined joins the inputs of an item detected over several (alarm_backends detect/strategy/
// time_series_forecasting.py:128, " 且 "; English from the upstream catalog, django.po:594, verbatim).
func InputsJoined(language Language, parts []string) string {
	return strings.Join(parts, pick(language, " 且 ", " and "))
}

// NoDataContent is a silent group's content: how many periods it has been silent, as of when (new: the platform's
// sentence names the item, which the link's event does not carry; periods is "" where the point did not carry it).
func NoDataContent(language Language, periods, at string) string {
	if language == English {
		if periods == "" {
			periods = "an unknown number of"
		}
		return fmt.Sprintf("no data for %s periods, as of %s", periods, at)
	}
	if periods == "" {
		periods = "若干"
	}
	return fmt.Sprintf("已经有%s个周期无数据上报，截至 %s", periods, at)
}

// DataAgainContent is a silent group reporting again (new).
func DataAgainContent(language Language, at string) string {
	if language == English {
		return fmt.Sprintf("data reported again, as of %s", at)
	}
	return fmt.Sprintf("数据已重新上报，截至 %s", at)
}

// NoDataEndContent is a level that no data ended, recovered or closed (alarm_backends checker/recover.py:224, the
// handle "恢复" or "关闭"; English from the upstream catalog, django.po:437 with the handle at :443 and :440,
// verbatim).
func NoDataEndContent(language Language, closed bool) string {
	if language == English {
		handle := "Recover"
		if closed {
			handle = "Close"
		}
		return "Number of data reporting in the restoration detection cycle, the alarm has " + handle
	}
	if closed {
		return "在恢复检测周期内无数据上报，告警已关闭"
	}
	return "在恢复检测周期内无数据上报，告警已恢复"
}

// StaleCloseContent is an alert its series' absence closed: the platform's sentence for an expired alert
// (alarm_backends checker/close.py:320; English from the upstream catalog, django.po:414-415, verbatim).
func StaleCloseContent(language Language) string {
	if language == English {
		return "No recovery in the detection data reporting period, the alarm is turned off"
	}
	return "在恢复检测周期内无数据上报，告警已失效"
}

// --- The legacy event's name and description ---

// NoDataName is a no-data event's alert name (alarm_backends core/alert/adapter.py:115; English from the upstream
// catalog, django.po:9, verbatim).
func NoDataName(language Language, name string) string {
	return pick(language, "[无数据] ", "[No Data] ") + name
}

// NoDataDescription is a no-data event's description (alarm_backends core/control/mixins/nodata.py:248; English from
// the upstream catalog, django.po:236, verbatim).
func NoDataDescription(language Language, itemName string, periods int64) string {
	if language == English {
		return fmt.Sprintf("Current Metric (%s) %d have no data reporting cycle", itemName, periods)
	}
	return fmt.Sprintf("当前指标(%s)已经有%d个周期无数据上报", itemName, periods)
}

// AnomalyDescription is a judged event's description: its kind, strategy and item, level and value (new: alarmd's
// own, as it was in English; 级别 and 当前值 as the product's catalogs write level and current value).
func AnomalyDescription(language Language, kind, strategyName, itemName, level, value string) string {
	if language == English {
		return fmt.Sprintf("alarmd %s: %s / %s, level=%s, value=%s", kind, strategyName, itemName, level, value)
	}
	return fmt.Sprintf("alarmd %s：%s / %s，级别=%s，当前值=%s", kind, strategyName, itemName, level, value)
}
