// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.sink.victoriametrics;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import com.google.protobuf.CodedInputStream;
import com.sun.net.httpserver.HttpServer;
import com.tencent.bk.bkmonitor.rum.RumJobConfig;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.ArrayList;
import java.util.Base64;
import java.util.Collections;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;
import org.apache.flink.api.connector.sink2.SinkWriter;
import org.apache.flink.metrics.Counter;
import org.apache.flink.metrics.Gauge;
import org.apache.flink.metrics.Histogram;
import org.apache.flink.metrics.groups.UnregisteredMetricsGroup;
import org.apache.flink.util.ParameterTool;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.xerial.snappy.Snappy;

class VictoriaMetricsSinkTest {

  private static final long FIXED_NOW_MS = 1_750_000_000_000L;

  private HttpServer server;
  private final List<String> receivedMethods = Collections.synchronizedList(new ArrayList<>());
  private final List<List<DecodedTimeSeries>> receivedBatches =
      Collections.synchronizedList(new ArrayList<>());
  private final List<Integer> receivedRawByteLengths =
      Collections.synchronizedList(new ArrayList<>());
  private final List<String> receivedAuthHeaders = Collections.synchronizedList(new ArrayList<>());
  private final List<String> receivedBkTokens = Collections.synchronizedList(new ArrayList<>());
  private final List<String> receivedContentTypes = Collections.synchronizedList(new ArrayList<>());
  private final List<String> receivedEncodings = Collections.synchronizedList(new ArrayList<>());
  private final List<String> receivedVersions = Collections.synchronizedList(new ArrayList<>());
  private final List<String> receivedQueries = Collections.synchronizedList(new ArrayList<>());
  private final AtomicInteger statusToReturn = new AtomicInteger(200);
  private final AtomicInteger failFirstAttempts = new AtomicInteger(0);
  private final AtomicInteger maxAcceptedBytes = new AtomicInteger(Integer.MAX_VALUE);
  private final AtomicInteger requestCount = new AtomicInteger(0);
  private volatile String retryAfterHeader;

  @BeforeEach
  void startServer() throws IOException {
    receivedMethods.clear();
    receivedBatches.clear();
    receivedRawByteLengths.clear();
    receivedAuthHeaders.clear();
    receivedBkTokens.clear();
    receivedContentTypes.clear();
    receivedEncodings.clear();
    receivedVersions.clear();
    receivedQueries.clear();
    statusToReturn.set(200);
    failFirstAttempts.set(0);
    maxAcceptedBytes.set(Integer.MAX_VALUE);
    requestCount.set(0);
    retryAfterHeader = null;

    server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
    server.createContext(
        "/prometheus/write",
        exchange -> {
          int attempt = requestCount.incrementAndGet();
          receivedMethods.add(exchange.getRequestMethod());
          receivedQueries.add(exchange.getRequestURI().getRawQuery());
          receivedContentTypes.add(exchange.getRequestHeaders().getFirst("Content-Type"));
          receivedEncodings.add(exchange.getRequestHeaders().getFirst("Content-Encoding"));
          receivedVersions.add(
              exchange.getRequestHeaders().getFirst("X-Prometheus-Remote-Write-Version"));
          receivedAuthHeaders.add(exchange.getRequestHeaders().getFirst("Authorization"));
          receivedBkTokens.add(exchange.getRequestHeaders().getFirst("X-BK-TOKEN"));

          byte[] rawBytes = exchange.getRequestBody().readAllBytes();
          if (rawBytes.length > maxAcceptedBytes.get()) {
            byte[] err = "payload too large".getBytes(StandardCharsets.UTF_8);
            exchange.sendResponseHeaders(413, err.length);
            exchange.getResponseBody().write(err);
            exchange.close();
            return;
          }

          int status = attempt <= failFirstAttempts.get() ? statusToReturn.get() : 200;
          if (status == 200) {
            receivedRawByteLengths.add(rawBytes.length);
            byte[] uncompressed = Snappy.uncompress(rawBytes);
            receivedBatches.add(decodeWriteRequest(uncompressed));
            exchange.sendResponseHeaders(200, -1);
          } else {
            if (retryAfterHeader != null) {
              exchange.getResponseHeaders().set("Retry-After", retryAfterHeader);
            }
            byte[] err = ("error-" + status).getBytes(StandardCharsets.UTF_8);
            exchange.sendResponseHeaders(status, err.length);
            exchange.getResponseBody().write(err);
          }
          exchange.close();
        });
    server.start();
  }

