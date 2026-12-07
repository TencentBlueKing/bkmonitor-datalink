// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package systemlabel

import (
	"fmt"
	"sync/atomic"
	"time"

	"github.com/spf13/viper"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/eventbus"
)

// EnabledConfigPath is the system label handling's emergency stop. On, the default, each request decides once whether
// it reads a table that may hold Salt (Active, from the table's salt switchovers in its route), and only such a request
// is rewritten and has Salt stripped; every other request, and every request in an environment whose tables never had a
// switchover, runs exactly as before this package existed. Off, no request is rewritten: on a table whose ingestion
// writes Salt it is then an ordinary label again, so without() groupings split by it and binary operations between two
// tables may match nothing. Turn it off only for a defect in this package. Environment variable:
// UNIFY-QUERY_QUERY_SYSTEM_LABEL_BK_SALT_ENABLED.
//
// Known issue, accepted with the switch (nothing here works around it): when a table starts getting Salt, or its salt
// key changes, each entity's old series (without Salt, or with the old value) and its new series are written side by
// side for a while, so the two overlap in time. Over that overlap a binary operation (matched ignoring Salt) or the
// one side of group_left sees two series for one entity, and VM fails the query with "duplicate time series on the
// left/right side of ...". VM merges such a pair as long as they share at most two points of the queried range, so a
// range query fails as a whole once it covers more than two steps of the overlap, and succeeds again for ranges after
// it. Measured on VictoriaMetrics v1.106.1 with a 1 minute step and the two series overlapping from 15 to 20 minutes:
// 0-30m, 15-17m and 17-20m fail, 14-16m and 21-30m succeed; an old series ending before the new one starts merges and
// never fails (query/systemlabel vm_matrix_test.go, TestVMSwitchOverlapMeasure). Without an error, an aggregation
// such as sum or count over entities still counts both series while the old one is within the lookback window: one
// step for a gauge, a window length for rate and *_over_time (TestVMSwitchMoment, TestVMSwitchMatrix).
const EnabledConfigPath = "query.system_label.bk_salt.enabled"

// LateMarginConfigPath is how long before a table's first switchover a point may still carry Salt: Salt is written as
// the data arrives, and a late point (a host buffer, a resend, the backlog replayed when the ingestion restarts) keeps
// its own earlier timestamp. A point later than this shows as one more series with Salt. Default 1h.
const LateMarginConfigPath = "query.system_label.bk_salt.late_margin"

// ClockSkewMarginConfigPath is how far a data source's clock may run ahead: a table whose last switchover is a disable
// that took effect is read as free of Salt only from that switchover's To plus this margin. Default 10m.
const ClockSkewMarginConfigPath = "query.system_label.bk_salt.clock_skew_margin"

// Capability is the name under which the capabilities endpoint reports the handling, so that the side turning Salt on
// for a table can check every query instance first.
const Capability = "bk_salt_system_label"

// The values reported for Capability: PerTable when the switch is on and requests decide by the tables they read,
// Disabled when the switch is off. A version before the per table decision reported "enabled" for an instance that
// strips Salt from every request; the side turning Salt on takes it as too old.
const (
	PerTable = "per_table"
	Disabled = "disabled"
)

var (
	enabled         atomic.Bool
	lateMargin      atomic.Int64
	clockSkewMargin atomic.Int64
)

// Enabled reports the switch. Off, Active is false for every request, so nothing in this package changes a query.
func Enabled() bool { return enabled.Load() }

// SetEnabled sets the switch; LoadConfig calls it from the configuration, tests call it directly.
func SetEnabled(on bool) { enabled.Store(on) }

// LateMargin is LateMarginConfigPath's value.
func LateMargin() time.Duration { return time.Duration(lateMargin.Load()) }

// ClockSkewMargin is ClockSkewMarginConfigPath's value.
func ClockSkewMargin() time.Duration { return time.Duration(clockSkewMargin.Load()) }

// SetMargins sets both margins; LoadConfig calls it from the configuration, tests call it directly.
func SetMargins(late, clockSkew time.Duration) {
	lateMargin.Store(int64(late))
	clockSkewMargin.Store(int64(clockSkew))
}

// CapabilityState is the value the capabilities endpoint reports for Capability.
func CapabilityState() string {
	if Enabled() {
		return PerTable
	}
	return Disabled
}

const (
	defaultLateMargin      = time.Hour
	defaultClockSkewMargin = 10 * time.Minute
)

func setDefaultConfig() {
	viper.SetDefault(EnabledConfigPath, true)
	viper.SetDefault(LateMarginConfigPath, defaultLateMargin)
	viper.SetDefault(ClockSkewMarginConfigPath, defaultClockSkewMargin)
}

// LoadConfig reads the switch and the margins from the configuration (file, environment or default). A margin that is
// not a positive duration falls back to its default: a zero margin would read late points as free of Salt.
func LoadConfig() {
	SetEnabled(viper.GetBool(EnabledConfigPath))
	late, skew := viper.GetDuration(LateMarginConfigPath), viper.GetDuration(ClockSkewMarginConfigPath)
	if late <= 0 {
		late = defaultLateMargin
	}
	if skew <= 0 {
		skew = defaultClockSkewMargin
	}
	SetMargins(late, skew)
}

func init() {
	// The margins hold their defaults before any configuration is read (and in tests that never read one).
	SetMargins(defaultLateMargin, defaultClockSkewMargin)
	if err := eventbus.EventBus.Subscribe(eventbus.EventSignalConfigPreParse, setDefaultConfig); err != nil {
		fmt.Printf("failed to subscribe event->[%s] for system label default config.", eventbus.EventSignalConfigPreParse)
	}
	if err := eventbus.EventBus.Subscribe(eventbus.EventSignalConfigPostParse, LoadConfig); err != nil {
		fmt.Printf("failed to subscribe event->[%s] for system label config.", eventbus.EventSignalConfigPostParse)
	}
}
