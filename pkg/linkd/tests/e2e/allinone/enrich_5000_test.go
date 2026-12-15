// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package allinone_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"linkd/internal/domain"
	"linkd/internal/enrich"
	"linkd/internal/store"
	"linkd/internal/testkit/rawgen"
)

// TestAllInOneEnrich5000E2E 使用独立的开关，避免常规 E2E 意外向本地依赖发送高负载。
// 每 20 ms 发送 100 条独立 Event，不以坏消息或重投凑足输入速率。
func TestAllInOneEnrich5000E2E(t *testing.T) {
	if os.Getenv(e2eEnabledEnv) != "1" || os.Getenv("LINKD_E2E_5K_SECONDS") == "" {
		t.Skip("set LINKD_E2E=1 and LINKD_E2E_5K_SECONDS to run the 5000/s load")
	}
	seconds, err := strconv.Atoi(os.Getenv("LINKD_E2E_5K_SECONDS"))
	if err != nil || seconds < 1 || seconds > 60 {
		t.Fatal("LINKD_E2E_5K_SECONDS must be 1..60 (up to 300000 prebuilt messages)")
	}
	root := repositoryRoot(t)
	binary := enrichBinary(t, root)
	concurrency := enrichConcurrency(t, 256)
	for _, load := range []enrichLoad{
		{"zero", map[string]any{}, false, domain.EnrichStatusSucceeded},
		pacedLoad(),
	} {
		t.Run(load.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
			defer cancel()
			dataset := fiveKDataset(t, seconds)
			metrics := drillAddress(t)
			h := startDatasetProcess(ctx, t, root, binary, dataset.Config.EventSourceID, map[string]string{
				"{{TELEMETRY}}":             "telemetry: {metrics: {exporter: prometheus, prometheus: {listen_address: " + metrics + "}}}",
				"{{ENRICH}}":                load.sourceConfig(t),
				"{{LIFECYCLE_CONCURRENCY}}": strconv.Itoa(concurrency),
				"{{SIGNAL_INFLIGHT}}":       strconv.Itoa(max(64, concurrency)),
				"{{MAILBOX_HIGH}}":          "2048",
				"{{MAILBOX_LOW}}":           "1024",
			})
			messages := datasetMessages(ctx, t, h.names.RawTopic, dataset)
			h.waitForPartitions(ctx, t, dataset.Config.EventSourceID)
			peak := h.sendLoad(ctx, t, dataset, messages, 100, 20*time.Millisecond)
			sent := time.Now()
			h.waitForLoad(ctx, t, messages, len(messages), peak)
			drained := time.Since(sent)
			snapshot := scrapeMetrics(ctx, t, metrics)
			attempts := metricSum(t, snapshot, "linkd_enrich_attempt_duration_seconds_count")
			if attempts == 0 {
				t.Fatal("no Enrich observations")
			}
			t.Logf("ENRICH_5K profile=%s concurrency=%d drain_s=%.3f attempts=%.0f mean_ms=%.3f es_batches=%.0f es_operations=%.0f",
				load.name, concurrency, drained.Seconds(), attempts, 1000*metricSum(t, snapshot, "linkd_enrich_attempt_duration_seconds_sum")/attempts,
				metricSum(t, snapshot, "linkd_elasticsearch_write_batch_operations_count"),
				metricSum(t, snapshot, "linkd_elasticsearch_write_batch_operations_sum"))
			h.checkFiveK(ctx, t, dataset, sent)
		})
	}
}