  @AfterEach
  void stopServer() {
    if (server != null) {
      server.stop(0);
    }
  }

  @Test
  void encodesProtobufTimeSeriesWithSortedLabelsTruncationAndResultTableId() throws Exception {
    Map<String, String> labelMap = new LinkedHashMap<>();
    labelMap.put("bk_biz_id", "100");
    labelMap.put("app_name", "web\"a\nb");
    labelMap.put("empty_label", "");
    labelMap.put("bad-label", "ignored");
    labelMap.put("url_template", "abcdefghij");
    labelMap.put("__name__", "should_not_override");

    MetricSample sample = new MetricSample("api_request_count", labelMap, 42.5, FIXED_NOW_MS);
    byte[] entry = VictoriaMetricsSink.encodeTimeSeriesEntry(sample, "2_rum_metrics", 5, null);
    assertThat(entry).isNotNull();

    List<DecodedTimeSeries> decoded = decodeWriteRequest(entry);
    assertThat(decoded).hasSize(1);
    DecodedTimeSeries ts = decoded.get(0);
    assertThat(new ArrayList<>(ts.labels.keySet()))
        .containsExactly("__name__", "app_name", "bk_biz_id", "result_table_id", "url_template");
    assertThat(ts.labels.get("__name__")).isEqualTo("api_request_count");
    assertThat(ts.labels.get("app_name")).isEqualTo("web\"a");
    assertThat(ts.labels.get("bk_biz_id")).isEqualTo("100");
    assertThat(ts.labels.get("result_table_id")).isEqualTo("2_rum");
    assertThat(ts.labels.get("url_template")).isEqualTo("abcde");
    assertThat(ts.value).isEqualTo(42.5);
    assertThat(ts.timestampMs).isEqualTo(FIXED_NOW_MS);
  }

  @Test
  void batchesSnappyCompressedWriteRequestsAndSendsBkTokenWithBasicAuth() throws Exception {
    Map<String, String> params = baseParams();
    params.put("sink.vm.result-table-id", "2_rum_metrics");
    params.put("sink.vm.token", "bk-secret-token");
    params.put("sink.vm.batch.max-size", "2");
    params.put("sink.vm.username", "vmuser");
    params.put("sink.vm.password", "vmpass");

    VictoriaMetricsSink sink =
        new VictoriaMetricsSink(
            RumJobConfig.from(ParameterTool.fromMap(params)).victoriaMetrics());

    try (SinkWriter<MetricSample> writer = sink.newWriter(null, null, () -> FIXED_NOW_MS)) {
      writer.write(
          new MetricSample("api_request_count", labels("100", "app-a"), 10, FIXED_NOW_MS), null);
      assertThat(receivedBatches).isEmpty();

      writer.write(
          new MetricSample("api_error_count", labels("100", "app-a"), 2.5, FIXED_NOW_MS), null);
      assertThat(receivedBatches).hasSize(1);
      assertThat(receivedBatches.get(0)).hasSize(2);
      assertThat(receivedBatches.get(0).get(0).labels.get("__name__"))
          .isEqualTo("api_request_count");
      assertThat(receivedBatches.get(0).get(0).labels.get("result_table_id"))
          .isEqualTo("2_rum_metrics");
      assertThat(receivedBatches.get(0).get(0).value).isEqualTo(10.0);
      assertThat(receivedBatches.get(0).get(1).labels.get("__name__"))
          .isEqualTo("api_error_count");
      assertThat(receivedBatches.get(0).get(1).value).isEqualTo(2.5);

      writer.write(
          new MetricSample("api_request_count", labels("200", "app-c"), 5, FIXED_NOW_MS + 60_000L),
          null);
      writer.flush(false);
      assertThat(receivedBatches).hasSize(2);
      assertThat(receivedBatches.get(1)).hasSize(1);
      assertThat(receivedBatches.get(1).get(0).timestampMs).isEqualTo(FIXED_NOW_MS + 60_000L);
    }

    assertThat(receivedMethods).containsOnly("POST");
    assertThat(receivedContentTypes).containsOnly(VictoriaMetricsSink.REMOTE_WRITE_CONTENT_TYPE);
    assertThat(receivedEncodings).containsOnly(VictoriaMetricsSink.REMOTE_WRITE_CONTENT_ENCODING);
    assertThat(receivedVersions).containsOnly(VictoriaMetricsSink.REMOTE_WRITE_VERSION);
    assertThat(receivedQueries).containsOnly((String) null);
    assertThat(receivedBkTokens).containsOnly("bk-secret-token");
    String expectedAuth =
        "Basic "
            + Base64.getEncoder()
                .encodeToString("vmuser:vmpass".getBytes(StandardCharsets.UTF_8));
    assertThat(receivedAuthHeaders).containsOnly(expectedAuth);
  }

