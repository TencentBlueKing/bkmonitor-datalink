// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package processor

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/broker"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
)

type leaseBroker struct {
	broker.Broker
	renewed chan struct{}
	done    chan time.Time
}

func (b *leaseBroker) Dequeue(...string) (*task.TaskMessage, time.Time, error) {
	msg := &task.TaskMessage{Queue: "default", ID: "long", Kind: "periodic:example", Timeout: 60}
	return msg, time.Now().Add(time.Second), nil
}

func (b *leaseBroker) ExtendLease(queue string, ids ...string) (time.Time, error) {
	close(b.renewed)
	return time.Now().Add(2 * time.Minute), nil
}

func (b *leaseBroker) Done(ctx context.Context, msg *task.TaskMessage) error {
	deadline, _ := ctx.Deadline()
	b.done <- deadline
	return nil
}

func TestExecRenewsLeaseForLongRunningTask(t *testing.T) {
	b := &leaseBroker{renewed: make(chan struct{}), done: make(chan time.Time, 1)}
	p := NewProcessor(ProcessorParams{
		Broker: b, Concurrency: 1, Queues: map[string]int{"default": 1}, BaseCtxFn: context.Background,
	})
	p.Handler = HandlerFunc(func(ctx context.Context, _ *task.Task) error {
		select {
		case <-b.renewed:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	p.Exec()
	select {
	case deadline := <-b.done:
		require.Greater(t, time.Until(deadline), time.Minute)
	case <-time.After(3 * time.Second):
		t.Fatal("long-running task did not complete with a renewed lease")
	}
	select {
	case p.Sema <- struct{}{}:
	case <-time.After(time.Second):
		t.Fatal("processor did not release its worker slot")
	}
}
