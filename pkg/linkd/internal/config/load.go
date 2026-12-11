// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
	"linkd/internal/logging"
)

const (
	envLogLevel  = "LINKD_LOG_LEVEL"
	envLogFormat = "LINKD_LOG_FORMAT"
)

type fileConfig struct {
	Plugins      PluginsConfig           `yaml:"plugins,omitempty"`
	Blueking     BluekingConfig          `yaml:"blueking"`
	Resources    ResourcesConfig         `yaml:"resources,omitempty"`
	Dispatch     DispatchConfig          `yaml:"dispatch"`
	Worker       WorkerConfig            `yaml:"worker"`
	Logging      logging.Config          `yaml:"logging"`
	Storage      *StorageConfig          `yaml:"storage"`
	Lifecycle    *LifecycleConfig        `yaml:"lifecycle"`
	ControlPlane *fileControlPlaneConfig `yaml:"control_plane"`
	Telemetry    *TelemetryConfig        `yaml:"telemetry"`
	Cleaner      CleanerRuntimeConfig    `yaml:"cleaner"`
	Severity     SeverityConfig          `yaml:"severity"`
	Handle       *HandleConfig           `yaml:"handle"`
	EventSources []fileEventSource       `yaml:"event_sources"`
}

type fileControlPlaneConfig struct {
	Close         *CloseControlConfig              `yaml:"close"`
	Merge         *MergeControlConfig              `yaml:"merge"`
	Convergence   *ConvergenceControlConfig        `yaml:"convergence"`
	ActiveIndex   *ActiveIndexConfig               `yaml:"active_index"`
	DynamicConfig *DynamicConfigConfig             `yaml:"dynamic_config"`
	Elasticsearch *ElasticsearchControlPlaneConfig `yaml:"elasticsearch"`
	RedisStream   *RedisStreamManagerConfig        `yaml:"redis_stream"`
}

type fileEventSource struct {
	ActiveAlertLimits *ActiveAlertLimits `yaml:"active_alert_limits"`
	Scheduling        SourceScheduling   `yaml:"scheduling"`
	EventSourceID     string             `yaml:"event_source_id"`
	RelatedTenantID   string             `yaml:"related_tenant_id"`
	Enabled           *bool              `yaml:"enabled"`
	Cleaner           *CleanerConfig     `yaml:"cleaner"`
	FingerprintMode   string             `yaml:"fingerprint_mode"`
	FingerprintField  string             `yaml:"fingerprint_field"`
	FingerprintFields []string           `yaml:"fingerprint_fields"`
	SeverityMapping   map[string]string  `yaml:"severity_mapping"`
	DefaultSeverity   string             `yaml:"default_severity"`
	Hooks             []HookConfig       `yaml:"hooks"`
	Enrich            EnrichConfig       `yaml:"enrich"`
	Storage           *fileStorageConfig `yaml:"storage"`
}

type fileStorageConfig struct {
	Type  string              `yaml:"type"`
	Kafka *KafkaStorageConfig `yaml:"kafka"`
}

// Load 从 path 严格加载单个 YAML 文档，依次应用环境变量和显式命令行覆盖。
func Load(path string, overrides Overrides) (Config, error) {
	return load(path, overrides, os.LookupEnv)
}

// LoadWithSeverity 用控制面当前等级校验显式来源导入，不要求在导入文件中复制动态等级表。
func LoadWithSeverity(path string, overrides Overrides, severity SeverityConfig) (Config, error) {
	return load(path, overrides, os.LookupEnv, severity)
}

// MarshalRedacted 将可安全展示的最终配置编码为 YAML。
func MarshalRedacted(cfg Config) ([]byte, error) {
	data, err := yaml.Marshal(cfg.Redacted())
	if err != nil {
		return nil, fmt.Errorf("marshal redacted config: %w", err)
	}
	return data, nil
}

