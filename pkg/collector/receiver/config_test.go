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
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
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

func TestResolveScope(t *testing.T) {
	defer globalAppConfigs.Store(globalAppConfigs.Load())
	path := filepath.Join(t.TempDir(), "app.yml")
	conf := confengine.MustLoadConfigContent("apm:\n  patterns: [" + path + "]")
	r := &Receiver{}
	reload := func(service string) {
		content := `type: subconfig
token: demo
skywalking_agent: {sn: demo-sn}
default:
  sdk_remote_config:
    rpc:
      histogram_buckets:
        - {scope_name: jobs, metric_name: delay, buckets: [0.25, 1, 3]}
        - {scope_name: default, metric_name: rpc_server_handled_seconds, buckets: [1, 2]}
        - {scope_name: other, metric_name: delay, buckets: [1]}
service:
  - id: worker
    ` + service
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		r.Reload(conf)
	}
	const field = "sdk_remote_config: {rpc: {histogram_buckets: "
	const rpc = "rpc_server_handled_seconds"
	reload(field + "[{scope_name: jobs, metric_name: delay, buckets: [2]}]}}")
	old := Resolve("demo", "worker")
	custom := []float64{2, math.Inf(1)}
	defaults := []float64{0.25, 1, 3, math.Inf(1)}
	assert.Equal(t, custom, old.HistogramBuckets("jobs", "delay"))
	assert.Equal(t, []float64{1, math.Inf(1)}, old.HistogramBuckets("other", "delay"))
	assert.Nil(t, old.HistogramBuckets("", rpc))
	assert.Equal(t, []float64{1, 2, math.Inf(1)}, old.HistogramBuckets("default", rpc))
	assert.Equal(t, defaults, Resolve("demo", "other").HistogramBuckets("jobs", "delay"))
	assert.Nil(t, Resolve("other", "worker").HistogramBuckets("jobs", "delay"))
	for _, bad := range []string{
		"invalid",
		"[{metric_name: rpc_client_handled_seconds, buckets: [1]}]",
		"[{monitor_name: jobs, metric_name: delay, buckets: [1]}]",
		"[{scope_name: jobs, buckets: [1]}]",
		"[{scope_name: jobs, metric_name: delay, buckets: [3, 2]}]",
	} {
		reload(field + bad + "}}")
		assert.Equal(t, custom, Resolve("demo", "worker").HistogramBuckets("jobs", "delay"))
	}
	reload(field + "[]}}")
	assert.Nil(t, Resolve("demo", "worker").HistogramBuckets("default", rpc))
	assert.Nil(t, Resolve("demo", "worker").HistogramBuckets("jobs", "delay"))
	reload("processor: []")
	assert.Equal(t, defaults, Resolve("demo", "worker").HistogramBuckets("jobs", "delay"))
	assert.Equal(t, custom, old.HistogramBuckets("jobs", "delay"))
	assert.Equal(t, "demo-sn", SkywalkingConfigFetcher{}.Fetch("demo").Sn)
}

func TestInvalidHistogramRules(t *testing.T) {
	for _, bounds := range [][]float64{nil, {0}, {-1}, {2, 1}, {1, 1}, {math.NaN()}, {math.Inf(1)}} {
		assert.Nil(t, compileHistogramRules([]histogramRule{{Scope: "jobs", Metric: "delay", Buckets: bounds}}))
	}
	rule := histogramRule{Scope: "jobs", Metric: "delay", Buckets: []float64{1}}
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

// 同一次 Resolve 得到的两个指标必须来自同一版，删除文件后不保留旧索引。
func TestSnapshotReload(t *testing.T) {
	defer globalAppConfigs.Store(globalAppConfigs.Load())
	dir := t.TempDir()
	conf := confengine.MustLoadConfigContent("apm:\n  patterns: [" + dir + "/*.yml]")
	r := &Receiver{}
	write := func(token string, bound int) {
		content := fmt.Sprintf(`type: subconfig
token: %s
default:
  sdk_remote_config:
    rpc:
      histogram_buckets:
        - {scope_name: default, metric_name: rpc_server_handled_seconds, buckets: [%d]}
service:
  - id: worker
    sdk_remote_config:
      rpc:
        histogram_buckets:
          - {scope_name: jobs, metric_name: delay, buckets: [%d]}
`, token, bound, bound)
		require.NoError(t, os.WriteFile(filepath.Join(dir, token+".yml"), []byte(content), 0o600))
	}
	write("alpha", 1)
	write("beta", 3)
	r.Reload(conf)
	var readers sync.WaitGroup
	done := make(chan struct{})
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-done:
					return
				default:
					cfg := Resolve("alpha", "worker")
					a, b := cfg.HistogramBuckets("default", "rpc_server_handled_seconds"), cfg.HistogramBuckets("jobs", "delay")
					if len(a) != 2 || len(b) != 2 || a[0] != b[0] || (a[0] != 1 && a[0] != 2) {
						t.Errorf("mixed snapshots: %v, %v", a, b)
						return
					}
				}
			}
		}()
	}
	for i := 0; i < 12; i++ {
		write("alpha", 1+i%2)
		r.Reload(conf)
	}
	close(done)
	readers.Wait()
	assert.Equal(t, []float64{3, math.Inf(1)}, Resolve("beta", "worker").HistogramBuckets("jobs", "delay"))
	write("alpha", 0)
	write("beta", 4)
	r.Reload(conf)
	assert.Equal(t, []float64{2, math.Inf(1)}, Resolve("alpha", "worker").HistogramBuckets("jobs", "delay"))
	assert.Equal(t, []float64{4, math.Inf(1)}, Resolve("beta", "worker").HistogramBuckets("jobs", "delay"))
	require.NoError(t, os.Remove(filepath.Join(dir, "alpha.yml")))
	r.Reload(conf)
	assert.Nil(t, Resolve("alpha", "worker").HistogramBuckets("jobs", "delay"))
}
