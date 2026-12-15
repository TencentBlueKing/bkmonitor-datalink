// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package assembly

import (
	"encoding/json"
	"strings"
	"testing"

	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/enrich"
	"linkd/internal/enrich/datasources"
)

// BenchmarkEnrichLoad 覆盖来源装配后的真实 test 处理器和结果解码，依赖无等待。
// 保留不同大小的原始数据，避免将同一字段的反复扫描淹没在 I/O 中。
func BenchmarkEnrichLoad(b *testing.B) {
	for _, tc := range []struct {
		name                string
		sourceBytes, grades int
	}{
		{"small", 0, 1}, {"large", 40 << 10, 1}, {"multi", 40 << 10, 3},
	} {
		b.Run(tc.name, func(b *testing.B) {
			source := config.EventSource{EventSourceID: "load", Enrich: config.EnrichConfig{Processors: []config.EnrichProcessorConfig{
				{Type: "test", Config: map[string]any{"fields": map[string]any{"region": "local", "owners": []string{"a", "b"}}}},
			}}}
			router, err := NewRouter([]config.EventSource{source}, enrich.Sources{Test: datasources.TestClient{}})
			if err != nil {
				b.Fatal(err)
			}
			event := baseCollectAlert(source.EventSourceID)
			if tc.sourceBytes != 0 {
				event.SourceRawData["payload"] = json.RawMessage(`{"message":"` + strings.Repeat("x", tc.sourceBytes) + `"}`)
			}
			if tc.grades > 1 {
				event.Evaluations = append(event.Evaluations, domain.EventEvaluation{Severity: "critical", Action: domain.EventActionTriggered}, domain.EventEvaluation{Severity: "info", Action: domain.EventActionResolved})
			}
			b.ReportAllocs()
			for b.Loop() {
				result, err := router.Enrich(b.Context(), enrich.Input{Event: event})
				if err != nil || result.Status != domain.EnrichStatusSucceeded || len(result.Data.Evaluations) != tc.grades {
					b.Fatalf("enrich status=%s: %v", result.Status, err)
				}
				for _, grade := range result.Data.Evaluations {
					if _, err := enrich.DecodePayload(grade.Data); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