func fiveKDataset(t *testing.T, seconds int) rawgen.Dataset {
	t.Helper()
	// rawgen 的发生时间每条递增 1 秒，预留完整跨度。到达时间由真实投递批次重写。
	data, err := rawgen.Generate(rawgen.Config{
		Seed: 42, TenantCount: 4, MinUpdates: 1, MaxUpdates: 1,
		StartTime: time.Now().UTC().Truncate(time.Second).Add(-time.Duration(5000*seconds+2) * time.Second),
		Counts: map[rawgen.ScenarioType]int{
			rawgen.ScenarioActive: 500 * seconds, rawgen.ScenarioCrossTenant: 250 * seconds,
			rawgen.ScenarioRecovered: 500 * seconds, rawgen.ScenarioClosed: 500 * seconds,
			rawgen.ScenarioSeverityRotation: 200 * seconds,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestFiveKInput(t *testing.T) {
	d := fiveKDataset(t, 1)
	if len(d.Records) != 5000 || len(d.Expected.EventStates) != 5000 || len(d.Expected.Alerts) != 2400 {
		t.Fatalf("input=%d unique=%d alerts=%d", len(d.Records), len(d.Expected.EventStates), len(d.Expected.Alerts))
	}
}

// 只在确认 Kafka、Signal、Mailbox 已排空后刷新并分页读取，避免把搜索刷新和对账成本计入处理时间。
// 每页只读必要字段，排序键在本次数据集中唯一，无需放宽 ES 结果窗口或 HTTP 读取上限。
func scanLoadRows[T any](ctx context.Context, t *testing.T, es *elasticsearchClient, index, key string, fields []string, visit func(T)) {
	t.Helper()
	query := map[string]any{"size": 1000, "sort": []string{key}, "_source": fields}
	for {
		raw, err := json.Marshal(query)
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			TimedOut bool `json:"timed_out"`
			Shards   struct {
				Failed int `json:"failed"`
			} `json:"_shards"`
			Hits struct {
				Hits []struct {
					Source T        `json:"_source"`
					Sort   []string `json:"sort"`
				} `json:"hits"`
			} `json:"hits"`
		}
		if _, err := es.do(ctx, http.MethodPost, "/"+index+"/_search", raw, &page); err != nil {
			t.Fatal(err)
		}
		if page.TimedOut || page.Shards.Failed != 0 {
			t.Fatalf("incomplete page for %s", index)
		}
		hits := page.Hits.Hits
		for i := range hits {
			visit(hits[i].Source)
		}
		if len(hits) < 1000 {
			return
		}
		query["search_after"] = hits[len(hits)-1].Sort
	}
}

func (h datasetProcess) checkFiveK(ctx context.Context, t *testing.T, data rawgen.Dataset, sent time.Time) {
	t.Helper()
	if _, err := h.es.do(ctx, http.MethodPost, "/"+h.names.AlertIndex+","+h.names.AlertLogIndex+"/_refresh", nil, nil); err != nil {
		t.Fatal(err)
	}
	type eventRow struct {
		domain.Event
		Processing store.EventProcessing `json:"processing"`
	}
	var last time.Time
	finished := 0
	latencies := make([]time.Duration, 0, len(data.Records))
	scanLoadRows(ctx, t, h.es, h.names.EventIndex, "source_event_id", []string{
		"source_event_id", "received_at", "bk_tenant_id", "fingerprint", "related_alert_ids", "enrich_status", "enrich",
		"processing.state", "processing.reason_code", "processing.processed_at",
	}, func(e eventRow) {
		// 该组没有重投和坏消息，rawgen 的定宽 ID 与输入顺序一一对应。
		if len(latencies) >= len(data.Records) {
			t.Fatal("unexpected extra Event")
		}
		r := data.Records[len(latencies)]
		done := e.Processing.ProcessedAt
		if e.SourceEventID != r.SourceEventID || e.BKTenantID != r.BKTenantID || e.Fingerprint != r.KafkaKey || !e.ReceivedAt.Equal(r.KafkaTimestamp) ||
			e.Processing.State != data.Expected.EventStates[r.SourceEventID] || e.Processing.ReasonCode != data.Expected.EventReasons[r.SourceEventID] ||
			done == nil || done.Before(e.ReceivedAt) || len(e.RelatedAlertIDs) == 0 || e.EnrichStatus != domain.EnrichStatusSucceeded || len(e.Enrich.Evaluations) != 1 {
			t.Fatalf("unexpected Event %s want %s: state=%s reason=%s enrich=%s", e.SourceEventID, r.SourceEventID, e.Processing.State, e.Processing.ReasonCode, e.EnrichStatus)
		}
		payload, err := enrich.DecodePayload(e.Enrich.Evaluations[0].Data)
		if err != nil || len(payload.Processors) != 1 || string(payload.Processors[0]["test"].Value["region"]) != `"local"` {
			t.Fatalf("missing test output on %s: %v", e.SourceEventID, err)
		}
		if !done.After(sent) {
			finished++
		}
		if done.After(last) {
			last = *done
		}
		latencies = append(latencies, done.Sub(e.ReceivedAt))
	})
	if len(latencies) != len(data.Records) {
		t.Fatalf("processed %d/%d", len(latencies), len(data.Records))
	}
	want := make(map[rawgen.ExpectedAlert]int, len(data.Expected.Alerts))
	for _, item := range data.Expected.Alerts {
		want[item] += item.Count
	}
	scanLoadRows(ctx, t, h.es, h.names.AlertIndex, "alert_id", []string{"bk_tenant_id", "fingerprint", "severity", "status", "enrich_status"}, func(a domain.Alert) {
		key := rawgen.ExpectedAlert{BKTenantID: a.BKTenantID, Fingerprint: a.Fingerprint, Severity: a.Severity, Status: a.Status, Count: 1}
		if want[key] == 0 || a.EnrichStatus != domain.EnrichStatusSucceeded {
			t.Fatalf("unexpected alert: %+v enrich=%s", key, a.EnrichStatus)
		}
		delete(want, key)
	})
	if len(want) != 0 {
		t.Fatalf("missing %d alerts", len(want))
	}
	counts := map[domain.OperationKind]int{}
	logs := 0
	scanLoadRows(ctx, t, h.es, h.names.AlertLogIndex, "log_id", []string{"operation_kind"}, func(l domain.AlertLog) {
		counts[l.OperationKind]++
		logs++
	})
	if !maps.Equal(counts, data.Expected.OperationCounts) {
		t.Fatalf("operation counts=%v want=%v", counts, data.Expected.OperationCounts)
	}
	t.Logf("ENRICH_5K_RESULT events=%d alerts=%d logs=%d finished_at_input_end=%d tail_s=%.3f %s",
		len(latencies), len(data.Expected.Alerts), logs, finished, last.Sub(sent).Seconds(), latencySummary(t, last.Sub(data.Records[0].KafkaTimestamp), latencies))
}
