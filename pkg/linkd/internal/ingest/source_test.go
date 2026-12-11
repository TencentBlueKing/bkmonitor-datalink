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

	"linkd/internal/kafkaclient"
)

func TestMemorySourceResolverCRUDAndIsolation(t *testing.T) {
	t.Parallel()

	resolver, err := NewMemorySourceResolver(SourceRoute{
		EventSourceID: "src_one",
		BKTenantID:    "tenant-1",
		Enabled:       true,
		Brokers:       []string{"127.0.0.1:9092"},
		Topic:         "linkd_one",
		Token:         "secret-val",
		Security: kafkaclient.SecurityConfig{
			Protocol: kafkaclient.SecurityProtocolSASLPlaintext,
			SASL: &kafkaclient.SASLConfig{
				Mechanism: kafkaclient.SASLMechanismPlain,
				Username:  "user",
				Password:  "pass-secret",
			},
		},
	})
	if err != nil {
		t.Fatalf("new resolver: %v", err)
	}

	got, err := resolver.Resolve(context.Background(), "src_one")
	if err != nil {
		t.Fatalf("resolve src_one: %v", err)
	}
	if got.BKTenantID != "tenant-1" || got.Topic != "linkd_one" || !got.Enabled {
		t.Fatalf("unexpected route: %+v", got)
	}

	// 修改返回副本不应污染内部状态。
	got.Brokers[0] = "mutated:9999"
	again, err := resolver.Resolve(context.Background(), "src_one")
	if err != nil {
		t.Fatalf("resolve again: %v", err)
	}
	if again.Brokers[0] != "127.0.0.1:9092" {
		t.Fatalf("internal brokers slice mutated: %v", again.Brokers)
	}

	redacted := again.Redacted()
	if redacted.Token != redactedToken || redacted.Security.SASL.Password != redactedToken {
		t.Fatalf("redacted route leaked secrets: %+v", redacted)
	}

	resolver.Delete("src_one")
	if _, err := resolver.Resolve(context.Background(), "src_one"); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("expected ErrSourceNotFound after delete, got %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := resolver.Resolve(ctx, "src_one"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestMemorySourceResolverValidationAndConcurrency(t *testing.T) {
	t.Parallel()

	if _, err := NewMemorySourceResolver(SourceRoute{
		EventSourceID: "bad source id",
		Topic:         "linkd_events",
	}); err == nil {
		t.Fatal("expected invalid event_source_id to fail")
	}
	if _, err := NewMemorySourceResolver(SourceRoute{
		EventSourceID: "src_ok",
		Topic:         "",
	}); err == nil {
		t.Fatal("expected empty topic to fail")
	}

	resolver, err := NewMemorySourceResolver()
	if err != nil {
		t.Fatalf("new empty resolver: %v", err)
	}

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			route := SourceRoute{
				EventSourceID:  "src_concurrent",
				BKTenantID:     "tenant-c",
				Enabled:        idx%2 == 0,
				Topic:          "linkd_concurrent",
				AllowAnonymous: true,
			}
			_ = resolver.Upsert(route)
			_, _ = resolver.Resolve(context.Background(), "src_concurrent")
		}(i)
	}
	wg.Wait()
}
