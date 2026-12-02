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
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redis "github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/alarm/ftaclean"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
)

func TestFTAShardRegistration(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	ctx := context.Background()
	key := common.FTACleanScope + common.DaemonTaskKey()
	require.NoError(t, client.SAdd(ctx, common.DaemonTaskKey(), `{"kind":"unrelated"}`).Err())
	var workers sync.WaitGroup
	for i := 0; i < 4; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := registerFTAShards(ctx, client, 4); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	require.EqualValues(t, 4, client.SCard(ctx, key).Val())
	require.NoError(t, registerFTAShards(ctx, client, 2))
	members, err := client.SMembers(ctx, key).Result()
	require.NoError(t, err)
	require.Len(t, members, 2)
	var shards []int
	for _, m := range members {
		var task task.SerializerTask
		require.NoError(t, json.Unmarshal([]byte(m), &task))
		if task.Kind == ftaclean.Kind {
			var shard ftaclean.Shard
			require.NoError(t, json.Unmarshal(task.Payload, &shard))
			shards = append(shards, shard.Index)
			require.Equal(t, common.FTACleanQueue, task.Options.Queue)
		}
	}
	require.ElementsMatch(t, []int{0, 1}, shards)
}

func TestFTAShardBindingIsolationAndFailover(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	ctx := context.Background()
	legacy := newNumerator(ctx, &Binding{redisClient: client})
	fta := newNumerator(ctx, &Binding{redisClient: client, scope: common.FTACleanScope})
	require.NoError(t, registerFTAShards(ctx, client, 4))
	heartbeat := func(scope, queue, id string) string {
		key := scope + common.WorkerKey(queue, id)
		require.NoError(t, client.Set(ctx, key, `{"Id":"`+id+`"}`, 0).Err())
		return key
	}
	// An old worker can advertise this queue, even before its binary is upgraded.
	heartbeat("", common.FTACleanQueue, "old")
	fta.reconcile()
	require.Zero(t, client.HLen(ctx, fta.taskBindingKey()).Val())
	heartbeat("", "default", "enabled")
	key := heartbeat(common.FTACleanScope, common.FTACleanQueue, "enabled")
	fta.reconcile()
	maintainer := &RunMaintainer{ctx: ctx, redisClient: client, listenTaskKey: legacy.workerBindingKey("enabled"), listenFTAKey: fta.workerBindingKey("enabled")}
	tasks, err := maintainer.listBindings()
	require.NoError(t, err)
	require.Len(t, tasks, 4)
	live, err := fta.IsWorkerAlive("enabled", common.FTACleanQueue)
	require.NoError(t, err)
	require.True(t, live)
	sub := client.Subscribe(ctx, common.DaemonReloadExecQueue("enabled"))
	defer sub.Close()
	_, err = sub.Receive(ctx)
	require.NoError(t, err)
	for _, raw := range tasks {
		var shard TaskBinding
		require.NoError(t, json.Unmarshal([]byte(raw), &shard))
		require.NoError(t, fta.Reload(shard.SerializerTask))
		wait, cancel := context.WithTimeout(ctx, time.Second)
		msg, err := sub.ReceiveMessage(wait)
		cancel()
		require.NoError(t, err)
		require.JSONEq(t, raw, msg.Payload)
		break
	}
	// Run exactly the namespace cleanup available to an older controller.
	legacy.reconcile()
	require.NoError(t, legacy.deleteWorkerBinding("enabled", nil))
	require.Empty(t, client.SMembers(ctx, common.DaemonTaskKey()).Val())
	require.Zero(t, client.HLen(ctx, legacy.taskBindingKey()).Val())
	require.EqualValues(t, 4, client.HLen(ctx, fta.workerBindingKey("enabled")).Val())
	require.NoError(t, client.Del(ctx, key).Err())
	require.NoError(t, registerFTAShards(ctx, client, 2))
	heartbeat(common.FTACleanScope, common.FTACleanQueue, "replacement")
	fta.reconcile()
	require.Zero(t, client.HLen(ctx, fta.workerBindingKey("enabled")).Val())
	require.EqualValues(t, 2, client.HLen(ctx, fta.workerBindingKey("replacement")).Val())
	require.EqualValues(t, 2, client.HLen(ctx, fta.taskBindingKey()).Val())
}
