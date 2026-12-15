// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package allinone_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/enrich"
	"linkd/internal/taskdispatch"
	"linkd/internal/testkit/rawgen"
)

type enrichLoad struct {
	name       string
	datasource map[string]any
	reuse      bool
	status     domain.EnrichStatus
}

// 同一批混合生命周期经过真实 Cleaner 和 Lifecycle，只替换来源的丰富规则。
// 每组独占进程、来源、索引和队列，避免上组积压和活跃快照影响下组。
func TestAllInOneEnrichLoadE2E(t *testing.T) {
	if os.Getenv(e2eEnabledEnv) != "1" {
		t.Skipf("set %s=1 to run external-service E2E", e2eEnabledEnv)
	}
	root := repositoryRoot(t)
	binary := enrichBinary(t, root)
	direct := os.Getenv("LINKD_E2E_ENRICH_DIRECT") == "1"
	writeBatch := ""
	if direct {
		writeBatch = "elasticsearch_write_batch: {enabled: false}"
	}
	concurrency := enrichConcurrency(t, 32)
	slow := map[string]any{"calls": 2, "sleep_mean_milliseconds": 40}
	for _, load := range []enrichLoad{
		{"plain", nil, false, domain.EnrichStatusSucceeded},
		{"zero", map[string]any{}, false, domain.EnrichStatusSucceeded},
		{"slow", slow, false, domain.EnrichStatusSucceeded},
		{"reuse", slow, true, domain.EnrichStatusSucceeded},
		{"large", map[string]any{}, false, domain.EnrichStatusSucceeded},
		{"timeout", map[string]any{"sleep_mean_milliseconds": 100, "timeout_milliseconds": 5}, true, domain.EnrichStatusFailed},
		{"error", map[string]any{"calls": 3, "error_rate": 1}, true, domain.EnrichStatusPartial},
		{"multi", map[string]any{"calls": 2, "sleep_mean_milliseconds": 10}, true, domain.EnrichStatusSucceeded},
		{"hot", map[string]any{"sleep_mean_milliseconds": 10}, true, domain.EnrichStatusSucceeded},
		pacedLoad(),
		// 每条 Event 至少等待 1 秒，32 个并发槽位低于定速输入的独立 Event 速率。
		{"backlog", map[string]any{"calls": 2, "sleep_mean_milliseconds": 500}, false, domain.EnrichStatusSucceeded},
	} {
		t.Run(load.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			dataset := load.dataset(t)
			metrics := drillAddress(t)
			h := startDatasetProcess(ctx, t, root, binary, dataset.Config.EventSourceID, map[string]string{
				"{{TELEMETRY}}":             "telemetry: {metrics: {exporter: prometheus, prometheus: {listen_address: " + metrics + "}}}",
				"{{ENRICH}}":                load.sourceConfig(t),
				"{{LIFECYCLE_CONCURRENCY}}": strconv.Itoa(concurrency),
				"{{WRITE_BATCH}}":           writeBatch,
			})
			h.waitForPartitions(ctx, t, dataset.Config.EventSourceID)
			messages := datasetMessages(ctx, t, h.names.RawTopic, dataset)
			batch, interval := len(messages), time.Duration(0)
			if load.name == "paced" || load.name == "backlog" {
				batch, interval = 8, 200*time.Millisecond
			}
			peak := h.sendLoad(ctx, t, dataset, messages, batch, interval)
			h.waitForLoad(ctx, t, messages, len(dataset.Expected.SourceEventIDs), peak)
			events := loadEvents(ctx, t, h.es, h.names.EventIndex)
			assertEvents(t, events, dataset, load.status)
			alerts := waitForAlertsVisible(ctx, t, h.process, h.es, h.names.AlertIndex, dataset.Expected.Alerts)
			assertAlerts(t, alerts, dataset.Expected.Alerts)
			logs := waitForAlertLogsVisible(ctx, t, h.process, h.es, h.names.AlertLogIndex, dataset.Expected.OperationCounts)
			assertAlertLogs(t, logs, dataset.Expected.OperationCounts)
			reused := load.checkResults(t, events, alerts)
			snapshot := scrapeMetrics(ctx, t, metrics)
			attempts := metricSum(t, snapshot, "linkd_enrich_attempt_duration_seconds_count")
			if attempts == 0 {
				t.Fatal("no Enrich observations")
			}
			t.Logf("ENRICH_METRICS attempts=%.0f mean_ms=%.3f es_batches=%.0f es_operations=%.0f",
				attempts, 1000*metricSum(t, snapshot, "linkd_enrich_attempt_duration_seconds_sum")/attempts,
				metricSum(t, snapshot, "linkd_elasticsearch_write_batch_operations_count"),
				metricSum(t, snapshot, "linkd_elasticsearch_write_batch_operations_sum"))
			t.Logf("ENRICH_RESULT profile=%s concurrency=%d direct=%t input=%d events=%d alerts=%d logs=%d enrich=%s reused=%d %s",
				load.name, concurrency, direct, len(messages), len(events), len(alerts), len(logs), load.status, reused, loadTiming(t, events))
		})
	}
}

