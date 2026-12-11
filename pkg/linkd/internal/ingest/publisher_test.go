// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ingest

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/twmb/franz-go/pkg/kgo"
)

type fakeKafkaClient struct {
	mu      sync.Mutex
	records []*kgo.Record
	pubErr  error
	flushed bool
	closed  bool
}

func (f *fakeKafkaClient) ProduceSync(ctx context.Context, records ...*kgo.Record) kgo.ProduceResults {
	if err := ctx.Err(); err != nil {
		results := make(kgo.ProduceResults, len(records))
		for i, r := range records {
			results[i] = kgo.ProduceResult{Record: r, Err: err}
		}
		return results
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	results := make(kgo.ProduceResults, len(records))
	for i, r := range records {
		if f.pubErr != nil {
			results[i] = kgo.ProduceResult{Record: r, Err: f.pubErr}
			continue
		}
		f.records = append(f.records, r)
		results[i] = kgo.ProduceResult{Record: r}
	}
	return results
}

func (f *fakeKafkaClient) Flush(_ context.Context) error {
	f.mu.Lock()
	f.flushed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeKafkaClient) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

func TestKafkaPublisherConfigValidation(t *testing.T) {
	t.Parallel()

	if err := (KafkaPublisherConfig{}).Validate(); err == nil {
		t.Fatal("expected empty brokers to fail validation")
	}
	valid := KafkaPublisherConfig{
		Brokers: []string{"127.0.0.1:9092"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("expected valid config to pass, got %v", err)
	}

	pub, err := NewKafkaPublisher(valid)
	if err != nil {
		t.Fatalf("NewKafkaPublisher failed: %v", err)
	}
	if err := pub.Close(context.Background()); err != nil {
		t.Fatalf("Close real KafkaPublisher failed: %v", err)
	}
}

func TestKafkaPublisherProduceHeadersAndGracefulClose(t *testing.T) {
	t.Parallel()

	fake := &fakeKafkaClient{}
	pub := newKafkaPublisherWithClient(fake)

	err := pub.PublishWithHeaders(
		context.Background(),
		"linkd_events",
		"tenant-1:fp-1",
		[]byte(`{"title":"CPU"}`),
		map[string]string{"event_source_id": "src_1", "bk_tenant_id": "tenant-1"},
	)
	if err != nil {
		t.Fatalf("PublishWithHeaders failed: %v", err)
	}

	if len(fake.records) != 1 {
		t.Fatalf("expected 1 record, got %d", len(fake.records))
	}
	rec := fake.records[0]
	if rec.Topic != "linkd_events" || string(rec.Key) != "tenant-1:fp-1" || string(rec.Value) != `{"title":"CPU"}` {
		t.Fatalf("unexpected record: topic=%q key=%q value=%q", rec.Topic, rec.Key, rec.Value)
	}
	// Headers 按 key 确定性排序。
	if len(rec.Headers) != 2 || rec.Headers[0].Key != "bk_tenant_id" || rec.Headers[1].Key != "event_source_id" {
		t.Fatalf("unexpected headers order: %+v", rec.Headers)
	}

	// 注入 broker 错误应返回错误链。
	brokerErr := errors.New("broker unavailable")
	fake.mu.Lock()
	fake.pubErr = brokerErr
	fake.mu.Unlock()
	if err := pub.Publish(context.Background(), "linkd_events", "tenant-1:fp-2", []byte(`{}`)); !errors.Is(err, brokerErr) {
		t.Fatalf("expected wrapped broker error, got %v", err)
	}

	// 优雅关闭：Flush + Close，且重复关闭幂等，关闭后拒绝发布。
	if err := pub.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := pub.Close(context.Background()); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if !fake.flushed || !fake.closed {
		t.Fatalf("expected Flush and Close to be invoked, flushed=%v closed=%v", fake.flushed, fake.closed)
	}
	if err := pub.Publish(context.Background(), "linkd_events", "tenant-1:fp-3", []byte(`{}`)); !errors.Is(err, ErrPublisherClosed) {
		t.Fatalf("expected ErrPublisherClosed after close, got %v", err)
	}
}

func TestKafkaPublisherConcurrentPublishAndClose(t *testing.T) {
	t.Parallel()

	fake := &fakeKafkaClient{}
	pub := newKafkaPublisherWithClient(fake)

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				err := pub.Publish(context.Background(), "linkd_events", "tenant-1:fp", []byte(`{}`))
				if err != nil && !errors.Is(err, ErrPublisherClosed) {
					t.Errorf("unexpected publish error: %v", err)
				}
			}
		}()
	}
	if err := pub.Close(context.Background()); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	wg.Wait()
}

func TestMemoryPublisherConcurrencyAndHook(t *testing.T) {
	t.Parallel()

	pub := NewMemoryPublisher()
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := pub.Publish(context.Background(), "topic-a", "k1", []byte(`{"ok":true}`)); err != nil {
				t.Errorf("publish failed: %v", err)
			}
		}()
	}
	wg.Wait()

	msgs := pub.Messages()
	if len(msgs) != 10 {
		t.Fatalf("expected 10 messages, got %d", len(msgs))
	}

	injectErr := errors.New("injected failure")
	pub.SetHook(func(context.Context, string, string, []byte) error {
		return injectErr
	})
	if err := pub.Publish(context.Background(), "topic-a", "k2", []byte(`{}`)); !errors.Is(err, injectErr) {
		t.Fatalf("expected injected error, got %v", err)
	}

	pub.Close()
	if err := pub.Publish(context.Background(), "topic-a", "k3", []byte(`{}`)); !errors.Is(err, ErrPublisherClosed) {
		t.Fatalf("expected ErrPublisherClosed, got %v", err)
	}
}
