// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package assembly

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	redis "github.com/redis/go-redis/v9"
	"linkd/internal/config"
	"linkd/internal/enrich"
	"linkd/internal/enrich/datasources"
	"linkd/internal/enrich/description"
	"linkd/internal/enrich/rules"
	onemodelassembly "linkd/internal/onemodel/assembly"
	"linkd/internal/redisclient"
	"linkd/internal/telemetry"
)

// Runtime 持有来源发布所需的只读外部连接。
type Runtime struct {
	kingeyeCache  *redis.Client
	dynamicGroups map[string]*redis.Client
	dataSources   *datasources.Runtime
	transport     *onemodelassembly.Connections
	sources       enrich.Sources
}

// Close 释放本运行时的 MySQL、Redis 和 HTTP 连接。
func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}
	var result error
	if r.kingeyeCache != nil {
		result = errors.Join(result, r.kingeyeCache.Close())
	}
	for _, client := range r.dynamicGroups {
		result = errors.Join(result, client.Close())
	}
	if r.dataSources != nil {
		result = errors.Join(result, r.dataSources.Close())
	}
	if r.transport != nil {
		result = errors.Join(result, r.transport.Close())
	}
	return result
}

// Open 依据当前 EventSource 的 Processor Chain 打开并绑定所需数据源。
// Runtime 与来源任务生命周期一致，Release 更新会关闭旧连接并按新配置重新建立。
func Open(
	ctx context.Context,
	source config.EventSource,
	resources config.ResourcesConfig,
	maxConnections int,
	timeout time.Duration,
	telemetryRuntime *telemetry.Runtime,
) (*Runtime, error) {
	dataSources, err := source.Enrich.SelectResources(resources)
	if err != nil {
		return nil, err
	}
	runtime := &Runtime{}
	sources := enrich.Sources{}
	if dbResource := dataSources.EffectiveDatabase(); dbResource != nil {
		dataSourceConfig := datasources.Config{Database: databaseDataSourceConfig(dbResource)}
		dataSourceRuntime, err := datasources.Open(ctx, dataSourceConfig, maxConnections)
		if err != nil {
			return nil, fmt.Errorf("open enrich database datasources: %w", err)
		}
		runtime.dataSources = dataSourceRuntime
		sources = dataSourceRuntime.Sources()
	}
	if dataSources.OneModel != nil {
		oneModelConfig := dataSources.OneModel
		client, transport, err := onemodelassembly.Open(oneModelConfig, maxConnections, timeout)
		if err != nil {
			_ = runtime.Close()
			return nil, err
		}
		runtime.transport = transport
		sources.OneModel = client
		sources.CMDB = client
		k8sReader, err := datasources.NewOneModelK8sReader(client)
		if err != nil {
			_ = runtime.Close()
			return nil, fmt.Errorf("create k8s reader: %w", err)
		}
		sources.K8s = k8sReader
		sources.CollectTopology = client
	}
	kingeyeCache := dataSources.KingeyeDisplay
	needsAPMApplication := legacyMonitorResource(source) || slices.ContainsFunc(source.Enrich.Processors, func(processor config.EnrichProcessorConfig) bool {
		return processor.Type == rules.APMProcessor || processor.Type == rules.MonitorResourceProcessor
	})
	if needsAPMApplication {
		// 监控链按事件选择 APM 场景。缺少可选的 Redis 配置时，由实际应用查询报告依赖缺失。
		kingeyeCache = resources.KingeyeDisplay
	}
	if kingeyeCache != nil {
		options := kingeyeCache.Redis.ClientOptions()
		options.PoolSize = maxConnections
		options.ContextTimeoutEnabled = true
		client, err := redisclient.New(options)
		if err != nil {
			_ = runtime.Close()
			return nil, err
		}
		runtime.kingeyeCache = client
		if dataSources.KingeyeDisplay != nil {
			sources.Display = datasources.NewDisplayClient(client, sources.Model, dataSources.KingeyeDisplay.KeyPrefix)
		}
		if needsAPMApplication {
			sources.APMApplication = datasources.NewAPMApplicationClient(client)
		}
	}
	if dataSources.DynamicGroup != nil {
		runtime.dynamicGroups = make(map[string]*redis.Client, len(dataSources.DynamicGroup.Tenants))
		caches := make(map[string]datasources.DynamicGroupTenantCache, len(dataSources.DynamicGroup.Tenants))
		// 按租户分摊来源连接预算，每租户至少 1 条；总上限不超过 maxConnections 与租户数的较大值。
		poolSize := max(1, maxConnections/len(dataSources.DynamicGroup.Tenants))
		for tenant, resource := range dataSources.DynamicGroup.Tenants {
			options := resource.Redis.ClientOptions()
			options.PoolSize = poolSize
			options.ContextTimeoutEnabled = true
			client, err := redisclient.New(options)
			if err != nil {
				_ = runtime.Close()
				return nil, fmt.Errorf("open dynamic group cache: %w", err)
			}
			runtime.dynamicGroups[tenant] = client
			caches[tenant] = datasources.DynamicGroupTenantCache{Client: client, KeyPrefix: resource.KeyPrefix}
		}
		reader, err := datasources.NewDynamicGroupClient(caches)
		if err != nil {
			_ = runtime.Close()
			return nil, err
		}
		sources.DynamicGroup = reader
	}
	for _, processor := range source.Enrich.Processors {
		if processor.Type == "test" {
			sources.Test = datasources.TestClient{}
		}
	}
	if telemetryRuntime != nil {
		sources = telemetryRuntime.ObserveEnrichSources(sources)
	}
	runtime.sources = sources
	return runtime, nil
}

// Router 为当前来源 Release 构建固定的 Processor Chain。
func (r *Runtime) Router(source config.EventSource, telemetryRuntime *telemetry.Runtime, options ...RouterOption) (*Router, error) {
	if source.Enrich.EffectiveContentMode() == config.ContentModeBKMonitorDescription {
		resolver, err := description.NewResolver(r.sources.DescriptionConfiguration)
		if err != nil {
			return nil, err
		}
		options = append(options, WithDescriptionFacts(resolver))
	}
	if telemetryRuntime != nil {
		options = append(options, WithEnrichObserver(telemetryRuntime.EnrichProcessorObserver()))
	}
	return NewRouter([]config.EventSource{source}, r.sources, options...)
}

func databaseDataSourceConfig(value *config.DatabaseResource) *datasources.DatabaseConfig {
	if value == nil {
		return nil
	}
	return &datasources.DatabaseConfig{
		Driver:   value.EffectiveDriver(),
		Address:  value.Address,
		Database: value.Database,
		Username: value.Username,
		Password: value.Password,
	}
}
