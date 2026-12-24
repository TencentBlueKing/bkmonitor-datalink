// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package redis

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redis "github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/errors"
)

type brokerClock struct{ now time.Time }

func (c *brokerClock) Now() time.Time { return c.now }

func newTestBroker(t *testing.T) (*RDB, func(time.Duration)) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { client.Close() })
	clock := &brokerClock{now: time.Now().Truncate(time.Second)}
	return &RDB{client: client, clock: clock}, func(d time.Duration) {
		server.FastForward(d)
		clock.now = clock.now.Add(d)
	}
}

func TestPeriodicTaskSurvivesTimeoutAndRetry(t *testing.T) {
	ctx := t.Context()
	const queue, id = "default", "periodic:example"
	for _, elapsed := range []time.Duration{100 * time.Second, 120 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			r, advance := newTestBroker(t)
			enqueue := func() error {
				return r.EnqueueUnique(ctx, &task.TaskMessage{
					Queue: queue, ID: id, Kind: id, Timeout: 120, Retry: 5,
					UniqueKey: common.UniqueKey(queue, id, nil),
				}, common.DefaultUniqueTTL)
			}
			require.NoError(t, enqueue())
			require.ErrorIs(t, enqueue(), errors.ErrDuplicateTask)
			msg, _, err := r.Dequeue(queue)
			require.NoError(t, err)
			advance(elapsed)
			// A tick at the execution deadline must not race the previous attempt's retry.
			require.ErrorIs(t, enqueue(), errors.ErrTaskIdConflict)
			const delay = 40 * time.Second
			require.NoError(t, r.Retry(ctx, msg, r.clock.Now().Add(delay), "timeout", true))
			advance(delay)
			require.NoError(t, r.ForwardIfReady(queue))
			retried, _, err := r.Dequeue(queue)
			require.NoError(t, err)
			require.Equal(t, 1, retried.Retried)
			require.Equal(t, msg.Timeout, retried.Timeout)
			_, _, err = r.Dequeue(queue)
			require.ErrorIs(t, err, errors.ErrNoProcessableTask)
			require.NoError(t, r.Done(ctx, retried))
			require.NoError(t, enqueue())
		})
	}
}

func TestPendingTaskSurvivesQueueWaitAndLeaseRecovery(t *testing.T) {
	r, advance := newTestBroker(t)
	ctx := t.Context()
	msg := &task.TaskMessage{Queue: "default", ID: "slow", Timeout: 60}
	require.NoError(t, r.Enqueue(ctx, msg))
	advance(2 * time.Minute)
	first, _, err := r.Dequeue(msg.Queue)
	require.NoError(t, err)
	require.Equal(t, msg, first)
	advance(LeaseDuration + time.Second)
	count, err := r.RecoverExpired(r.clock.Now(), msg.Queue)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	recovered, _, err := r.Dequeue(msg.Queue)
	require.NoError(t, err)
	require.Equal(t, msg, recovered)
	require.NoError(t, r.Archive(ctx, recovered, "exhausted"))
	require.NoError(t, r.Enqueue(ctx, msg))
}

func TestEnqueueReclaimsEmptyPeriodicTask(t *testing.T) {
	r, _ := newTestBroker(t)
	ctx := t.Context()
	const queue, id = "log-search", "periodic:example"
	key := common.TaskKey(queue, id)
	require.NoError(t, r.client.HSet(ctx, key, "state", "active").Err())
	require.NoError(t, r.client.LPush(ctx, common.ActiveKey(queue), id).Err())
	require.NoError(t, r.client.ZAdd(ctx, common.LeaseKey(queue), &redis.Z{
		Member: id, Score: float64(r.clock.Now().Add(LeaseDuration).Unix()),
	}).Err())
	msg := &task.TaskMessage{Queue: queue, ID: id, Kind: id, Timeout: 300, UniqueKey: common.UniqueKey(queue, id, nil)}
	results := make(chan error, 8)
	for range cap(results) {
		go func() { results <- r.EnqueueUnique(ctx, msg, common.DefaultUniqueTTL) }()
	}
	enqueued := 0
	for range cap(results) {
		if err := <-results; err != nil {
			require.ErrorIs(t, err, errors.ErrDuplicateTask)
		} else {
			enqueued++
		}
	}
	require.Equal(t, 1, enqueued)
	require.Equal(t, []string{id}, r.client.LRange(ctx, common.PendingKey(queue), 0, -1).Val())
	require.Zero(t, r.client.LLen(ctx, common.ActiveKey(queue)).Val())
	require.Zero(t, r.client.ZCard(ctx, common.LeaseKey(queue)).Val())
	got, _, err := r.Dequeue(queue)
	require.NoError(t, err)
	require.Equal(t, msg, got)
	require.NoError(t, r.Done(ctx, got))
}

func TestDequeueSkipsMissingMessages(t *testing.T) {
	r, _ := newTestBroker(t)
	ctx := t.Context()
	const queue = "default"
	require.NoError(t, r.client.LPush(ctx, common.PendingKey(queue), "missing", "empty", "live").Err())
	require.NoError(t, r.client.HSet(ctx, common.TaskKey(queue, "empty"), "state", "pending").Err())
	msg := &task.TaskMessage{Queue: queue, ID: "live", Timeout: 60}
	require.NoError(t, r.Enqueue(ctx, msg))
	got, _, err := r.Dequeue(queue)
	require.NoError(t, err)
	require.Equal(t, msg, got)
	_, _, err = r.Dequeue(queue)
	require.ErrorIs(t, err, errors.ErrNoProcessableTask)
	require.Zero(t, r.client.Exists(ctx, common.TaskKey(queue, "missing"), common.TaskKey(queue, "empty")).Val())
	require.Equal(t, []string{"live"}, r.client.LRange(ctx, common.ActiveKey(queue), 0, -1).Val())
	require.Equal(t, []string{"live"}, r.client.ZRange(ctx, common.LeaseKey(queue), 0, -1).Val())
}

