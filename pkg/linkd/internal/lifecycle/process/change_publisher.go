// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package lifecycleprocess

import (
	"context"
	"errors"

	redis "github.com/redis/go-redis/v9"
	"linkd/internal/alertqueue"
	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/handle"
	"linkd/internal/lifecycle"
	"linkd/internal/pipelinev2"
	"linkd/internal/telemetry"
)

type observedChangePublisher struct {
	queue   *alertqueue.Publisher
	handle  *pipelinev2.RedisStreamTriggerEmitter
	metrics *telemetry.Runtime
}

func (p observedChangePublisher) Publish(ctx context.Context, change domain.AlertChange) error {
	var err error
	if p.queue != nil {
		err = p.queue.Publish(ctx, change)
		p.metrics.KACResult(ctx, "enqueue", err, 0, 1)
	}
	return errors.Join(err, p.publishHandle(ctx, change))
}

// PublishBatch 保留批量入队，不因计量而展开为单项请求。
func (p observedChangePublisher) PublishBatch(ctx context.Context, changes []domain.AlertChange) []error {
	errs := make([]error, len(changes))
	if p.queue != nil {
		errs = p.queue.PublishBatch(ctx, changes)
		for _, err := range errs {
			p.metrics.KACResult(ctx, "enqueue", err, 0, 1)
		}
	}
	for i, change := range changes {
		errs[i] = errors.Join(errs[i], p.publishHandle(ctx, change))
	}
	return errs
}

func (p observedChangePublisher) publishHandle(ctx context.Context, change domain.AlertChange) error {
	if p.handle == nil {
		return nil
	}
	if change.Action == nil {
		if change.CreationID == "" {
			return nil
		}
		return p.handle.EmitTrigger(ctx, handle.TriggerRequest{BKTenantID: change.BKTenantID, AlertID: change.AlertID,
			ActionID: "register_owner:" + change.CreationID, TriggerCause: handle.TriggerCauseOwnerRegistration, NewNativeAlert: true})
	}
	cause := handle.TriggerCauseActivated
	switch change.Action.Type {
	case "resolved":
		cause = handle.TriggerCauseRecovered
	case "close":
		cause = handle.TriggerCauseClosed
	}
	return p.handle.EmitTrigger(ctx, handle.TriggerRequest{BKTenantID: change.BKTenantID,
		AlertID: change.AlertID, ActionID: change.Action.ID, TriggerCause: cause, NewNativeAlert: change.CreationID != ""})
}

func changePublisher(cfg config.Config, client redis.UniversalClient, metrics *telemetry.Runtime) lifecycle.AlertChangePublisher {
	publisher := observedChangePublisher{metrics: metrics}
	if cfg.Plugins.KACEnabled() {
		publisher.queue = &alertqueue.Publisher{Client: client, Stream: alertqueue.Stream(cfg.Dispatch.WithDefaults().Deployment)}
	}
	if cfg.Dispatch.HandleTriggerStream != "" {
		publisher.handle, _ = pipelinev2.NewRedisStreamTriggerEmitter(client, cfg.Dispatch.HandleTriggerStream, 0)
	}
	if publisher.queue == nil && publisher.handle == nil {
		return nil
	}
	return publisher
}

// 全局插件开启时，KAC Kafka Hook 已由统一输出链路承接，避免双路处置。
func kacHooks(hooks []config.HookConfig, enabled bool) []config.HookConfig {
	if !enabled {
		return hooks
	}
	out := make([]config.HookConfig, 0, len(hooks))
	for _, h := range hooks {
		if h.Type != config.HookTypeKAC {
			out = append(out, h)
		}
	}
	return out
}
