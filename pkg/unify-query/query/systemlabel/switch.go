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

	"github.com/spf13/viper"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/eventbus"
)

// EnabledConfigPath turns the system label handling on. It is off by default: an environment whose ingestion does not
// write Salt, or whose own data happens to carry a label of that name, keeps every query and result exactly as before.
// Turn it on before the ingestion starts writing Salt. Environment variable: UNIFY-QUERY_QUERY_SYSTEM_LABEL_BK_SALT_ENABLED.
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

// Capability is the name under which the capabilities endpoint reports the switch, so that the side turning Salt on
// can check every query instance first.
const Capability = "bk_salt_system_label"

var enabled atomic.Bool

// Enabled is the one switch every entry of this package checks first: Rewrite, Labels, WithoutSalt and Hidden. Off,
// each of them returns what the query path did before this package existed.
func Enabled() bool { return enabled.Load() }

// SetEnabled sets the switch; LoadConfig calls it from the configuration, tests call it directly.
func SetEnabled(on bool) { enabled.Store(on) }

// CapabilityState is the value the capabilities endpoint reports for Capability.
func CapabilityState() string {
	if Enabled() {
		return "enabled"
	}
	return "disabled"
}

func setDefaultConfig() {
	viper.SetDefault(EnabledConfigPath, false)
}

// LoadConfig reads the switch from the configuration (file, environment or default).
func LoadConfig() {
	SetEnabled(viper.GetBool(EnabledConfigPath))
}

func init() {
	if err := eventbus.EventBus.Subscribe(eventbus.EventSignalConfigPreParse, setDefaultConfig); err != nil {
		fmt.Printf("failed to subscribe event->[%s] for system label default config.", eventbus.EventSignalConfigPreParse)
	}
	if err := eventbus.EventBus.Subscribe(eventbus.EventSignalConfigPostParse, LoadConfig); err != nil {
		fmt.Printf("failed to subscribe event->[%s] for system label config.", eventbus.EventSignalConfigPostParse)
	}
}