  @Test
  void dropsOutOfRangeTimestampsWhenTimestampCheckEnabled() throws Exception {
    Map<String, String> params = baseParams();
    params.put("sink.vm.batch.max-size", "1");

    VictoriaMetricsSink sink =
        new VictoriaMetricsSink(
            RumJobConfig.from(ParameterTool.fromMap(params)).victoriaMetrics());

    long tooOld = FIXED_NOW_MS - Duration.ofDays(8).toMillis();
    long tooFuture = FIXED_NOW_MS + Duration.ofDays(2).toMillis();

    try (SinkWriter<MetricSample> writer = sink.newWriter(null, null, () -> FIXED_NOW_MS)) {
      writer.write(new MetricSample("api_request_count", labels("100", "old"), 1, tooOld), null);
      writer.write(
          new MetricSample("api_request_count", labels("100", "future"), 1, tooFuture), null);
      writer.write(
          new MetricSample("api_request_count", labels("100", "ok"), 3, FIXED_NOW_MS), null);
    }

    assertThat(receivedBatches).hasSize(1);
    assertThat(receivedBatches.get(0)).hasSize(1);
    assertThat(receivedBatches.get(0).get(0).labels.get("app_name")).isEqualTo("ok");
    assertThat(receivedBatches.get(0).get(0).value).isEqualTo(3.0);
    assertThat(receivedBkTokens).containsOnly((String) null);
  }

  @Test
  void retriesOnTransientServerErrorAndSendsBearerAndBkToken() throws Exception {
    statusToReturn.set(503);
    failFirstAttempts.set(2);

    Map<String, String> params = baseParams();
    params.put("sink.vm.batch.max-size", "1");
    params.put("sink.vm.bearer-token", "secret-token");
    params.put("sink.vm.token", "bk-token-123");
    params.put("sink.vm.max-retries", "3");
    params.put("sink.vm.retry-delay-ms", "10");

    VictoriaMetricsSink sink =
        new VictoriaMetricsSink(
            RumJobConfig.from(ParameterTool.fromMap(params)).victoriaMetrics());

    try (SinkWriter<MetricSample> writer = sink.newWriter(null, null, () -> FIXED_NOW_MS)) {
      writer.write(
          new MetricSample("api_request_count", labels("100", "app-a"), 7, FIXED_NOW_MS), null);
    }

    assertThat(requestCount.get()).isEqualTo(3);
    assertThat(receivedAuthHeaders).containsOnly("Bearer secret-token");
    assertThat(receivedBkTokens).containsOnly("bk-token-123");
  }

