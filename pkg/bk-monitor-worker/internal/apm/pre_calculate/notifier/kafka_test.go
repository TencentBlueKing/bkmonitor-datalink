// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package notifier

import (
	"context"
	"testing"
	"time"

	"github.com/Shopify/sarama"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/window"
)

type testClaim struct {
	sarama.ConsumerGroupClaim
	messages <-chan *sarama.ConsumerMessage
}

func (c testClaim) Messages() <-chan *sarama.ConsumerMessage { return c.messages }

type markedOffset struct {
	topic     string
	partition int32
	offset    int64
}

type testSession struct {
	sarama.ConsumerGroupSession
	ctx    context.Context
	marked chan markedOffset
}

func (s testSession) Context() context.Context { return s.ctx }

func (s testSession) MarkOffset(topic string, partition int32, offset int64, _ string) {
	s.marked <- markedOffset{topic: topic, partition: partition, offset: offset}
}

// The claim first selects on cancellation when awaiting a message, and then
// when it reaches the blocked send. Signal the latter to the test.
type observeSendContext struct {
	context.Context
	sending chan struct{}
	calls   int
}

func (c *observeSendContext) Done() <-chan struct{} {
	c.calls++
	if c.calls == 2 {
		close(c.sending)
	}
	return c.Context.Done()
}

func TestKafkaConsumerPrefetch(t *testing.T) {
	defaults := sarama.NewConfig()
	for _, tc := range []struct {
		name     string
		qps      int
		prefetch int
	}{
		{name: "rate limited", qps: 1000, prefetch: kafkaPrefetchMessages},
		{name: "unlimited", qps: 0, prefetch: defaults.ChannelBufferSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := getConnectionSASLConfig("", "", tc.qps)
			if config.ChannelBufferSize != tc.prefetch {
				t.Fatalf("prefetch=%d, want %d", config.ChannelBufferSize, tc.prefetch)
			}
			if config.Consumer.Fetch != defaults.Consumer.Fetch {
				t.Fatalf("Kafka fetch size changed: %+v", config.Consumer.Fetch)
			}
		})
	}
}

func TestConsumeClaimCancelsWhileSpanQueueIsFull(t *testing.T) {
	for _, cancelFrom := range []string{"session", "task"} {
		t.Run(cancelFrom, func(t *testing.T) {
			taskCtx, cancelTask := context.WithCancel(context.Background())
			defer cancelTask()
			sessionCtx, cancelSession := context.WithCancel(context.Background())
			defer cancelSession()

			observed := &observeSendContext{Context: sessionCtx, sending: make(chan struct{})}
			claimMessages := make(chan *sarama.ConsumerMessage, 1)
			claimMessages <- &sarama.ConsumerMessage{Topic: "test", Partition: 2, Offset: 10, Value: []byte(`{"items":[{"span_id":"test-span"}]}`)}
			close(claimMessages)

			handler := consumeHandler{ctx: taskCtx, limiter: &tokenBucketRateLimiter{unlimited: true}, spans: make(chan []window.StandardSpan, 1)}
			handler.spans <- []window.StandardSpan{{SpanId: "already-queued"}}
			session := testSession{ctx: observed, marked: make(chan markedOffset, 1)}
			finished := make(chan error, 1)
			go func() {
				finished <- handler.ConsumeClaim(session, testClaim{messages: claimMessages})
			}()

			select {
			case <-observed.sending:
			case <-time.After(3 * time.Second):
				t.Fatal("claim did not reach the blocked send")
			}
			if cancelFrom == "session" {
				cancelSession()
			} else {
				cancelTask()
			}
			select {
			case err := <-finished:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("claim did not exit after cancellation")
			}
			select {
			case marked := <-session.marked:
				t.Fatalf("unaccepted batch marked the offset: %+v", marked)
			default:
			}
			if queued := <-handler.spans; len(queued) != 1 || queued[0].SpanId != "already-queued" {
				t.Fatalf("unexpected queue contents: %+v", queued)
			}
		})
	}
}

func TestConsumeClaimMarkRules(t *testing.T) {
	for _, tc := range []struct {
		name       string
		payload    string
		reject     bool
		wantMarked bool
		wantQueued bool
	}{
		{name: "valid", payload: `{"items":[{"span_id":"test-span"},{"span_id":"next-span"}]}`, wantMarked: true, wantQueued: true},
		{name: "empty", payload: `{"items":[]}`, wantMarked: true, wantQueued: true},
		{name: "malformed", payload: `{"items":`, wantMarked: true},
		{name: "rate limited", reject: true, payload: `{"items":[{"span_id":"test-span"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			handler := consumeHandler{
				ctx: ctx,
				// Rejected messages retain the existing limiter policy.
				limiter: &tokenBucketRateLimiter{unlimited: !tc.reject, rejected: tc.reject},
				spans:   make(chan []window.StandardSpan, 1),
			}
			session := testSession{ctx: ctx, marked: make(chan markedOffset, 1)}
			messages := make(chan *sarama.ConsumerMessage, 1)
			messages <- &sarama.ConsumerMessage{Topic: "test", Partition: 2, Offset: 10, Value: []byte(tc.payload)}
			close(messages)

			if err := handler.ConsumeClaim(session, testClaim{messages: messages}); err != nil {
				t.Fatal(err)
			}
			if queued := len(handler.spans) == 1; queued != tc.wantQueued {
				t.Fatalf("queued=%t, want %t", queued, tc.wantQueued)
			}
			if marked := len(session.marked) == 1; marked != tc.wantMarked {
				t.Fatalf("marked=%t, want %t", marked, tc.wantMarked)
			}
			if tc.wantMarked {
				want := markedOffset{topic: "test", partition: 2, offset: 11}
				if got := <-session.marked; got != want {
					t.Fatalf("marked %+v, want %+v", got, want)
				}
			}
			switch tc.name {
			case "valid":
				if got := <-handler.spans; len(got) != 2 || got[0].SpanId != "test-span" || got[1].SpanId != "next-span" {
					t.Fatalf("unexpected spans: %+v", got)
				}
			case "empty":
				if got := <-handler.spans; got != nil {
					t.Fatalf("want nil empty batch, got %+v", got)
				}
			}
		})
	}
}
