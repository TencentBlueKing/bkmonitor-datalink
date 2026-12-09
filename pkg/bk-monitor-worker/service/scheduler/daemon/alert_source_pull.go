// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package daemon

import (
	"context"
	"slices"

	redis "github.com/go-redis/redis/v8"

	rdb "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/broker/redis"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
)

const AlertSourcePullTaskKind = "daemon:alarm:source-pull"

const alertSourcePullQueue = "fta-pull"

// EnsureAlertSourcePullTask registers one discovery task for workers listening to the pull queue.
func EnsureAlertSourcePullTask(ctx context.Context, queues []string) error {
	if !slices.Contains(queues, alertSourcePullQueue) {
		return nil
	}
	return enqueueQueueDaemon(ctx, rdb.GetRDB().Client(), AlertSourcePullTaskKind, alertSourcePullQueue)
}

func enqueueQueueDaemon(ctx context.Context, client redis.UniversalClient, kind, queue string) error {
	data, err := jsonx.Marshal(task.SerializerTask{
		Kind:    kind,
		Payload: []byte("{}"),
		Options: task.Options{Queue: queue},
	})
	if err != nil {
		return err
	}
	return client.SAdd(ctx, common.DaemonTaskKey(), data).Err()
}
