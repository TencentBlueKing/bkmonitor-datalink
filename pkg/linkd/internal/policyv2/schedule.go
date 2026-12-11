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
	"fmt"
	"strings"
	"time"
)

// CalendarInterval 描述日历展开后的单段闭区间 [Start, End]。
type CalendarInterval struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// CalendarSnapshot 表示某租户下共享日历在覆盖区间内的不可变展开结果。
type CalendarSnapshot struct {
	Ref            string             `json:"ref"`
	Revision       string             `json:"revision,omitempty"`
	CoveredFrom    time.Time          `json:"covered_from,omitempty"`
	CoveredThrough time.Time          `json:"covered_through,omitempty"`
	Intervals      []CalendarInterval `json:"intervals,omitempty"`
}

// CalendarProvider 抽象只读共享日历查询端口，由调用方按租户注入实现。
type CalendarProvider interface {
	ResolveCalendar(ctx context.Context, tenantID, ref string, at time.Time) (CalendarSnapshot, error)
}

// StaticCalendarProvider 是基于内存快照的只读日历提供器，便于离线单测与试算。
type StaticCalendarProvider struct {
	Snapshots map[string]CalendarSnapshot // key: tenantID + "|" + ref 或仅 ref
}

// ResolveCalendar 查找租户专属或通用测试快照，缺失时返回 ErrUnavailable。
func (p *StaticCalendarProvider) ResolveCalendar(_ context.Context, tenantID, ref string, _ time.Time) (CalendarSnapshot, error) {
	if p == nil {
		return CalendarSnapshot{}, fmt.Errorf("%w: nil calendar provider", ErrUnavailable)
	}
	if snap, ok := p.Snapshots[tenantID+"|"+ref]; ok {
		return snap, nil
	}
	if snap, ok := p.Snapshots[ref]; ok {
		return snap, nil
	}
	return CalendarSnapshot{}, fmt.Errorf("%w: calendar %q not found", ErrUnavailable, ref)
}

// CompiledSchedule 保存校验并预编译后的时间窗与可选日历引用。
type CompiledSchedule struct {
	Timezone string
	Location *time.Location
	Windows  []compiledWindow
	Calendar *CalendarRef
}

type compiledWindow struct {
	windowType  WindowType
	startAt     time.Time
	endAt       time.Time
	startTOD    time.Duration
	endTOD      time.Duration
	daysOfWeek  [8]bool  // ISO-8601: 1=周一 .. 7=周日
	daysOfMonth [32]bool // 1..31
}

// CompileSchedule 校验并编译 ScheduleSpec；周期窗口禁止跨午夜，once 校验 startAt < endAt。
func CompileSchedule(spec *ScheduleSpec, timezone string) (*CompiledSchedule, error) {
	var ic issueCollector
	compiled := compileScheduleCollect(spec, timezone, "/when/schedule", &ic)
	if err := ic.err(); err != nil {
		return nil, err
	}
	return compiled, nil
}

func compileScheduleCollect(spec *ScheduleSpec, timezone, basePath string, ic *issueCollector) *CompiledSchedule {
	tz := strings.TrimSpace(timezone)
	if tz == "" {
		tz = DefaultTimezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		ic.addf("/spec/timezone", "invalid_timezone", "invalid IANA timezone %q: %v", tz, err)
		return nil
	}
	if spec == nil {
		ic.add(basePath, "required", "schedule is required")
		return nil
	}
	if len(spec.Windows) == 0 {
		ic.add(basePath+"/windows", "required", "schedule.windows must not be empty")
		return nil
	}
	if len(spec.Windows) > 128 {
		ic.add(basePath+"/windows", "limit_exceeded", "schedule.windows exceeds 128 items")
		return nil
	}

	out := &CompiledSchedule{
		Timezone: tz,
		Location: loc,
		Windows:  make([]compiledWindow, 0, len(spec.Windows)),
	}
	for i, w := range spec.Windows {
		wPath := fmt.Sprintf("%s/windows/%d", basePath, i)
		cw, ok := compileWindow(w, loc, wPath, ic)
		if ok {
			out.Windows = append(out.Windows, cw)
		}
	}

	if spec.Calendar != nil {
		calPath := basePath + "/calendar"
		ref := strings.TrimSpace(spec.Calendar.Ref)
		if ref == "" || len(ref) > 128 {
			ic.add(calPath+"/ref", "invalid_calendar_ref", "calendar.ref length must be 1..128")
		}
		if spec.Calendar.Mode != CalendarInclude && spec.Calendar.Mode != CalendarExclude {
			ic.addf(calPath+"/mode", "invalid_calendar_mode", "calendar.mode must be 'include' or 'exclude', got %q", spec.Calendar.Mode)
		}
		out.Calendar = &CalendarRef{Ref: ref, Mode: spec.Calendar.Mode}
	}
	return out
}