func load(path string, overrides Overrides, lookupEnv func(string) (string, bool), severity ...SeverityConfig) (Config, error) {
	data, err := readFile(path)
	if err != nil {
		return Config{}, err
	}

	defaults := Default()
	decoded := fileConfig{Logging: defaults.Logging, Cleaner: defaults.Cleaner, Severity: defaults.Severity}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&decoded); err != nil {
		return Config{}, fmt.Errorf("decode config %q: %w", path, err)
	}
	if len(severity) > 0 {
		decoded.Severity = severity[0].WithDefaults()
	}
	var extra yaml.Node
	err = decoder.Decode(&extra)
	switch {
	case errors.Is(err, io.EOF):
	case err == nil:
		return Config{}, fmt.Errorf("decode config %q: multiple YAML documents are not supported", path)
	default:
		return Config{}, fmt.Errorf("decode config %q: %w", path, err)
	}

	eventSources, err := decodeEventSources(decoded.EventSources)
	if err != nil {
		return Config{}, fmt.Errorf("validate config %q: %w", path, err)
	}
	var lifecycle *LifecycleConfig
	if decoded.Lifecycle != nil {
		normalized := decoded.Lifecycle.WithDefaults()
		lifecycle = &normalized
	}

	var storage *StorageConfig
	if decoded.Storage != nil {
		normalized := decoded.Storage.WithDefaults()
		storage = &normalized
	}
	var controlPlane *ControlPlaneConfig
	if decoded.ControlPlane != nil {
		cp := ControlPlaneConfig{
			Close:         decoded.ControlPlane.Close,
			Merge:         decoded.ControlPlane.Merge,
			ActiveIndex:   decoded.ControlPlane.ActiveIndex,
			DynamicConfig: decoded.ControlPlane.DynamicConfig,
			Elasticsearch: decoded.ControlPlane.Elasticsearch,
			RedisStream:   decoded.ControlPlane.RedisStream,
		}
		if decoded.ControlPlane.Convergence != nil {
			// 显式声明 convergence: {} 时补齐默认值，保留配置存在语义。
			cp.Convergence = decoded.ControlPlane.Convergence.WithDefaults()
		}
		normalized := cp.WithDefaults()
		controlPlane = &normalized
	}
	var handleCfg HandleConfig
	if decoded.Handle != nil {
		handleCfg = decoded.Handle.WithDefaults()
	}
	cfg := Config{
		Plugins:   decoded.Plugins,
		Blueking:  decoded.Blueking,
		Resources: decoded.Resources.Clone(),
		Dispatch:  decoded.Dispatch, Worker: decoded.Worker,
		Logging:      decoded.Logging,
		Storage:      storage,
		Lifecycle:    lifecycle,
		ControlPlane: controlPlane,
		Telemetry:    decoded.Telemetry,
		Cleaner:      decoded.Cleaner.WithDefaults(),
		Severity:     decoded.Severity.WithDefaults(),
		Handle:       handleCfg,
		EventSources: eventSources,
	}
	if settings := cfg.RedisStreamSettings(); settings != nil {
		if cfg.ControlPlane == nil {
			cfg.ControlPlane = &ControlPlaneConfig{}
		}
		cfg.ControlPlane.RedisStream = settings
	}
	if value, ok := lookupEnv("LINKD_JWT_SECRET_KEY"); ok {
		cfg.Dispatch.JWT.SecretKey = value
	}
	if value, ok := lookupEnv("LINKD_JWT_USERNAME"); ok {
		cfg.Dispatch.JWT.Username = value
	}
	cfg.Dispatch.JWT.Username = cfg.Dispatch.WithDefaults().JWT.Username
	if value, ok := lookupEnv("LINKD_WORKER_TOKEN"); ok {
		cfg.Dispatch.WorkerToken = value
	}
	if value, ok := lookupEnv("LINKD_CONTROL_PLANE_URL"); ok {
		cfg.Dispatch.URL = value
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return Config{}, fmt.Errorf("resolve config path %q: %w", path, err)
	}
	if err := cfg.resolveKafkaTLSPaths(filepath.Dir(absPath)); err != nil {
		return Config{}, fmt.Errorf("validate config %q: %w", path, err)
	}
	applyEnvironment(&cfg, lookupEnv)
	if err := applyWorkerLabels(&cfg, lookupEnv); err != nil {
		return Config{}, err
	}
	applyOverrides(&cfg, overrides)

	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("validate config %q: %w", path, err)
	}
	return cfg, nil
}

func decodeEventSources(decoded []fileEventSource) ([]EventSource, error) {
	if decoded == nil {
		return []EventSource{}, nil
	}

	sources := make([]EventSource, len(decoded))
	for index, source := range decoded {
		if source.Enabled == nil {
			return nil, fmt.Errorf("event_sources[%d].enabled is required", index)
		}
		if source.Storage == nil {
			return nil, fmt.Errorf("event_sources[%d].storage is required", index)
		}
		if source.Storage.Type != StorageTypeInternalMerge && source.Storage.Kafka == nil {
			return nil, fmt.Errorf("event_sources[%d].storage.kafka is required", index)
		}

		cleaner := CleanerConfig{}
		if source.Cleaner != nil {
			cleaner = *source.Cleaner
		}
		kafka := KafkaStorageConfig{}
		if source.Storage.Kafka != nil {
			kafka = *source.Storage.Kafka
		}
		sources[index] = EventSource{
			Hooks:             source.Hooks,
			ActiveAlertLimits: source.ActiveAlertLimits,
			EventSourceID:     source.EventSourceID,
			Scheduling:        source.Scheduling,
			RelatedTenantID:   source.RelatedTenantID,
			Enabled:           *source.Enabled,
			Cleaner:           cleaner,
			FingerprintMode:   source.FingerprintMode,
			FingerprintField:  source.FingerprintField,
			FingerprintFields: append([]string(nil), source.FingerprintFields...),
			SeverityMapping:   source.SeverityMapping,
			DefaultSeverity:   source.DefaultSeverity,
			Enrich:            source.Enrich.clone(),
			Storage: EventSourceStorageConfig{
				Type:  source.Storage.Type,
				Kafka: kafka,
			},
		}.WithDefaults()
	}
	return sources, nil
}

func readFile(path string) ([]byte, error) {
	// 配置路径来自受信任的进程启动参数，读取该明确路径正是此函数的职责。
	//nolint:gosec // G304: Linkd 必须支持用户通过 --config 选择配置文件。
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config %q: %w", path, err)
	}
	defer func() {
		_ = file.Close()
	}()

	data, err := io.ReadAll(io.LimitReader(file, MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	if len(data) > MaxFileSize {
		return nil, fmt.Errorf("read config %q: file exceeds %d bytes", path, MaxFileSize)
	}
	return data, nil
}

func applyEnvironment(cfg *Config, lookupEnv func(string) (string, bool)) {
	if value, exists := lookupEnv(envLogLevel); exists {
		cfg.Logging.Level = value
	}
	if value, exists := lookupEnv(envLogFormat); exists {
		cfg.Logging.Format = value
	}
}

func applyOverrides(cfg *Config, overrides Overrides) {
	if overrides.LogLevel != nil {
		cfg.Logging.Level = *overrides.LogLevel
	}
	if overrides.LogFormat != nil {
		cfg.Logging.Format = *overrides.LogFormat
	}
}
