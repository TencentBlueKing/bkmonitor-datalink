// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package metricmetadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	consulStore "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/consul"
)

const (
	// ConsulKafkaConfigKey is the fixed path below store.consul.pathPrefix.
	ConsulKafkaConfigKey = "metricmetadata/kafka"

	kafkaOffsetNewest = "newest"
	kafkaOffsetOldest = "oldest"
)

// ErrConsulConfigNotFound indicates that the fixed Consul key has no value.
var ErrConsulConfigNotFound = errors.New("metric metadata Consul Kafka config not found")

// Options controls metric metadata consumption, batching, limits and timeouts.
type Options struct {
	Enabled                 bool
	ConsumerGroup           string
	BatchSize               int
	BatchBytes              int
	BatchWait               time.Duration
	MaxReportScopesPerGroup int
	MaxReportValuesPerGroup int
	MaxCachedGroups         int
	CacheTTL                time.Duration

	QueueSize            int
	ConsulKey            string
	DBTimeout            time.Duration
	RetryInterval        time.Duration
	DrainTimeout         time.Duration
	RouteRefreshInterval time.Duration
	TouchInterval        time.Duration
	ExpireAfter          time.Duration
	KafkaOffsetReset     string
}

// DefaultOptions returns defaults aligned with PLAN.md.
func DefaultOptions() Options {
	return Options{
		Enabled:                 true,
		ConsumerGroup:           "bkmonitor_metric_meta",
		BatchSize:               30000,
		BatchBytes:              16 << 20,
		BatchWait:               30 * time.Second,
		MaxReportScopesPerGroup: 2000,
		MaxReportValuesPerGroup: 60000,
		MaxCachedGroups:         512,
		CacheTTL:                30 * time.Minute,
		QueueSize:               128,
		ConsulKey:               ConsulKafkaConfigKey,
		DBTimeout:               20 * time.Second,
		RetryInterval:           5 * time.Second,
		DrainTimeout:            25 * time.Second,
		RouteRefreshInterval:    5 * time.Minute,
		TouchInterval:           24 * time.Hour,
		ExpireAfter:             30 * 24 * time.Hour,
		KafkaOffsetReset:        kafkaOffsetNewest,
	}
}

func optionsFromConfig() Options {
	o := DefaultOptions()
	o.Enabled = config.MetadataMetricMetaEnabled
	if config.MetadataMetricMetaConsumerGroup != "" {
		o.ConsumerGroup = config.MetadataMetricMetaConsumerGroup
	}
	o.BatchSize = config.MetadataMetricMetaBatchSize
	o.BatchBytes = config.MetadataMetricMetaBatchMaxBytes
	o.BatchWait = config.MetadataMetricMetaBatchWait
	o.MaxReportScopesPerGroup = config.MetadataMetricMetaMaxReportScopesPerGroup
	o.MaxReportValuesPerGroup = config.MetadataMetricMetaMaxReportValuesPerGroup
	o.MaxCachedGroups = config.MetadataMetricMetaMaxCachedGroups
	o.CacheTTL = config.MetadataMetricMetaCacheTTL
	o.QueueSize = config.MetadataMetricMetaQueueMaxMessages
	if key := strings.TrimSpace(config.MetadataMetricMetaConsulKey); key != "" {
		o.ConsulKey = key
	}
	o.DBTimeout = config.MetadataMetricMetaDatabaseTimeout
	o.RetryInterval = config.MetadataMetricMetaRetryInterval
	o.DrainTimeout = config.MetadataMetricMetaDrainTimeout
	o.RouteRefreshInterval = config.MetadataMetricMetaRouteRefreshInterval
	o.TouchInterval = config.MetadataMetricMetaTouchInterval
	if config.MetadataMetricMetaKafkaOffsetReset != "" {
		o.KafkaOffsetReset = config.MetadataMetricMetaKafkaOffsetReset
	}
	if config.GlobalTimeSeriesMetricExpiredSeconds > 0 {
		o.ExpireAfter = time.Duration(config.GlobalTimeSeriesMetricExpiredSeconds) * time.Second
	}
	return o
}