func compileWindow(w ScheduleWindow, loc *time.Location, path string, ic *issueCollector) (compiledWindow, bool) {
	beforeCount := len(ic.issues)
	cw := compiledWindow{windowType: w.Type}
	switch w.Type {
	case WindowOnce:
		if w.StartTime != "" || w.EndTime != "" || len(w.DaysOfWeek) > 0 || len(w.DaysOfMonth) > 0 {
			ic.add(path, "invalid_window_fields", "once window only allows startAt and endAt")
		}
		startAt, err := parseScheduleTimestamp(w.StartAt, loc)
		if err != nil {
			ic.addf(path+"/startAt", "invalid_timestamp", "invalid startAt: %v", err)
		}
		endAt, err := parseScheduleTimestamp(w.EndAt, loc)
		if err != nil {
			ic.addf(path+"/endAt", "invalid_timestamp", "invalid endAt: %v", err)
		}
		if len(ic.issues) == beforeCount && !startAt.Before(endAt) {
			ic.add(path, "invalid_time_range", "once window requires startAt < endAt")
		}
		cw.startAt = startAt
		cw.endAt = endAt
	case WindowDaily:
		if w.StartAt != "" || w.EndAt != "" || len(w.DaysOfWeek) > 0 || len(w.DaysOfMonth) > 0 {
			ic.add(path, "invalid_window_fields", "daily window only allows startTime and endTime")
		}
		cw.startTOD, cw.endTOD = parsePeriodicTimeRange(w.StartTime, w.EndTime, path, ic)
	case WindowWeekly:
		if w.StartAt != "" || w.EndAt != "" || len(w.DaysOfMonth) > 0 {
			ic.add(path, "invalid_window_fields", "weekly window only allows daysOfWeek, startTime and endTime")
		}
		if len(w.DaysOfWeek) == 0 {
			ic.add(path+"/daysOfWeek", "required", "weekly window requires non-empty daysOfWeek (1..7)")
		}
		for idx, d := range w.DaysOfWeek {
			if d < 1 || d > 7 {
				ic.addf(fmt.Sprintf("%s/daysOfWeek/%d", path, idx), "out_of_range", "daysOfWeek must be ISO-8601 1..7, got %d", d)
				continue
			}
			if cw.daysOfWeek[d] {
				ic.addf(fmt.Sprintf("%s/daysOfWeek/%d", path, idx), "duplicate", "duplicate dayOfWeek %d", d)
				continue
			}
			cw.daysOfWeek[d] = true
		}
		cw.startTOD, cw.endTOD = parsePeriodicTimeRange(w.StartTime, w.EndTime, path, ic)
	case WindowMonthly:
		if w.StartAt != "" || w.EndAt != "" || len(w.DaysOfWeek) > 0 {
			ic.add(path, "invalid_window_fields", "monthly window only allows daysOfMonth, startTime and endTime")
		}
		if len(w.DaysOfMonth) == 0 {
			ic.add(path+"/daysOfMonth", "required", "monthly window requires non-empty daysOfMonth (1..31)")
		}
		for idx, d := range w.DaysOfMonth {
			if d < 1 || d > 31 {
				ic.addf(fmt.Sprintf("%s/daysOfMonth/%d", path, idx), "out_of_range", "daysOfMonth must be 1..31, got %d", d)
				continue
			}
			if cw.daysOfMonth[d] {
				ic.addf(fmt.Sprintf("%s/daysOfMonth/%d", path, idx), "duplicate", "duplicate dayOfMonth %d", d)
				continue
			}
			cw.daysOfMonth[d] = true
		}
		cw.startTOD, cw.endTOD = parsePeriodicTimeRange(w.StartTime, w.EndTime, path, ic)
	default:
		ic.addf(path+"/type", "invalid_window_type", "unsupported schedule window type %q", w.Type)
	}
	return cw, len(ic.issues) == beforeCount
}

func parseScheduleTimestamp(raw string, loc *time.Location) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, fmt.Errorf("timestamp is required")
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts, nil
	}
	if ts, err := time.ParseInLocation("2006-01-02T15:04:05", s, loc); err == nil {
		return ts, nil
	}
	return time.Time{}, fmt.Errorf("expected RFC3339 timestamp, got %q", raw)
}