func TestForwardDropsStaleReferences(t *testing.T) {
	r, _ := newTestBroker(t)
	ctx := t.Context()
	const queue = "default"
	msg := &task.TaskMessage{Queue: queue, ID: "live", Timeout: 60}
	require.NoError(t, r.Enqueue(ctx, msg))
	_, _, err := r.Dequeue(queue)
	require.NoError(t, err)
	require.NoError(t, r.client.HSet(ctx, common.TaskKey(queue, "empty"), "state", "retry").Err())
	for _, key := range []string{common.ScheduledKey(queue), common.RetryKey(queue)} {
		require.NoError(t, r.client.ZAdd(ctx, key, &redis.Z{Member: "missing"}, &redis.Z{Member: "empty"}, &redis.Z{Member: "live"}).Err())
	}
	require.NoError(t, r.ForwardIfReady(queue))
	require.Zero(t, r.client.Exists(ctx, common.TaskKey(queue, "missing"), common.TaskKey(queue, "empty")).Val())
	require.Zero(t, r.client.LLen(ctx, common.PendingKey(queue)).Val())
	require.Zero(t, r.client.ZCard(ctx, common.ScheduledKey(queue)).Val())
	require.Zero(t, r.client.ZCard(ctx, common.RetryKey(queue)).Val())
	require.Equal(t, "active", r.client.HGet(ctx, common.TaskKey(queue, "live"), "state").Val())
}

func TestRecoverExpiredDiscardsMissingMessages(t *testing.T) {
	r, _ := newTestBroker(t)
	ctx := t.Context()
	const queue = "default"
	require.NoError(t, r.client.HSet(ctx, common.TaskKey(queue, "empty"), "state", "active").Err())
	require.NoError(t, r.client.LPush(ctx, common.ActiveKey(queue), "empty", "missing").Err())
	require.NoError(t, r.client.ZAdd(ctx, common.LeaseKey(queue), &redis.Z{Member: "empty"}, &redis.Z{Member: "missing"}).Err())
	count, err := r.RecoverExpired(r.clock.Now(), queue)
	require.NoError(t, err)
	require.Zero(t, count)
	require.Zero(t, r.client.Exists(ctx, common.ActiveKey(queue), common.LeaseKey(queue),
		common.PendingKey(queue), common.TaskKey(queue, "empty")).Val())
	require.NoError(t, r.Enqueue(ctx, &task.TaskMessage{Queue: queue, ID: "empty", Timeout: 60}))
}

func TestLegacyMessageAndLateCompletion(t *testing.T) {
	r, advance := newTestBroker(t)
	ctx := t.Context()
	const queue, id = "default", "old"
	msg := &task.TaskMessage{Queue: queue, ID: id, Timeout: 60}
	require.NoError(t, r.Enqueue(ctx, msg))
	key := common.TaskKey(queue, id)
	require.NoError(t, r.client.Expire(ctx, key, time.Minute).Err())
	first, _, err := r.Dequeue(queue)
	require.NoError(t, err)
	require.Equal(t, time.Duration(-1), r.client.TTL(ctx, key).Val())
	advance(time.Minute)
	require.ErrorIs(t, r.Enqueue(ctx, msg), errors.ErrTaskIdConflict)
	require.NoError(t, r.Retry(ctx, first, r.clock.Now(), "timeout", true))
	// A second, old execution must not remove the message waiting for retry.
	require.Error(t, r.Done(ctx, first))
	require.NoError(t, r.ForwardIfReady(queue))
	retried, _, err := r.Dequeue(queue)
	require.NoError(t, err)
	require.Equal(t, 1, retried.Retried)
	require.NoError(t, r.client.Del(ctx, key).Err())
	require.ErrorIs(t, r.Enqueue(ctx, msg), errors.ErrTaskIdConflict)
	require.Error(t, r.Requeue(ctx, retried))
	require.Zero(t, r.client.Exists(ctx, key, common.PendingKey(queue)).Val())
	require.NoError(t, r.Enqueue(ctx, msg))
}

func TestScheduledTaskRetentionAndIDReuse(t *testing.T) {
	r, advance := newTestBroker(t)
	ctx := t.Context()
	const queue = "default"
	msg := &task.TaskMessage{Queue: queue, ID: "retained", Timeout: 10, Retention: 60}
	require.NoError(t, r.Schedule(ctx, msg, r.clock.Now()))
	require.NoError(t, r.ForwardIfReady(queue))
	got, _, err := r.Dequeue(queue)
	require.NoError(t, err)
	require.NoError(t, r.MarkAsComplete(ctx, got))
	advance(30 * time.Second)
	require.NoError(t, r.ForwardIfReady(queue))
	require.ErrorIs(t, r.Enqueue(ctx, msg), errors.ErrTaskIdConflict)
	advance(30 * time.Second)
	require.NoError(t, r.ForwardIfReady(queue))
	require.NoError(t, r.Enqueue(ctx, msg))
	// Legacy completed entries may refer to a previous task with the same ID.
	require.NoError(t, r.client.ZAdd(ctx, common.CompletedKey(queue), &redis.Z{Member: msg.ID}).Err())
	require.NoError(t, r.ForwardIfReady(queue))
	got, _, err = r.Dequeue(queue)
	require.NoError(t, err)
	require.Equal(t, msg, got)
}
