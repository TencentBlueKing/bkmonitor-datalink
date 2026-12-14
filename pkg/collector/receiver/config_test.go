// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package receiver

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/collector/confengine"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/collector/define"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/collector/internal/throttle"
)

func TestLoadConfig(t *testing.T) {
	content := `
apm:
  patterns:
    - "../example/fixtures/subconfig.yml"
`
	config, err := confengine.LoadConfigContent(content)
	assert.NoError(t, err)

	subConfigs := LoadConfigFrom(config)

	subConfig, ok := subConfigs["token1"]
	assert.True(t, ok)
	assert.Equal(t, SkywalkingConfig{
		Sn: "my-test-sn",
		Rules: []SkywalkingRule{
			{
				Type:    "Http",
				Enabled: true,
				Target:  "cookie",
				Field:   "language",
			},
			{
				Type:    "Http",
				Enabled: true,
				Target:  "header",
				Field:   "Accept",
			},
			{
				Type:    "Http",
				Enabled: true,
				Target:  "query_parameter",
				Field:   "from",
			},
		},
	}, subConfig)
}

func TestOTPHistogramBucketsReload(t *testing.T) {
	defer globalAppConfigs.Store(globalAppConfigs.Load())
	path := filepath.Join(t.TempDir(), "app.yml")
	conf := confengine.MustLoadConfigContent("apm:\n  patterns: [" + path + "]")
	r := &Receiver{}
	reload := func(buckets string) {
		content := `type: subconfig
token: demo
skywalking_agent: {sn: demo-sn}
otp_histogram_buckets: ` + buckets
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		r.Reload(conf)
	}

	reload(`[{"monitor_name":"jobs","metric_name":"delay","buckets":[0.25,1,3]}]`)
	lookup := OTPHistogramBuckets("demo")
	require.NotNil(t, lookup)
	assert.Equal(t, []float64{0.25, 1, 3, math.Inf(1)}, lookup("jobs", "delay"))
	assert.Nil(t, lookup("other", "delay"))
	assert.Nil(t, lookup("jobs", "other"))
	assert.Nil(t, OTPHistogramBuckets("other"))

	reload(`[{"monitor_name":"jobs","metric_name":"delay","buckets":[2]}]`)
	updated := OTPHistogramBuckets("demo")
	require.NotNil(t, updated)
	assert.Equal(t, []float64{2, math.Inf(1)}, updated("jobs", "delay"))
	assert.Equal(t, []float64{0.25, 1, 3, math.Inf(1)}, lookup("jobs", "delay"))
	for _, rules := range []string{"[]", "invalid"} {
		reload(rules)
		assert.Nil(t, OTPHistogramBuckets("demo"))
		assert.Equal(t, "demo-sn", SkywalkingConfigFetcher{}.Fetch("demo").Sn)
	}
}

func TestInvalidHistogramRules(t *testing.T) {
	for _, bounds := range [][]float64{nil, {0}, {-1}, {2, 1}, {1, 1}, {math.NaN()}, {math.Inf(1)}} {
		assert.Nil(t, compileHistogramRules([]histogramRule{{Monitor: "jobs", Metric: "delay", Buckets: bounds}}))
	}
	rule := histogramRule{Monitor: "jobs", Metric: "delay", Buckets: []float64{1}}
	assert.Nil(t, compileHistogramRules([]histogramRule{rule, rule}))
}

func TestLoadThrottleConfig(t *testing.T) {
	content := `
receiver:
  throttle:
    enabled: true
    sample_interval: 250ms
    signal:
      cpu_slow_beta: 0.95
      cpu_fast_beta: 0.7
      fallback_cores: 1.5
    thresholds:
      cpu:
        enabled: true
        enter: 0.8
        exit: 0.7
        hard: 0.9
        breach_n: 2
      mem:
        enabled: false
        enter: 0.85
        exit: 0.78
        hard: 0.92
        breach_n: 4
    rules:
      default: {drop_min: 0.1, drop_max: 0.8}
      metrics: {enabled: false}
`
	config, err := confengine.LoadConfigContent(content)
	assert.NoError(t, err)

	var receiverConfig Config
	assert.NoError(t, config.UnpackChild("receiver", &receiverConfig))
	assert.True(t, receiverConfig.Throttle.Enabled)
	assert.Equal(t, 250*time.Millisecond, receiverConfig.Throttle.SampleInterval)
	assert.Equal(t, 0.95, receiverConfig.Throttle.Signal.CPUSlowBeta)
	assert.Equal(t, 1.5, receiverConfig.Throttle.Signal.FallbackCores)
	assert.NotNil(t, receiverConfig.Throttle.Thresholds.CPU.Enabled)
	assert.True(t, *receiverConfig.Throttle.Thresholds.CPU.Enabled)
	assert.Equal(t, 0.8, receiverConfig.Throttle.Thresholds.CPU.Enter)
	assert.Equal(t, 2, receiverConfig.Throttle.Thresholds.CPU.BreachN)
	assert.NotNil(t, receiverConfig.Throttle.Thresholds.Mem.Enabled)
	assert.False(t, *receiverConfig.Throttle.Thresholds.Mem.Enabled)
	assert.Equal(t, 0.85, receiverConfig.Throttle.Thresholds.Mem.Enter)
	assert.Equal(t, 0.78, receiverConfig.Throttle.Thresholds.Mem.Exit)
	assert.Equal(t, 4, receiverConfig.Throttle.Thresholds.Mem.BreachN)
	assert.NotNil(t, receiverConfig.Throttle.Rules[define.RecordMetrics.S()].Enabled)
	assert.False(t, *receiverConfig.Throttle.Rules[define.RecordMetrics.S()].Enabled)
	assert.NotNil(t, receiverConfig.Throttle.Rules["default"].DropMin)
	assert.Equal(t, 0.1, *receiverConfig.Throttle.Rules["default"].DropMin)
}

func TestNewWithThrottleDisabledKeepsMiddlewareAndClearsGlobalThrottle(t *testing.T) {
	throttle.Stop()
	defer throttle.Stop()
	assert.NoError(t, throttle.Init(throttle.Config{Enabled: true}))
	enabledManager := throttle.GlobalManager()

	content := `
receiver:
  http_server:
    middlewares:
      - "logging"
      - "throttle"
      - "maxconns;maxConnectionsRatio=2"
  admin_server:
    middlewares:
      - "throttle"
  grpc_server:
    middlewares:
      - "throttle"
      - "maxbytes;maxRequestBytes=1024"
  throttle:
    enabled: false
`
	config, err := confengine.LoadConfigContent(content)
	assert.NoError(t, err)

	r, err := New(config)
	assert.NoError(t, err)

	assert.Equal(t, []string{"logging", "throttle", "maxconns;maxConnectionsRatio=2"}, r.config.RecvServer.Middlewares)
	assert.Equal(t, []string{"throttle"}, r.config.AdminServer.Middlewares)
	assert.Equal(t, []string{"throttle", "maxbytes;maxRequestBytes=1024"}, r.config.GrpcServer.Middlewares)
	assert.NotSame(t, enabledManager, throttle.GlobalManager())
}
