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
	"errors"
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
	remote     map[string]remoteConfig
}

type histogramKey struct{ monitor, metric string }

type histogramIndex map[histogramKey][]float64

type remoteConfig struct {
	defaults histogramIndex
	services map[string]histogramIndex
}

// SDKConfig 是单次请求持有的只读快照，服务级规则按指标覆盖应用规则。
type SDKConfig struct {
	defaults, overrides histogramIndex
}

// HistogramBuckets 返回含 +Inf 的只读边界。内置指标的 monitor 为空。
func (cfg SDKConfig) HistogramBuckets(monitor, metric string) []float64 {
	key := histogramKey{monitor, metric}
	if bounds := cfg.overrides[key]; bounds != nil {
		return bounds
	}
	return cfg.defaults[key]
}

type remoteScope struct {
	ID  string `config:"id"`
	SDK struct {
		RPC struct {
			Rules []histogramRule `config:"histogram_buckets"`
		} `config:"rpc"`
	} `config:"sdk_remote_config"`
}

func compileRemoteConfig(conf *confengine.Config) (remoteConfig, error) {
	var input struct {
		Default  remoteScope   `config:"default"`
		Services []remoteScope `config:"service"`
	}
	if err := conf.Unpack(&input); err != nil {
		return remoteConfig{}, err
	}
	var cfg remoteConfig
	if rules := input.Default.SDK.RPC.Rules; rules != nil {
		cfg.defaults = compileHistogramRules(rules)
		if cfg.defaults == nil {
			return remoteConfig{}, errors.New("invalid application histogram rules")
		}
	}
	for _, service := range input.Services {
		rules := service.SDK.RPC.Rules
		if rules == nil {
			continue
		}
		if cfg.services == nil {
			cfg.services = make(map[string]histogramIndex)
		}
		if strings.TrimSpace(service.ID) == "" || cfg.services[service.ID] != nil {
			return remoteConfig{}, errors.New("missing or duplicate service id")
		}
		index := compileHistogramRules(rules)
		if index == nil {
			return remoteConfig{}, errors.New("invalid service histogram rules")
		}
		cfg.services[service.ID] = index
	}
	return cfg, nil
}

// 空索引表示显式清空；nil 表示非法规则。
func compileHistogramRules(rules []histogramRule) histogramIndex {
	if len(rules) > 50 {
		return nil
	}
	index := make(histogramIndex, len(rules))
	for _, rule := range rules {
		key := histogramKey{strings.TrimSpace(rule.Monitor), strings.TrimSpace(rule.Metric)}
		if key.metric == "" || index[key] != nil {
			return nil
		}
		if key.monitor == "" && (rule.Monitor != "" || (key.metric != "rpc_client_handled_seconds" && key.metric != "rpc_server_handled_seconds")) {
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
	return index
}

// LoadConfigFrom 保留原有 Skywalking 配置读取接口。
func LoadConfigFrom(conf *confengine.Config) map[string]SkywalkingConfig {
	return loadApplicationConfigs(conf, nil).skywalking
}

func loadApplicationConfigs(conf *confengine.Config, previous *applicationConfigs) *applicationConfigs {
	var apmConf define.ApmConfig
	apps := &applicationConfigs{
		skywalking: make(map[string]SkywalkingConfig),
		remote:     make(map[string]remoteConfig),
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

		// 单个应用校验失败时保留它的上一版，其他应用和 SkyWalking 独立更新。
		cfg, err := compileRemoteConfig(subConf)
		if err != nil {
			logger.Warn("invalid SDK remote config, retaining previous application snapshot")
			if previous != nil {
				cfg = previous.remote[input.Token]
			}
		}
		apps.remote[input.Token] = cfg

		var swConfig SkywalkingConfig
		err = mapstructure.Decode(input.SkywalkingConf, &swConfig)
		if err != nil {
			continue
		}
		apps.skywalking[input.Token] = swConfig
	}
	return apps
}
