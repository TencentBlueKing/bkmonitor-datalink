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
	"testing"

	"github.com/alicebob/miniredis/v2"
	redis "github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
)

func TestAlertSourcePullQueueAssignment(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, EnsureAlertSourcePullTask(ctx, []string{"default", common.FTACleanQueue}))
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	n := newNumerator(ctx, &Binding{redisClient: client})
	for range 2 {
		require.NoError(t, enqueueQueueDaemon(ctx, client, AlertSourcePullTaskKind, alertSourcePullQueue))
	}
	require.EqualValues(t, 1, client.SCard(ctx, common.DaemonTaskKey()).Val())
	heartbeat := func(queue, id string) {
		require.NoError(t, client.Set(ctx, common.WorkerKey(queue, id), `{"Id":"`+id+`"}`, 0).Err())
	}
	heartbeat(common.FTACleanQueue, "cleaner")
	heartbeat("default", "default-worker")
	n.reconcile()
	require.Zero(t, client.HLen(ctx, n.taskBindingKey()).Val())
	heartbeat(alertSourcePullQueue, "pull-worker")
	n.reconcile()
	require.EqualValues(t, 1, client.HLen(ctx, n.workerBindingKey("pull-worker")).Val())
	require.Zero(t, client.HLen(ctx, n.workerBindingKey("cleaner")).Val())
}
