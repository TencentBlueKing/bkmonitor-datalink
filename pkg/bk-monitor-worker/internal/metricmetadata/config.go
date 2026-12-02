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

	"github.com/spf13/viper"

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
	getInt := func(key string, fallback int) int {
		return config.GetValue("taskConfig.metadata.metricMeta."+key, fallback, viper.GetInt)
	}
	getDuration := func(key string, fallback time.Duration) time.Duration {
		return config.GetValue("taskConfig.metadata.metricMeta."+key, fallback, viper.GetDuration)
	}
	getString := func(key string, fallback string) string {
		return config.GetValue("taskConfig.metadata.metricMeta."+key, fallback, viper.GetString)
	}

	o.Enabled = config.MetadataMetricMetaEnabled
	if config.MetadataMetricMetaConsumerGroup != "" {
		o.ConsumerGroup = config.MetadataMetricMetaConsumerGroup
	}
	if config.MetadataMetricMetaBatchSize > 0 {
		o.BatchSize = config.MetadataMetricMetaBatchSize
	}
	if config.MetadataMetricMetaBatchWait > 0 {
		o.BatchWait = config.MetadataMetricMetaBatchWait
	}
	if config.MetadataMetricMetaMaxReportScopesPerGroup >= 0 {
		o.MaxReportScopesPerGroup = config.MetadataMetricMetaMaxReportScopesPerGroup
	}
	if config.MetadataMetricMetaMaxReportValuesPerGroup >= 0 {
		o.MaxReportValuesPerGroup = config.MetadataMetricMetaMaxReportValuesPerGroup
	}

	o.BatchBytes = getInt("batchMaxBytes", o.BatchBytes)
	o.QueueSize = getInt("queueMaxMessages", o.QueueSize)
	o.MaxCachedGroups = getInt("maxCachedGroups", o.MaxCachedGroups)
	o.CacheTTL = getDuration("cacheTTL", o.CacheTTL)
	if key := getString("consulKey", o.ConsulKey); key != "" {
		o.ConsulKey = key
	}
	o.DBTimeout = getDuration("databaseTimeout", o.DBTimeout)
	o.RetryInterval = getDuration("retryInterval", o.RetryInterval)
	o.DrainTimeout = getDuration("drainTimeout", o.DrainTimeout)
	o.RouteRefreshInterval = getDuration("routeRefreshInterval", o.RouteRefreshInterval)
	o.TouchInterval = getDuration("touchInterval", o.TouchInterval)
	o.KafkaOffsetReset = getString("kafkaOffsetReset", o.KafkaOffsetReset)
	if config.GlobalTimeSeriesMetricExpiredSeconds > 0 {
		o.ExpireAfter = time.Duration(config.GlobalTimeSeriesMetricExpiredSeconds) * time.Second
	}
	return o
}

func (o Options) Validate() error {
	if o.BatchSize <= 0 || o.BatchBytes <= 0 || o.BatchWait <= 0 || o.QueueSize <= 0 ||
		o.MaxReportScopesPerGroup < 0 || o.MaxReportValuesPerGroup < 0 ||
		o.MaxCachedGroups < 0 || o.CacheTTL < 0 ||
		o.DBTimeout <= 0 || o.RetryInterval <= 0 || o.DrainTimeout <= o.DBTimeout ||
		o.RouteRefreshInterval <= 0 || o.TouchInterval <= 0 || o.ExpireAfter <= o.TouchInterval ||
		(o.KafkaOffsetReset != kafkaOffsetNewest && o.KafkaOffsetReset != kafkaOffsetOldest) {
		return fmt.Errorf("invalid metric metadata configuration")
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