  @Test
  void doesNotRetryOnClientError() {
    statusToReturn.set(400);
    failFirstAttempts.set(5);

    Map<String, String> params = baseParams();
    params.put("sink.vm.batch.max-size", "1");
    params.put("sink.vm.max-retries", "3");
    params.put("sink.vm.retry-delay-ms", "10");

    VictoriaMetricsSink sink =
        new VictoriaMetricsSink(
            RumJobConfig.from(ParameterTool.fromMap(params)).victoriaMetrics());

    SinkWriter<MetricSample> writer = sink.newWriter(null, null, () -> FIXED_NOW_MS);
    assertThatThrownBy(
            () ->
                writer.write(
                    new MetricSample("api_request_count", labels("100", "app-a"), 7, FIXED_NOW_MS),
                    null))
        .isInstanceOf(IOException.class)
        .hasMessageContaining("HTTP 400");
    assertThat(requestCount.get()).isEqualTo(1);
  }

  @Test
  void splitsRequestsWhenPayloadExceedsBatchMaxBytes() throws Exception {
    MetricSample s1 = new MetricSample("api_request_count", labels("100", "app-1"), 1, FIXED_NOW_MS);
    MetricSample s2 = new MetricSample("api_request_count", labels("100", "app-2"), 2, FIXED_NOW_MS);
    MetricSample s3 = new MetricSample("api_request_count", labels("100", "app-3"), 3, FIXED_NOW_MS);
    int singleEntryBytes = VictoriaMetricsSink.encodeTimeSeriesEntry(s1, null).length;
    int maxBytes = singleEntryBytes * 2;

    Map<String, String> params = baseParams();
    params.put("sink.vm.batch.max-size", "100");
    params.put("sink.vm.batch.max-bytes", Integer.toString(maxBytes));

    VictoriaMetricsSink sink =
        new VictoriaMetricsSink(
            RumJobConfig.from(ParameterTool.fromMap(params)).victoriaMetrics());

    try (SinkWriter<MetricSample> writer = sink.newWriter(null, null, () -> FIXED_NOW_MS)) {
      writer.write(s1, null);
      assertThat(receivedBatches).isEmpty();

      writer.write(s2, null);
      assertThat(receivedBatches).hasSize(1);

      writer.write(s3, null);
    }

    assertThat(receivedBatches).hasSize(2);
    assertThat(receivedRawByteLengths)
        .allSatisfy(len -> assertThat(len).isLessThanOrEqualTo(maxBytes));
    assertThat(receivedBatches.get(0)).hasSize(2);
    assertThat(receivedBatches.get(1)).hasSize(1);
    assertThat(receivedBatches.get(1).get(0).labels.get("app_name")).isEqualTo("app-3");
  }

  @Test
  void splitsBatchAutomaticallyOnHttp413PayloadTooLarge() throws Exception {
    MetricSample s1 = new MetricSample("api_request_count", labels("100", "app-alpha"), 1, FIXED_NOW_MS);
    MetricSample s2 = new MetricSample("api_request_count", labels("100", "app-beta"), 2, FIXED_NOW_MS);
    MetricSample s3 = new MetricSample("api_request_count", labels("100", "app-gamma"), 3, FIXED_NOW_MS);
    MetricSample s4 = new MetricSample("api_request_count", labels("100", "app-delta"), 4, FIXED_NOW_MS);

    byte[] singleCompressed =
        VictoriaMetricsSink.encodeSnappyBatch(
            Collections.singletonList(VictoriaMetricsSink.encodeTimeSeriesEntry(s1, null)), 0, 1);
    // 让服务端限制略大于单条压缩大小，但小于 4 条合并压缩大小，触发 413 并递归拆分。
    maxAcceptedBytes.set(singleCompressed.length + 10);

    Map<String, String> params = baseParams();
    params.put("sink.vm.batch.max-size", "4");
    params.put("sink.vm.batch.max-bytes", "1048576");

    VictoriaMetricsSink sink =
        new VictoriaMetricsSink(
            RumJobConfig.from(ParameterTool.fromMap(params)).victoriaMetrics());

    try (SinkWriter<MetricSample> writer = sink.newWriter(null, null, () -> FIXED_NOW_MS)) {
      writer.write(s1, null);
      writer.write(s2, null);
      writer.write(s3, null);
      writer.write(s4, null);
    }

    List<String> deliveredApps = new ArrayList<>();
    for (List<DecodedTimeSeries> batch : receivedBatches) {
      for (DecodedTimeSeries ts : batch) {
        deliveredApps.add(ts.labels.get("app_name"));
      }
    }
    assertThat(deliveredApps).containsExactly("app-alpha", "app-beta", "app-gamma", "app-delta");
    assertThat(receivedBatches.size()).isGreaterThan(1);
  }

