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
	"os"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The package's tests describe the handling itself, so they run with the switch on; the tests below turn it off.
func TestMain(m *testing.M) {
	SetEnabled(true)
	os.Exit(m.Run())
}

func switchOff(t *testing.T) {
	t.Helper()
	SetEnabled(false)
	t.Cleanup(func() { SetEnabled(true) })
}

// The switch is the emergency stop: off, no request is active whatever its tables read, and the capabilities endpoint
// reports it disabled.
func TestSwitchOffMakesNoRequestActive(t *testing.T) {
	to := int64(1300)
	salted := map[string][]Switchover{"t": {{Kind: "enable", From: 1000, To: &to, Applied: true}}}
	all := Window{Unbounded: true}
	require.True(t, Active(salted, all))
	switchOff(t)
	assert.False(t, Active(salted, all))
	assert.Equal(t, Disabled, CapabilityState())
}

func TestSwitchOnDecidesPerTable(t *testing.T) {
	assert.Equal(t, PerTable, CapabilityState())
	assert.True(t, Hidden(Salt, false))
	assert.False(t, Hidden(Salt, true), "named by the request")
	assert.False(t, Hidden("pod", false))
}

// The switch is on unless the configuration turns it off.
func TestSwitchFollowsTheConfiguration(t *testing.T) {
	old := viper.Get(EnabledConfigPath)
	t.Cleanup(func() {
		viper.Set(EnabledConfigPath, old)
		SetEnabled(true)
	})
	setDefaultConfig()
	viper.Set(EnabledConfigPath, nil)
	LoadConfig()
	assert.True(t, Enabled(), "default")

	viper.Set(EnabledConfigPath, false)
	LoadConfig()
	assert.False(t, Enabled())

	viper.Set(EnabledConfigPath, "true")
	LoadConfig()
	assert.True(t, Enabled())
}

// The margins default to 1h and 10m, follow the configuration, and fall back to the default when not positive.
func TestMarginsFollowTheConfiguration(t *testing.T) {
	oldLate, oldSkew := viper.Get(LateMarginConfigPath), viper.Get(ClockSkewMarginConfigPath)
	t.Cleanup(func() {
		viper.Set(LateMarginConfigPath, oldLate)
		viper.Set(ClockSkewMarginConfigPath, oldSkew)
		SetMargins(time.Hour, 10*time.Minute)
	})
	setDefaultConfig()
	viper.Set(LateMarginConfigPath, nil)
	viper.Set(ClockSkewMarginConfigPath, nil)
	LoadConfig()
	assert.Equal(t, time.Hour, LateMargin())
	assert.Equal(t, 10*time.Minute, ClockSkewMargin())

	viper.Set(LateMarginConfigPath, "30m")
	viper.Set(ClockSkewMarginConfigPath, "2m")
	LoadConfig()
	assert.Equal(t, 30*time.Minute, LateMargin())
	assert.Equal(t, 2*time.Minute, ClockSkewMargin())

	viper.Set(LateMarginConfigPath, "0s")
	viper.Set(ClockSkewMarginConfigPath, "-1m")
	LoadConfig()
	assert.Equal(t, time.Hour, LateMargin())
	assert.Equal(t, 10*time.Minute, ClockSkewMargin())
}
