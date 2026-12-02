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

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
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

// Off, every entry returns what the query path had before this package: the expression as written, the labels as VM
// returned them (bk_salt included), the label names unfiltered, nothing hidden.
func TestSwitchOffLeavesEverythingAsWritten(t *testing.T) {
	switchOff(t)
	for _, c := range oracleQueries {
		expr, err := parser.ParseExpr(c.q)
		require.NoError(t, err)
		want := expr.String()
		got, res := Rewrite(expr, nil)
		assert.Same(t, expr, got, c.q)
		assert.Equal(t, want, got.String(), c.q)
		assert.Equal(t, Result{Off: true}, res, c.q)
	}
	for _, explicit := range []string{`sum by (bk_salt) (a)`, `a / on (bk_salt) b`} {
		expr, err := parser.ParseExpr(explicit)
		require.NoError(t, err)
		_, res := Rewrite(expr, nil)
		assert.False(t, res.Explicit, "nothing is reported as explicit while off: %s", explicit)
	}

	m := map[string]string{"pod": "p1", Salt: "7", "namespace": "n"}
	for _, keep := range []bool{false, true} {
		ls, stripped := Labels(m, keep)
		assert.False(t, stripped)
		assert.Equal(t, labels.FromMap(m), labels.New(ls...))
	}

	names := []string{"__name__", Salt, "namespace"}
	assert.Equal(t, []string{"__name__", Salt, "namespace"}, WithoutSalt(names))
	assert.False(t, Hidden(Salt, false))
	assert.Equal(t, "disabled", CapabilityState())
}

func TestSwitchOnHidesTheLabel(t *testing.T) {
	assert.True(t, Hidden(Salt, false))
	assert.False(t, Hidden(Salt, true), "named by the request")
	assert.False(t, Hidden("pod", false))
	assert.Equal(t, "enabled", CapabilityState())
}

// The switch is off unless the configuration turns it on.
func TestSwitchFollowsTheConfiguration(t *testing.T) {
	old := viper.Get(EnabledConfigPath)
	t.Cleanup(func() {
		viper.Set(EnabledConfigPath, old)
		SetEnabled(true)
	})
	setDefaultConfig()
	viper.Set(EnabledConfigPath, nil)
	LoadConfig()
	assert.False(t, Enabled(), "default")

	viper.Set(EnabledConfigPath, true)
	LoadConfig()
	assert.True(t, Enabled())

	viper.Set(EnabledConfigPath, "false")
	LoadConfig()
	assert.False(t, Enabled())
}