  @Test
  void respectsRetryAfterCappedByMaxRetryDelayMs() throws Exception {
    statusToReturn.set(429);
    failFirstAttempts.set(1);
    retryAfterHeader = "60";

    Map<String, String> params = baseParams();
    params.put("sink.vm.batch.max-size", "1");
    params.put("sink.vm.max-retries", "2");
    params.put("sink.vm.retry-delay-ms", "10");
    params.put("sink.vm.max-retry-delay-ms", "50");

    VictoriaMetricsSink sink =
        new VictoriaMetricsSink(
            RumJobConfig.from(ParameterTool.fromMap(params)).victoriaMetrics());

    long startMs = System.currentTimeMillis();
    try (SinkWriter<MetricSample> writer = sink.newWriter(null, null, () -> FIXED_NOW_MS)) {
      writer.write(
          new MetricSample("api_request_count", labels("100", "app-a"), 7, FIXED_NOW_MS), null);
    }
    long elapsedMs = System.currentTimeMillis() - startMs;

    assertThat(requestCount.get()).isEqualTo(2);
    assertThat(receivedBatches).hasSize(1);
    // 确认 Retry-After=60s 被 max-retry-delay-ms=50ms 封顶，不会真的等 60 秒。
    assertThat(elapsedMs).isLessThan(2000L);
  }

  @Test
  void recordsLatencyAndBufferMetricsOnWriteAndFlush() throws Exception {
    RecordingMetricGroup metrics = new RecordingMetricGroup();
    Map<String, String> params = baseParams();
    params.put("sink.vm.batch.max-size", "2");

    VictoriaMetricsSink sink =
        new VictoriaMetricsSink(
            RumJobConfig.from(ParameterTool.fromMap(params)).victoriaMetrics());

    long sampleTs = FIXED_NOW_MS - 3_500L;
    try (SinkWriter<MetricSample> writer = sink.newWriter(null, metrics, () -> FIXED_NOW_MS)) {
      writer.write(
          new MetricSample("api_request_count", labels("100", "app-a"), 1, sampleTs), null);
      assertThat(metrics.gauge("buffer_samples").getValue()).isEqualTo(1);
      assertThat((Long) metrics.gauge("buffer_bytes").getValue()).isGreaterThan(0L);

      writer.write(
          new MetricSample("api_request_count", labels("100", "app-b"), 2, FIXED_NOW_MS - 1_000L),
          null);
      assertThat(metrics.gauge("buffer_samples").getValue()).isEqualTo(0);
      assertThat(metrics.gauge("buffer_bytes").getValue()).isEqualTo(0L);
    }

    assertThat(metrics.counterValue("samples_written")).isEqualTo(2L);
    assertThat(metrics.counterValue("batches_sent")).isEqualTo(1L);
    assertThat(metrics.counterValue("bytes_sent")).isGreaterThan(0L);
    assertThat(metrics.histogram("write_latency_ms").getCount()).isEqualTo(1L);
    assertThat(metrics.histogram("e2e_write_latency_ms").getCount()).isEqualTo(1L);
    // 批次内最早样本为 FIXED_NOW_MS - 3500ms，因此端到端延迟应精确为 3500ms。
    assertThat(metrics.histogram("e2e_write_latency_ms").getStatistics().getMax()).isEqualTo(3_500L);
  }