func parsePeriodicTimeRange(startRaw, endRaw, path string, ic *issueCollector) (time.Duration, time.Duration) {
	startTOD, errStart := parseTimeOfDay(startRaw)
	if errStart != nil {
		ic.addf(path+"/startTime", "invalid_time", "invalid startTime: %v", errStart)
	}
	endTOD, errEnd := parseTimeOfDay(endRaw)
	if errEnd != nil {
		ic.addf(path+"/endTime", "invalid_time", "invalid endTime: %v", errEnd)
	}
	if errStart == nil && errEnd == nil && startTOD >= endTOD {
		ic.add(path, "cross_midnight_forbidden", "periodic window requires startTime < endTime (cross-midnight must be split)")
	}
	return startTOD, endTOD
}

func parseTimeOfDay(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if len(s) != 8 || s[2] != ':' || s[5] != ':' {
		return 0, fmt.Errorf("expected HH:MM:SS, got %q", raw)
	}
	t, err := time.Parse("15:04:05", s)
	if err != nil {
		return 0, fmt.Errorf("expected HH:MM:SS, got %q", raw)
	}
	return time.Duration(t.Hour())*time.Hour +
		time.Duration(t.Minute())*time.Minute +
		time.Duration(t.Second())*time.Second, nil
}

// EvaluateSchedule 在指定时刻按策略时区评估时间窗并集 W 与可选共享日历 C 的交/差集。
// 当配置了日历但日历不可达、出错或未覆盖评估时刻时，必须返回 TriUnknown，绝不在 exclude 下误放行。
func EvaluateSchedule(ctx context.Context, tenantID string, sched *CompiledSchedule, at time.Time, cal CalendarProvider) (TriState, string) {
	if sched == nil {
		return TriTrue, ""
	}
	if at.IsZero() {
		return TriUnknown, "evaluation timestamp is zero"
	}
	if err := ctx.Err(); err != nil {
		return TriUnknown, "context canceled"
	}

	inWindows := sched.matchWindows(at)
	if !inWindows {
		// 基础时间窗 W 为 false，无论是 W ∩ C 还是 W \ C 结果均确定为 false。
		return TriFalse, "outside schedule windows"
	}
	if sched.Calendar == nil {
		return TriTrue, ""
	}
	if cal == nil {
		return TriUnknown, fmt.Sprintf("calendar %q provider unavailable", sched.Calendar.Ref)
	}
	snap, err := cal.ResolveCalendar(ctx, tenantID, sched.Calendar.Ref, at)
	if err != nil {
		return TriUnknown, fmt.Sprintf("calendar %q lookup failed", sched.Calendar.Ref)
	}
	if (!snap.CoveredFrom.IsZero() && at.Before(snap.CoveredFrom)) ||
		(!snap.CoveredThrough.IsZero() && at.After(snap.CoveredThrough)) {
		return TriUnknown, fmt.Sprintf("calendar %q does not cover evaluation time", sched.Calendar.Ref)
	}

	inCalendar := false
	for _, iv := range snap.Intervals {
		if !at.Before(iv.Start) && !at.After(iv.End) {
			inCalendar = true
			break
		}
	}
	switch sched.Calendar.Mode {
	case CalendarInclude:
		if inCalendar {
			return TriTrue, ""
		}
		return TriFalse, fmt.Sprintf("outside included calendar %q", sched.Calendar.Ref)
	case CalendarExclude:
		if inCalendar {
			return TriFalse, fmt.Sprintf("excluded by calendar %q", sched.Calendar.Ref)
		}
		return TriTrue, ""
	default:
		return TriUnknown, "invalid calendar mode"
	}
}

func (s *CompiledSchedule) matchWindows(at time.Time) bool {
	local := at.In(s.Location)
	tod := time.Duration(local.Hour())*time.Hour +
		time.Duration(local.Minute())*time.Minute +
		time.Duration(local.Second())*time.Second +
		time.Duration(local.Nanosecond())
	isoWeekday := goWeekdayToISO(local.Weekday())
	dayOfMonth := local.Day()

	for _, w := range s.Windows {
		switch w.windowType {
		case WindowOnce:
			if !at.Before(w.startAt) && !at.After(w.endAt) {
				return true
			}
		case WindowDaily:
			if tod >= w.startTOD && tod <= w.endTOD {
				return true
			}
		case WindowWeekly:
			if w.daysOfWeek[isoWeekday] && tod >= w.startTOD && tod <= w.endTOD {
				return true
			}
		case WindowMonthly:
			if dayOfMonth >= 1 && dayOfMonth <= 31 && w.daysOfMonth[dayOfMonth] && tod >= w.startTOD && tod <= w.endTOD {
				return true
			}
		}
	}
	return false
}

func goWeekdayToISO(wd time.Weekday) int {
	if wd == time.Sunday {
		return 7
	}
	return int(wd)
}