func enrichBinary(t *testing.T, root string) string {
	t.Helper()
	if binary := os.Getenv("LINKD_E2E_ENRICH_BINARY"); binary != "" {
		return binary
	}
	binary := filepath.Join(t.TempDir(), "linkd")
	buildLinkd(t, t.Context(), root, binary)
	return binary
}

func enrichConcurrency(t *testing.T, fallback int) int {
	t.Helper()
	value := os.Getenv("LINKD_E2E_ENRICH_CONCURRENCY")
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		t.Fatal("LINKD_E2E_ENRICH_CONCURRENCY must be a positive integer")
	}
	return n
}

func pacedLoad() enrichLoad {
	return enrichLoad{"paced", map[string]any{"calls": 2, "sleep_mean_milliseconds": 20, "sleep_stddev_milliseconds": 10, "sleep_max_milliseconds": 50}, false, domain.EnrichStatusSucceeded}
}

func (load enrichLoad) dataset(t *testing.T) rawgen.Dataset {
	t.Helper()
	cfg := rawgen.Config{
		Seed: 42, TenantCount: 4, MinUpdates: 1, MaxUpdates: 1, DuplicateRecords: 32, InvalidRecords: 4,
		Counts: map[rawgen.ScenarioType]int{rawgen.ScenarioActive: 32, rawgen.ScenarioCrossTenant: 24,
			rawgen.ScenarioRecovered: 32, rawgen.ScenarioClosed: 24, rawgen.ScenarioSeverityRotation: 16},
		StartTime: time.Now().UTC().Truncate(time.Second).Add(-time.Hour),
	}
	switch load.name {
	case "multi":
		cfg.Counts = map[rawgen.ScenarioType]int{rawgen.ScenarioMultilevel: 64}
	case "hot":
		// 单指纹更新数超过一次 drain 上限，队尾恢复必须落到同一告警。
		cfg.Counts = map[rawgen.ScenarioType]int{rawgen.ScenarioRecovered: 1}
		cfg.MinUpdates, cfg.MaxUpdates = 130, 130
	case "paced", "backlog":
		// 约一分钟的定速输入，包含重复投递和坏消息。
		for scenario := range cfg.Counts {
			cfg.Counts[scenario] *= 6
		}
		cfg.DuplicateRecords *= 6
		cfg.InvalidRecords *= 6
	}
	dataset, err := rawgen.Generate(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return dataset
}

func (load enrichLoad) sourceConfig(t *testing.T) string {
	t.Helper()
	if load.datasource == nil {
		return ""
	}
	fields := map[string]any{"region": "local", "owners": []string{"a", "b"}}
	if load.name == "large" {
		fields["context"] = map[string]any{"detail": strings.Repeat("x", 8192)}
	}
	processors := []config.EnrichProcessorConfig{{Type: "test", ReuseOnActive: load.reuse, Config: map[string]any{"fields": fields, "datasource": load.datasource}}}
	if load.status == domain.EnrichStatusPartial {
		// 注入确定错误后，后续独立的 fields 步骤仍应执行。
		var next config.EnrichProcessorConfig
		if err := json.Unmarshal([]byte(`{"type":"fields","config":{"rules":[{"id":"fallback","operations":[{"id":"mark","type":"assign","assignments":[{"target":"$.labels.fallback","value":{"literal":"ran"}}]}]}]}}`), &next); err != nil {
			t.Fatal(err)
		}
		processors = append(processors, next)
	}
	data, err := json.Marshal(config.EnrichConfig{Processors: processors})
	if err != nil {
		t.Fatal(err)
	}
	return "enrich: " + string(data)
}

// 新消费组从末尾读取。等实际分区分配完成再计时，避免启动期间漏读首批输入。
func (h datasetProcess) waitForPartitions(ctx context.Context, t *testing.T, source string) {
	t.Helper()
	cfg, err := config.Load(h.configPath, config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	client := taskdispatch.Client{URL: cfg.Dispatch.URL, JWTSecretKey: cfg.Dispatch.JWT.SecretKey, JWTUsername: cfg.Dispatch.JWT.Username}
	for {
		var state taskdispatch.State
		if err := client.Call(ctx, http.MethodGet, "/api/v1/runtime", nil, &state); err != nil {
			t.Fatal(err)
		}
		for _, task := range state.Tasks {
			if task.Source == source && task.Role == "cleaner" && task.Phase == "running" && len(task.Partitions) == e2eTopicPartitions {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("waiting for cleaner partitions", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type signalPeak struct{ lag, pending int64 }

func (p *signalPeak) sample(ctx context.Context, t *testing.T, h datasetProcess) {
	t.Helper()
	groups, err := h.redis.XInfoGroups(ctx, h.names.SignalStream).Result()
	if err != nil || len(groups) != 1 || groups[0].Lag < 0 {
		t.Fatalf("signal groups: %v %v", groups, err)
	}
	p.lag = max(p.lag, groups[0].Lag)
	p.pending = max(p.pending, groups[0].Pending)
}

func (h datasetProcess) sendLoad(ctx context.Context, t *testing.T, dataset rawgen.Dataset, messages []*kgo.Record, size int, interval time.Duration) signalPeak {
	t.Helper()
	var peak signalPeak
	// Kafka 时间是 received_at 的来源。重投即使跨批也沿用原消息时间和身份。
	stamps := make(map[string]time.Time)
	start := time.Now()
	var nextSample time.Time
	var maxLate time.Duration
	for i := 0; i < len(messages); i += size {
		if interval > 0 {
			// 按绝对时刻发批，避免把每次 Kafka 确认耗时累加进发送周期。
			due := start.Add(time.Duration(i/size) * interval)
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(time.Until(due)):
			}
			maxLate = max(maxLate, time.Since(due))
		}
		end := min(i+size, len(messages))
		now := time.Now().UTC().Truncate(time.Millisecond)
		for j := i; j < end; j++ {
			r := &dataset.Records[j]
			at := now
			if r.Valid {
				if first, ok := stamps[r.SourceEventID]; ok {
					at = first
				} else {
					stamps[r.SourceEventID] = now
				}
			}
			r.KafkaTimestamp, messages[j].Timestamp = at, at
		}
		if err := h.kafka.ProduceSync(ctx, messages[i:end]...).FirstErr(); err != nil {
			t.Fatal(err)
		}
		if interval > 0 && (interval >= 200*time.Millisecond || !now.Before(nextSample)) {
			peak.sample(ctx, t, h)
			nextSample = now.Add(200 * time.Millisecond)
		}
	}
	if interval > 0 {
		elapsed := time.Since(start)
		t.Logf("ENRICH_INPUT count=%d ack_s=%.3f ack_eps=%.2f max_late_ms=%.2f", len(messages), elapsed.Seconds(), float64(len(messages))/elapsed.Seconds(), float64(maxLate)/float64(time.Millisecond))
	}
	return peak
}

// 只轮询计数，避免反复拉取大 payload 干扰测量。Kafka 以生产者实际确认的分区末位为准，包含坏消息和重投。
func (h datasetProcess) waitForLoad(ctx context.Context, t *testing.T, messages []*kgo.Record, want int, peak signalPeak) {
	t.Helper()
	ends := map[int32]int64{}
	for _, m := range messages {
		ends[m.Partition] = max(ends[m.Partition], m.Offset+1)
	}
	request := kmsg.NewPtrOffsetFetchRequest()
	request.Group = h.names.CleanerGroup
	request.Topics = []kmsg.OffsetFetchRequestTopic{{Topic: h.names.RawTopic, Partitions: slices.Sorted(maps.Keys(ends))}}
	for poll := 0; ; poll++ {
		if exited, err := h.process.checkExited(); exited {
			t.Fatalf("all-in-one exited during load: %v", err)
		}
		offsets, err := request.RequestWith(ctx, h.kafka)
		if err != nil {
			t.Fatal(err)
		}
		var committed int64
		for _, topic := range offsets.Topics {
			for _, p := range topic.Partitions {
				if p.ErrorCode != 0 {
					continue
				}
				committed += max(0, p.Offset)
				if p.Offset == ends[p.Partition] {
					delete(ends, p.Partition)
				}
			}
		}
		peak.sample(ctx, t, h)
		if poll == 0 {
			// 每轮使用从零开始的独立空 topic，未提交过的分区 offset 为 -1。
			t.Logf("Kafka uncommitted after input=%d", int64(len(messages))-committed)
		}
		var count struct {
			Count int `json:"count"`
		}
		if _, err := h.es.do(ctx, http.MethodPost, "/"+h.names.EventIndex+"/_count", []byte(`{"query":{"exists":{"field":"processing.processed_at"}}}`), &count); err != nil {
			t.Fatal(err)
		}
		if len(ends) == 0 && count.Count >= want {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("load did not drain: processed=%d/%d outstanding offsets=%v signal peak=%+v", count.Count, want, ends, peak)
		case <-time.After(200 * time.Millisecond):
		}
	}
	waitForRedisDrain(ctx, t, h.redis, h.names)
	t.Logf("signal sampled peak lag=%d pending=%d", peak.lag, peak.pending)
}

func (load enrichLoad) checkResults(t *testing.T, events []storedEventView, alerts []domain.Alert) int {
	t.Helper()
	byID := make(map[string]domain.Alert, len(alerts))
	openings := map[string]domain.Alert{}
	for _, a := range alerts {
		byID[a.AlertID] = a
		openings[a.TriggerEventID] = a
	}
	reused := 0
	for _, stored := range events {
		e := stored.Event
		if a, ok := openings[e.EventID]; ok {
			result, found := e.ForSeverity(a.EnrichSeverity)
			if !found || a.EnrichSeverity != a.Severity {
				t.Fatalf("incorrect opening grade for %s", a.AlertID)
			}
			// ES 局部更新和完整写入可能改变对象键顺序，按规范化后的内容比较。
			alertData, err := a.Enrich.Normalize()
			if err != nil {
				t.Fatal(err)
			}
			eventData, err := result.Data.Normalize()
			if err != nil {
				t.Fatal(err)
			}
			if a.BKTenantID != e.BKTenantID || a.Fingerprint != e.Fingerprint || a.EnrichStatus != result.Status || !slices.Equal(alertData["processors"], eventData["processors"]) {
				t.Fatalf("opening snapshot mismatch: alert=%s event=%s", a.AlertID, e.EventID)
			}
			delete(openings, e.EventID)
		}
		_, closeAll := e.ForSeverity(domain.SeverityAll)
		if closeAll && len(e.RelatedAlertIDs) != 2 {
			t.Fatalf("reopen must link both alerts: %s", e.EventID)
		}
		for _, result := range e.Enrich.Evaluations {
			payload, err := enrich.DecodePayload(result.Data)
			if err != nil {
				t.Fatal(err)
			}
			if load.datasource == nil {
				if len(payload.Processors) != 0 {
					t.Fatal("unexpected processors")
				}
				continue
			}
			if len(payload.Processors) == 0 {
				t.Fatalf("missing processors for %s", e.EventID)
			}
			step := payload.Processors[0]["test"]
			if load.status == domain.EnrichStatusSucceeded {
				if step.Status != domain.EnrichStatusSucceeded || string(step.Value["region"]) != `"local"` || string(step.Value["owners"]) != `["a","b"]` {
					t.Fatalf("missing simulated output for %s", e.EventID)
				}
				if load.name == "large" && len(step.Value["context"]) < 8192 {
					t.Fatal("truncated context")
				}
			} else {
				if step.Status != domain.EnrichStatusFailed || len(step.Patches) != 0 || len(step.Diagnostics) == 0 {
					t.Fatalf("failure not isolated for %s", e.EventID)
				}
				if load.status == domain.EnrichStatusPartial && (len(payload.Processors) != 2 || string(payload.Processors[1]["fields"].Value["fallback"]) != `"ran"`) {
					t.Fatalf("missing fallback for %s", e.EventID)
				}
			}
			// 全级关闭即使同时触发同一等级，也应使用新的丰富结果。
			wantReuse := ""
			for _, id := range e.RelatedAlertIDs {
				a, ok := byID[id]
				if !ok || a.BKTenantID != e.BKTenantID || a.Fingerprint != e.Fingerprint {
					t.Fatalf("wrong alert %s on %s", id, e.EventID)
				}
				if load.reuse && !closeAll && a.TriggerEventID != e.EventID && a.EnrichSeverity == result.Severity && a.EnrichStatus == domain.EnrichStatusSucceeded {
					wantReuse = id
				}
			}
			if step.ReusedFromAlertID != wantReuse {
				t.Fatalf("Event %s reused %q want %q", e.EventID, step.ReusedFromAlertID, wantReuse)
			}
			if wantReuse != "" {
				reused++
			}
		}
	}
	if len(openings) != 0 {
		t.Fatalf("missing %d opening Events", len(openings))
	}
	return reused
}

// processed_at 取自最终结果提交前。按独立 Event 统计，排除 ES 搜索刷新和测试读取耗时。
func loadTiming(t *testing.T, events []storedEventView) string {
	t.Helper()
	latencies := make([]time.Duration, 0, len(events))
	var first, last time.Time
	for _, e := range events {
		received, processed := e.Event.ReceivedAt, e.Processing.ProcessedAt
		if processed == nil || received.IsZero() || processed.Before(received) {
			t.Fatalf("missing or reversed timestamps for %s", e.Event.EventID)
		}
		if first.IsZero() || received.Before(first) {
			first = received
		}
		if processed.After(last) {
			last = *processed
		}
		latencies = append(latencies, processed.Sub(received))
	}
	return latencySummary(t, last.Sub(first), latencies)
}

func latencySummary(t *testing.T, window time.Duration, latencies []time.Duration) string {
	t.Helper()
	if window <= 0 {
		t.Fatal("empty processing window")
	}
	slices.Sort(latencies)
	n := len(latencies)
	over10s := n - sort.Search(n, func(i int) bool { return latencies[i] > 10*time.Second })
	ms := func(p int) float64 { return float64(latencies[(p*n-1)/100]) / float64(time.Millisecond) }
	return fmt.Sprintf("window_s=%.3f events_s=%.2f p50_ms=%.2f p95_ms=%.2f p99_ms=%.2f max_ms=%.2f over_10s=%d", window.Seconds(), float64(n)/window.Seconds(), ms(50), ms(95), ms(99), ms(100), over10s)
}

func TestLoadTimingUsesEachArrivalAndLatestCompletion(t *testing.T) {
	at := time.Unix(100, 0)
	var events []storedEventView
	// 到达和完成顺序相反，恰好 10 秒不计超时。100 个样本的 P99 取第 99 个。
	for i := 100; i >= 1; i-- {
		received := at.Add(time.Duration(100-i) * time.Millisecond)
		done := received.Add(time.Duration(i+1) * 100 * time.Millisecond)
		var e storedEventView
		e.Event.ReceivedAt = received
		e.Processing.ProcessedAt = &done
		events = append(events, e)
	}
	want := "window_s=10.100 events_s=9.90 p50_ms=5100.00 p95_ms=9600.00 p99_ms=10000.00 max_ms=10100.00 over_10s=1"
	if got := loadTiming(t, events); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