  @Test
  void jitterBackoffStaysWithinPlusMinusThirtyPercent() {
    for (int i = 0; i < 100; i++) {
      long jittered = VictoriaMetricsSink.jitterBackoffMs(1000L);
      assertThat(jittered).isBetween(700L, 1300L);
    }
  }

  private Map<String, String> baseParams() {
    Map<String, String> values = new HashMap<>();
    values.put("kafka.bootstrap.servers", "localhost:9092");
    values.put("kafka.topic", "rum-events");
    values.put(
        "sink.vm.url", "http://127.0.0.1:" + server.getAddress().getPort() + "/prometheus/write");
    return values;
  }

  private static Map<String, String> labels(String bkBizId, String appName) {
    Map<String, String> map = new LinkedHashMap<>();
    map.put("bk_biz_id", bkBizId);
    map.put("app_name", appName);
    return map;
  }

  private static List<DecodedTimeSeries> decodeWriteRequest(byte[] rawProto) throws IOException {
    List<DecodedTimeSeries> result = new ArrayList<>();
    CodedInputStream in = CodedInputStream.newInstance(rawProto);
    while (!in.isAtEnd()) {
      int tag = in.readTag();
      assertThat(tag >>> 3).isEqualTo(1);
      int len = in.readRawVarint32();
      int oldLimit = in.pushLimit(len);
      result.add(decodeTimeSeries(in));
      in.popLimit(oldLimit);
    }
    return result;
  }

  private static DecodedTimeSeries decodeTimeSeries(CodedInputStream in) throws IOException {
    Map<String, String> labels = new LinkedHashMap<>();
    double value = Double.NaN;
    long timestampMs = -1L;
    while (!in.isAtEnd()) {
      int tag = in.readTag();
      int field = tag >>> 3;
      int len = in.readRawVarint32();
      int oldLimit = in.pushLimit(len);
      if (field == 1) {
        String name = "";
        String val = "";
        while (!in.isAtEnd()) {
          int labelField = in.readTag() >>> 3;
          if (labelField == 1) {
            name = in.readString();
          } else if (labelField == 2) {
            val = in.readString();
          }
        }
        labels.put(name, val);
      } else if (field == 2) {
        while (!in.isAtEnd()) {
          int sampleField = in.readTag() >>> 3;
          if (sampleField == 1) {
            value = in.readDouble();
          } else if (sampleField == 2) {
            timestampMs = in.readInt64();
          }
        }
      }
      in.popLimit(oldLimit);
    }
    return new DecodedTimeSeries(labels, value, timestampMs);
  }

  private static final class RecordingMetricGroup extends UnregisteredMetricsGroup {
    private final Map<String, Counter> counters = new HashMap<>();
    private final Map<String, Histogram> histograms = new HashMap<>();
    private final Map<String, Gauge<?>> gauges = new HashMap<>();

    @Override
    public Counter counter(String name) {
      Counter counter = super.counter(name);
      counters.put(name, counter);
      return counter;
    }

    @Override
    public <H extends Histogram> H histogram(String name, H histogram) {
      histograms.put(name, histogram);
      return super.histogram(name, histogram);
    }

    @Override
    public <T, G extends Gauge<T>> G gauge(String name, G gauge) {
      gauges.put(name, gauge);
      return super.gauge(name, gauge);
    }

    long counterValue(String name) {
      return counters.get(name).getCount();
    }

    Histogram histogram(String name) {
      return histograms.get(name);
    }

    Gauge<?> gauge(String name) {
      return gauges.get(name);
    }
  }

  private static final class DecodedTimeSeries {
    final Map<String, String> labels;
    final double value;
    final long timestampMs;

    DecodedTimeSeries(Map<String, String> labels, double value, long timestampMs) {
      this.labels = labels;
      this.value = value;
      this.timestampMs = timestampMs;
    }
  }
}
