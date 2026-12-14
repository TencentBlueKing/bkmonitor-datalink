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
	"strings"

	"github.com/elastic/beats/libbeat/common/transport/tlscommon"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/collector/confengine"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/collector/define"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/collector/internal/mapstructure"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/collector/internal/throttle"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

type Config struct {
	RecvServer  HttpServerConfig `config:"http_server"`
	AdminServer HttpServerConfig `config:"admin_server"`
	GrpcServer  GrpcServerConfig `config:"grpc_server"`
	TarsServer  TarsServerConfig `config:"tars_server"`
	// 自适应限流配置块，随 receiver 块一起被 UnpackChild 解出（中间件列表里只放占位项）。
	Throttle throttle.Config `config:"throttle"`
}

type HttpServerConfig struct {
	Enabled     bool                    `config:"enabled"`
	Endpoint    string                  `config:"endpoint"`
	Middlewares []string                `config:"middlewares"`
	TLS         *tlscommon.ServerConfig `config:"ssl"`
}

type GrpcServerConfig struct {
	Enabled     bool     `config:"enabled"`
	Endpoint    string   `config:"endpoint"`
	Middlewares []string `config:"middlewares"`
	Transport   string   `config:"transport"`
}

type TarsServerConfig struct {
	Enabled   bool   `config:"enabled"`
	Endpoint  string `config:"endpoint"`
	Transport string `config:"transport"`
}

type SkywalkingConfig struct {
	Sn    string           `mapstructure:"sn"`
	Rules []SkywalkingRule `mapstructure:"rules"`
}

type SkywalkingRule struct {
	Type    string `mapstructure:"type"`
	Enabled bool   `mapstructure:"enabled"`
	Target  string `mapstructure:"target"`
	Field   string `mapstructure:"field"`
}

type histogramRule struct {
	Monitor string    `config:"monitor_name"`
	Metric  string    `config:"metric_name"`
	Buckets []float64 `config:"buckets"`
}

type applicationConfigs struct {
	skywalking map[string]SkywalkingConfig
	histograms map[string]func(monitor, metric string) []float64
}

// 加载时一次性校验和补齐 +Inf，接收请求时只读，不对共享切片排序。
func compileHistogramRules(rules []histogramRule) func(monitor, metric string) []float64 {
	if len(rules) == 0 || len(rules) > 50 {
		return nil
	}
	type histogramKey struct{ monitor, metric string }
	index := make(map[histogramKey][]float64, len(rules))
	for _, rule := range rules {
		key := histogramKey{strings.TrimSpace(rule.Monitor), strings.TrimSpace(rule.Metric)}
		if key.monitor == "" || key.metric == "" || index[key] != nil {
			return nil
		}
		if len(rule.Buckets) == 0 || len(rule.Buckets) > 50 {
			return nil
		}
		var prev float64
		for _, bound := range rule.Buckets {
			if bound <= prev || math.IsNaN(bound) || math.IsInf(bound, 1) {
				return nil
			}
			prev = bound
		}
		index[key] = append(rule.Buckets, math.Inf(1))
	}
	return func(monitor, metric string) []float64 {
		return index[histogramKey{monitor, metric}]
	}
}

// LoadConfigFrom 保留原有 Skywalking 配置读取接口。
func LoadConfigFrom(conf *confengine.Config) map[string]SkywalkingConfig {
	return loadApplicationConfigs(conf).skywalking
}

func loadApplicationConfigs(conf *confengine.Config) *applicationConfigs {
	var apmConf define.ApmConfig
	apps := &applicationConfigs{
		skywalking: make(map[string]SkywalkingConfig),
		histograms: make(map[string]func(string, string) []float64),
	}
	if err := conf.UnpackChild(define.ConfigFieldApmConfig, &apmConf); err != nil {
		return apps
	}

	type subConfig struct {
		Type           string         `config:"type"`
		Token          string         `config:"token"`
		SkywalkingConf map[string]any `config:"skywalking_agent"`
	}

	for _, subConf := range confengine.LoadConfigPatterns(apmConf.Patterns) {
		var input subConfig
		if err := subConf.Unpack(&input); err != nil {
			continue
		}
		if input.Type != define.ConfigTypeSubConfig || input.Token == "" {
			continue
		}

		// 独立解码，单个应用的分桶错误不能影响其他接收器。
		if subConf.RawConfig().HasField("otp_histogram_buckets") {
			var rules []histogramRule
			if err := subConf.UnpackChild("otp_histogram_buckets", &rules); err != nil {
				logger.Warn("failed to decode OTP histogram rules")
			} else if lookup := compileHistogramRules(rules); lookup != nil {
				apps.histograms[input.Token] = lookup
			} else if len(rules) > 0 {
				logger.Warn("invalid OTP histogram rules, using default buckets")
			}
		}

		var swConfig SkywalkingConfig
		err := mapstructure.Decode(input.SkywalkingConf, &swConfig)
		if err != nil {
			continue
		}
		apps.skywalking[input.Token] = swConfig
	}
	return apps
}