func (o Options) Validate() error {
	switch {
	case strings.TrimSpace(o.ConsumerGroup) == "":
		return fmt.Errorf("metric metadata consumerGroup must not be empty")
	case o.BatchSize <= 0:
		return fmt.Errorf("metric metadata batchSize must be positive, got %d", o.BatchSize)
	case o.BatchBytes <= 0:
		return fmt.Errorf("metric metadata batchMaxBytes must be positive, got %d", o.BatchBytes)
	case o.BatchWait <= 0:
		return fmt.Errorf("metric metadata batchWait must be positive, got %s", o.BatchWait)
	case o.QueueSize <= 0:
		return fmt.Errorf("metric metadata queueMaxMessages must be positive, got %d", o.QueueSize)
	case o.MaxReportScopesPerGroup < 0:
		return fmt.Errorf("metric metadata maxReportScopesPerGroup must be non-negative, got %d", o.MaxReportScopesPerGroup)
	case o.MaxReportValuesPerGroup < 0:
		return fmt.Errorf("metric metadata maxReportValuesPerGroup must be non-negative, got %d", o.MaxReportValuesPerGroup)
	case o.MaxCachedGroups < 0:
		return fmt.Errorf("metric metadata maxCachedGroups must be non-negative, got %d", o.MaxCachedGroups)
	case o.CacheTTL < 0:
		return fmt.Errorf("metric metadata cacheTTL must be non-negative, got %s", o.CacheTTL)
	case o.DBTimeout <= 0:
		return fmt.Errorf("metric metadata databaseTimeout must be positive, got %s", o.DBTimeout)
	case o.RetryInterval <= 0:
		return fmt.Errorf("metric metadata retryInterval must be positive, got %s", o.RetryInterval)
	case o.DrainTimeout <= o.DBTimeout:
		return fmt.Errorf("metric metadata drainTimeout (%s) must be greater than databaseTimeout (%s)", o.DrainTimeout, o.DBTimeout)
	case o.RouteRefreshInterval <= 0:
		return fmt.Errorf("metric metadata routeRefreshInterval must be positive, got %s", o.RouteRefreshInterval)
	case o.TouchInterval <= 0:
		return fmt.Errorf("metric metadata touchInterval must be positive, got %s", o.TouchInterval)
	case o.ExpireAfter <= o.TouchInterval:
		return fmt.Errorf("metric metadata expireAfter (%s) must be greater than touchInterval (%s)", o.ExpireAfter, o.TouchInterval)
	case o.KafkaOffsetReset != kafkaOffsetNewest && o.KafkaOffsetReset != kafkaOffsetOldest:
		return fmt.Errorf("metric metadata kafkaOffsetReset must be %q or %q, got %q", kafkaOffsetNewest, kafkaOffsetOldest, o.KafkaOffsetReset)
	}
	return nil
}

// ConsulConfig contains the DataID and Kafka connection values stored in Consul.
type ConsulConfig struct {
	DataID   uint     `json:"data_id"`
	Brokers  []string `json:"brokers"`
	Topic    string   `json:"topic"`
	Username string   `json:"username"`
	Password string   `json:"password"`
}

func resolvedConsulKey() string {
	raw := strings.TrimSpace(optionsFromConfig().ConsulKey)
	if raw == "" {
		return ConsulKafkaConfigKey
	}
	return raw
}

// buildConsulPath resolves the final Consul KV key:
// - empty -> <pathPrefix>/metricmetadata/kafka
// - leading "/" -> treated as a full Consul key (trimmed of leading "/")
// - relative path -> joined under store.consul.pathPrefix
func buildConsulPath(pathPrefix, configuredKey string) string {
	configuredKey = strings.TrimSpace(configuredKey)
	if configuredKey == "" {
		configuredKey = ConsulKafkaConfigKey
	}
	if strings.HasPrefix(configuredKey, "/") {
		return strings.Trim(configuredKey, "/")
	}
	return path.Join(strings.Trim(pathPrefix, "/"), strings.Trim(configuredKey, "/"))
}

// LoadConsulConfig reads the configured Kafka config key from Consul.
// 独立命令和 daemon 共用该入口，确保消费身份与 Kafka 连接来自同一配置。
func LoadConsulConfig(ctx context.Context) (ConsulConfig, error) {
	if ctx == nil {
		return ConsulConfig{}, errors.New("metric metadata context is required")
	}
	if err := ctx.Err(); err != nil {
		return ConsulConfig{}, err
	}

	client, err := consulStore.GetInstance()
	if err != nil {
		return ConsulConfig{}, fmt.Errorf("get metric metadata Consul client: %w", err)
	}
	key := buildConsulPath(config.StorageConsulPathPrefix, resolvedConsulKey())
	_, value, err := client.Get(key)
	if err != nil {
		return ConsulConfig{}, fmt.Errorf("get metric metadata Kafka config from Consul key %q: %w", key, err)
	}
	if len(value) == 0 {
		return ConsulConfig{}, fmt.Errorf("%w at key %q", ErrConsulConfigNotFound, key)
	}

	var consulConfig ConsulConfig
	if err := json.Unmarshal(value, &consulConfig); err != nil {
		return ConsulConfig{}, fmt.Errorf("decode metric metadata Kafka config from Consul key %q: %w", key, err)
	}
	if consulConfig.DataID == 0 {
		return ConsulConfig{}, fmt.Errorf("metric metadata Kafka config at key %q requires a positive data_id", key)
	}
	if len(consulConfig.Brokers) == 0 || consulConfig.Topic == "" {
		return ConsulConfig{}, fmt.Errorf("metric metadata Kafka config at key %q requires brokers and topic", key)
	}
	for _, broker := range consulConfig.Brokers {
		if strings.TrimSpace(broker) == "" {
			return ConsulConfig{}, fmt.Errorf("metric metadata Kafka config at key %q contains an empty broker", key)
		}
	}
	if (consulConfig.Username == "") != (consulConfig.Password == "") {
		return ConsulConfig{}, fmt.Errorf("metric metadata Kafka config at key %q requires both username and password for SASL", key)
	}
	if err := ctx.Err(); err != nil {
		return ConsulConfig{}, err
	}
	return consulConfig, nil
}
