// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.tuple;

import com.tencent.bk.bkmonitor.rum.model.MetricInputEvent;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import com.tencent.bk.bkmonitor.rum.model.OutcomeInput;
import com.tencent.bk.bkmonitor.rum.model.Resource;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.ViewExperienceInput;
import com.tencent.bk.bkmonitor.rum.model.SpanStatus;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.time.Duration;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.apache.flink.api.common.eventtime.Watermark;
import org.apache.flink.api.common.eventtime.WatermarkGenerator;
import org.apache.flink.api.common.eventtime.WatermarkOutput;
import org.apache.flink.api.common.eventtime.WatermarkStrategy;
import org.apache.flink.api.common.typeinfo.Types;
import org.apache.flink.api.java.tuple.Tuple2;
import org.apache.flink.streaming.api.datastream.DataStream;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.operators.KeyedProcessOperator;
import org.apache.flink.streaming.util.KeyedOneInputStreamOperatorTestHarness;
import org.apache.flink.util.CloseableIterator;
import org.junit.jupiter.api.Test;

class MetricsPipelineTest {

  @Test
  void keepsCommonLabelsInPublishedOrder() {
    assertThat(MetricWindowFunctions.COMMON_LABELS).containsExactlyElementsOf(commonLabels().keySet());
  }

  @Test
  void defaultRulesProduceApiAndStaticAssetGaugesAndHistograms() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    env.setParallelism(1);

    Resource res = fullResource();
    // 2 条 API 请求：耗时 0.1s (2048 bytes) 和 0.3s (无 transfer_size)
    RumEvent api1 =
        resourceEvent(
            100, "app-a", 1_000L, 100_000L, 1, res, apiAttrs("/home", "/api/v1/items", 2048));
    RumEvent api2 =
        resourceEvent(
            100, "app-a", 20_000L, 300_000L, 1, res, apiAttrs("/home", "/api/v1/items", null));
    // 1 条静态资源加载：耗时 0.04s (50000 bytes)
    RumEvent asset =
        resourceEvent(
            100,
            "app-a",
            30_000L,
            40_000L,
            1,
            res,
            assetAttrs("/home", "/static/app.js", "script", 50_000));
    // 请求重传与真实重试的区别在于 Span 身份，不能按 URL 合并。
    api1.getSpan().setTraceId("trace");
    api1.getSpan().setSpanId("request-a");
    api1.getSpan().getAttributes().put("resource.size", "4096");
    api2.getSpan().setTraceId("trace");
    api2.getSpan().setSpanId("request-b");
    api2.getSpan().getAttributes().put("resource.size", -1);
    asset.getSpan().setTraceId("trace");
    asset.getSpan().setSpanId("script");
    asset.getSpan().getAttributes().put("resource.size", 0);
    // 超过静态资源最大有限桶的样本只进入 +Inf，缺失状态码仍统计加载尝试。
    Map<String, Object> largeAttrs = assetAttrs("/home", "/static/app.js", "script", 0);
    largeAttrs.remove("http.response.status_code");
    largeAttrs.put("resource.size", 134_217_729L);
    RumEvent large = resourceEvent(100, "app-a", 35_000L, 61_000_000L, 1, res, largeAttrs);
    // 1 条非 resource Span（view），不应计入 API 或静态资源指标
    RumEvent viewEvent = viewEvent(100, "app-a", 40_000L);

    DataStream<RumEvent> stream =
        env.fromData(List.of(api1, api1, api2, asset, asset, large, viewEvent))
            .assignTimestampsAndWatermarks(
                WatermarkStrategy.<RumEvent>forBoundedOutOfOrderness(Duration.ZERO)
                    .withTimestampAssigner(
                        (event, ts) -> event.getEventTime() / TimeUtils.US_TO_MS));

    List<MetricSample> samples = collect(MetricsPipeline.build(env, stream));

    // 每个完整分组包含 1 个次数、17 个耗时样本和两组各 18 个大小样本。
    assertThat(samples).hasSize(3 * 54);
    Map<String, String> failure = expectedAssetLabels();
    failure.put("code", "");
    failure.put("code_type", "exception");
    assertThat(samples)
        .contains(
            sample("asset_load_count", failure, 1, 60_000L),
            sample("asset_load_duration_seconds_bucket", withLe(failure, "60"), 0, 60_000L),
            sample("asset_load_duration_seconds_bucket", withLe(failure, "+Inf"), 1, 60_000L),
            sample("asset_response_size_bytes_bucket", withLe(failure, "134217728"), 0, 60_000L),
            sample("asset_response_size_bytes_bucket", withLe(failure, "+Inf"), 1, 60_000L),
            sample("asset_transfer_size_bytes_bucket", withLe(failure, "0"), 1, 60_000L));

    // API 请求
    assertThat(samples)
        .contains(
            sample("api_request_count", expectedApiLabels(), 2.0, 60_000L),
            sample("api_request_duration_seconds_count", expectedApiLabels(), 2.0, 60_000L),
            sample("api_request_duration_seconds_sum", expectedApiLabels(), 0.4, 60_000L),
            sample(
                "api_request_duration_seconds_bucket",
                withLe(expectedApiLabels(), "0.05"),
                0.0,
                60_000L),
            sample(
                "api_request_duration_seconds_bucket",
                withLe(expectedApiLabels(), "0.1"),
                1.0,
                60_000L),
            sample(
                "api_request_duration_seconds_bucket",
                withLe(expectedApiLabels(), "0.5"),
                2.0,
                60_000L),
            sample(
                "api_request_duration_seconds_bucket",
                withLe(expectedApiLabels(), "+Inf"),
                2.0,
                60_000L),
            // 仅 1 条有 transfer_size，故 count=1, sum=2048
            sample("api_response_size_bytes_count", expectedApiLabels(), 1.0, 60_000L),
            sample("api_response_size_bytes_sum", expectedApiLabels(), 4096.0, 60_000L),
            sample(
                "api_response_size_bytes_bucket", withLe(expectedApiLabels(), "4096"), 1, 60_000L),
            sample("api_transfer_size_bytes_count", expectedApiLabels(), 1.0, 60_000L),
            sample("api_transfer_size_bytes_sum", expectedApiLabels(), 2048.0, 60_000L),
            sample(
                "api_transfer_size_bytes_bucket",
                withLe(expectedApiLabels(), "1024"),
                0.0,
                60_000L),
            sample(
                "api_transfer_size_bytes_bucket",
                withLe(expectedApiLabels(), "2048"),
                1.0,
                60_000L));

    // 静态资源
    assertThat(samples)
        .contains(
            sample("asset_load_count", expectedAssetLabels(), 1.0, 60_000L),
            sample("asset_load_duration_seconds_count", expectedAssetLabels(), 1.0, 60_000L),
            sample("asset_load_duration_seconds_sum", expectedAssetLabels(), 0.04, 60_000L),
            sample(
                "asset_load_duration_seconds_bucket",
                withLe(expectedAssetLabels(), "0.05"),
                1.0,
                60_000L),
            sample("asset_response_size_bytes_count", expectedAssetLabels(), 1, 60_000L),
            sample("asset_response_size_bytes_sum", expectedAssetLabels(), 0, 60_000L),
            sample(
                "asset_response_size_bytes_bucket", withLe(expectedAssetLabels(), "0"), 1, 60_000L),
            sample(
                "asset_response_size_bytes_bucket",
                withLe(expectedAssetLabels(), "+Inf"),
                1,
                60_000L),
            sample("asset_transfer_size_bytes_count", expectedAssetLabels(), 1.0, 60_000L),
            sample("asset_transfer_size_bytes_sum", expectedAssetLabels(), 50_000.0, 60_000L),
            sample(
                "asset_transfer_size_bytes_bucket",
                withLe(expectedAssetLabels(), "65536"),
                1.0,
                60_000L));
  }

  @Test
  void keepsUnidentifiedEventsAndIsolatesTenantsAndMinutes() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    env.setParallelism(2);
    env.getConfig().enableObjectReuse();
    Resource resource = fullResource();
    Map<String, Object> attrs = apiAttrs("/home", "/api/v1/items", null);
    attrs.put("outcome.type", "timeout");
    attrs.put("resource.size", "NaN");
    RumEvent first = resourceEvent(100, "app-a", 59_999L, 5_000L, 1, resource, attrs);
    RumEvent next = resourceEvent(100, "app-a", 60_000L, 5_000L, 1, resource, attrs);
    RumEvent other = resourceEvent(101, "app-a", 59_999L, 5_000L, 1, resource, attrs);
    for (RumEvent event : List.of(first, next, other)) {
      event.getSpan().setTraceId("trace");
      event.getSpan().setSpanId("span");
    }
    RumEvent missing = resourceEvent(100, "app-a", 59_999L, 5_000L, 1, resource, attrs);
    DataStream<RumEvent> input =
        env.fromData(List.of(first, next, first, other, missing, missing))
            .assignTimestampsAndWatermarks(
                WatermarkStrategy.<RumEvent>forBoundedOutOfOrderness(Duration.ofSeconds(30))
                    .withTimestampAssigner((event, ts) -> event.getEventTime() / TimeUtils.US_TO_MS));

    List<MetricSample> samples = collect(MetricsPipeline.build(env, input));

    Map<String, String> labels = expectedApiLabels();
    labels.put("code_type", "exception");
    Map<String, String> tenant = new LinkedHashMap<>(labels);
    tenant.put("bk_biz_id", "101");
    assertThat(samples)
        .contains(
            sample("api_request_count", labels, 3, 60_000L),
            sample("api_request_count", labels, 1, 120_000L),
            sample("api_request_count", tenant, 1, 60_000L),
            sample("api_request_duration_seconds_bucket", withLe(labels, "0.005"), 3, 60_000L))
        .noneMatch(sample -> sample.getName().contains("size_bytes"));
  }

  @Test
  void deduplicatesUsingStateTtlWithoutRegisteringEventTimeTimers() throws Exception {
    try (KeyedOneInputStreamOperatorTestHarness<
            String, Tuple2<String, MetricInputEvent>, MetricInputEvent>
        harness =
            new KeyedOneInputStreamOperatorTestHarness<>(
                new KeyedProcessOperator<>(new MetricsPipeline.DeduplicateMetrics()),
                pair -> pair.f0,
                Types.STRING)) {
      harness.open();
      harness.setStateTtlProcessingTime(1_000L);

      MetricInputEvent resourceEvent = new MetricInputEvent();
      resourceEvent.setSpanType("resource");
      resourceEvent.setResourceType(MetricInputEvent.RESOURCE_TYPE_API);
      MetricInputEvent errorEvent = new MetricInputEvent();
      errorEvent.setSpanType("error");

      // 首次到达通过并按域路由，同分钟同 key 重复到达被拦截，且不注册任何 EventTime Timer。
      harness.processElement(Tuple2.of("0:100|app|t1|s1", resourceEvent), 10_000L);
      harness.processElement(Tuple2.of("0:100|app|t1|s1", resourceEvent), 10_000L);
      harness.processElement(Tuple2.of("0:error:100|app|t2|s2", errorEvent), 20_000L);
      harness.processElement(Tuple2.of("0:error:100|app|t2|s2", errorEvent), 20_000L);
      assertThat(harness.numEventTimeTimers()).isZero();
      assertThat(harness.extractOutputValues()).hasSize(1);
      assertThat(harness.getSideOutput(MetricsPipeline.ERROR_DEDUP)).hasSize(1);

      // 水位线已越过该分钟末端时直接丢弃迟到事件。
      harness.processWatermark(60_000L);
      harness.processElement(Tuple2.of("0:100|app|t3|s3", resourceEvent), 30_000L);
      assertThat(harness.extractOutputValues()).hasSize(1);

      // 超过 State TTL 后状态自动失效，同 key 可再次通过。
      harness.setStateTtlProcessingTime(
          1_000L + MetricsPipeline.DeduplicateMetrics.STATE_TTL.toMillis() + 1L);
      harness.processElement(Tuple2.of("0:100|app|t1|s1", resourceEvent), 70_000L);
      assertThat(harness.extractOutputValues()).hasSize(2);
      assertThat(harness.numEventTimeTimers()).isZero();
    }
  }

  @Test
  void countsViewStartsAndErrorSpansWithoutCountingSnapshotsOrExceptionEvents() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    env.setParallelism(2);
    env.getConfig().enableObjectReuse();
    RumEvent start = pageEvent(59_999L, "v1", "start");
    RumEvent second = pageEvent(60_000L, "v2", "start");
    RumEvent error = viewEvent(100, "app-a", 61_000L);
    error.setSpanType("error");
    Span span = error.getSpan();
    span.setSpanName("browser.resource_error");
    span.setTraceId("trace");
    span.setSpanId("error-1");
    span.setAttributes(
        new LinkedHashMap<>(Map.of("view.url_template", "/home", "error.source", "resource")));
    span.setEvents(
        new ArrayList<>(
            List.of(
                exceptionEvent("other", "Ignored"),
                exceptionEvent("exception", "TypeError"),
                exceptionEvent("exception", "Ignored"))));
    RumEvent blank = viewEvent(100, "app-a", 62_000L);
    blank.setSpanType("error");
    blank.getSpan().setSpanName("blank_screen.empty_viewport");
    DataStream<RumEvent> input =
        env.fromData(
                List.of(
                    start,
                    pageEvent(59_999L, "v1", "start"),
                    second,
                    pageEvent(61_000L, "v1", "update"),
                    pageEvent(120_000L, "v1", "end"),
                    pageEvent(61_000L, " ", "start"),
                    error,
                    error,
                    blank))
            .assignTimestampsAndWatermarks(
                WatermarkStrategy.<RumEvent>forBoundedOutOfOrderness(Duration.ofMinutes(2))
                    .withTimestampAssigner(
                        (event, ts) -> event.getEventTime() / TimeUtils.US_TO_MS));

    List<MetricSample> samples = collect(MetricsPipeline.build(env, input));

    // 两分钟均只有匿名访问，PV 正常计数，UV 为 0。
    assertThat(samples).hasSize(8);
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("view_count"))
        .allSatisfy(s -> assertThat(s.getLabels()).hasSize(19).containsEntry("code_type", "success"))
        .extracting(MetricSample::getTimestampMs, MetricSample::getValue)
        .containsExactlyInAnyOrder(tuple(180_000L, 1.0), tuple(1_020_000L, 1.0));
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("minutely_unique_visitors"))
        .extracting(MetricSample::getValue)
        .containsExactly(0.0, 0.0);
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("page_views"))
        .extracting(MetricSample::getTimestampMs, MetricSample::getValue)
        .containsExactlyInAnyOrder(tuple(60_000L, 2.0), tuple(120_000L, 1.0));
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("page_views"))
        .allSatisfy(
            s -> assertThat(s.getLabels()).hasSize(18).containsEntry("url_template", "/home"));
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("error_count"))
        .hasSize(2)
        .allSatisfy(
            s -> {
              assertThat(s.getTimestampMs()).isEqualTo(120_000L);
              assertThat(s.getValue()).isEqualTo(1);
              assertThat(s.getLabels()).hasSize(20);
            })
        .anySatisfy(
            s ->
                assertThat(s.getLabels())
                    .containsEntry("error_type", "TypeError")
                    .containsEntry("error_source", "resource")
                    .containsEntry("url_template", "/home"))
        .anySatisfy(
            s ->
                assertThat(s.getLabels())
                    .containsEntry("error_type", "")
                    .containsEntry("error_source", ""));
  }

  @Test
  void countsRepeatedStartsButDeduplicatesVisitorsPerMinuteAndPage() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    env.setParallelism(2);
    env.getConfig().enableObjectReuse();
    RumEvent first = visit(59_000L, "v1", " user-a ");
    RumEvent otherPage = visit(60_000L, "v6", "user-a");
    otherPage.getSpan().getAttributes().put("view.url_template", "/shop");
    RumEvent otherTenant = visit(60_000L, "v3", "user-a");
    otherTenant.getSpan().setBkBizId(101);
    DataStream<RumEvent> input =
        env.fromData(
                List.of(
                    first,
                    first,
                    visit(59_999L, "v2", "user-a"),
                    visit(60_000L, "v3", "user-a"),
                    visit(60_001L, "v4", "user-b"),
                    visit(60_002L, "v5", "  "),
                    otherPage,
                    otherTenant))
            .assignTimestampsAndWatermarks(
                WatermarkStrategy.<RumEvent>forBoundedOutOfOrderness(Duration.ofSeconds(30))
                    .withTimestampAssigner(
                        (event, ts) -> event.getEventTime() / TimeUtils.US_TO_MS));

    // 两个用户前缀相同，展示维度截断上限不能影响去重身份。
    List<MetricSample> samples = collect(MetricsPipeline.build(env, input, 5));

    assertThat(samples)
        .filteredOn(s -> s.getName().equals("view_count"))
        .extracting(MetricSample::getValue)
        .containsExactlyInAnyOrder(2.0, 3.0, 1.0, 1.0);
    assertThat(samples)
        .filteredOn(s -> !s.getName().equals("view_count"))
        .hasSize(8)
        .allSatisfy(
            sample -> {
              assertThat(sample.getLabels()).hasSize(18).doesNotContainKey("user_id");
              assertThat(sample.getName()).isIn("page_views", "minutely_unique_visitors");
            });
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("minutely_unique_visitors"))
        .extracting(
            s -> s.getLabels().get("bk_biz_id"),
            s -> s.getLabels().get("url_template"),
            MetricSample::getTimestampMs,
            MetricSample::getValue)
        .containsExactlyInAnyOrder(
            tuple("100", "/home", 60_000L, 1.0),
            tuple("100", "/home", 120_000L, 2.0),
            tuple("100", "/shop", 120_000L, 1.0),
            tuple("101", "/home", 120_000L, 1.0));
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("page_views"))
        .extracting(MetricSample::getValue)
        .containsExactlyInAnyOrder(3.0, 3.0, 1.0, 1.0);
  }

  @Test
  void finalizesExperienceOncePerViewInItsStartMinute() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    env.setParallelism(2);
    env.getConfig().enableObjectReuse();
    RumEvent start = pageEvent(59_000L, "view-a", "start");
    start.getSpan().getAttributes().put("view.loading_type", "initial_load");
    RumEvent snapshot = pageEvent(120_000L, "view-a", "end");
    Map<String, Object> attrs = snapshot.getSpan().getAttributes();
    attrs.put("view.loading_type", "initial_load");
    attrs.put("timing.start_time", 59_000L);
    attrs.put("timing.domain_lookup_start", 59_005L);
    attrs.put("timing.domain_lookup_end", 59_015L);
    attrs.put("timing.connect_start", 59_015L);
    attrs.put("timing.secure_connection_start", 59_035L);
    attrs.put("timing.connect_end", 59_075L);
    attrs.put("timing.request_start", 59_075L);
    attrs.put("timing.response_start", 59_175L);
    attrs.put("timing.response_end", 59_375L);
    attrs.put("timing.dom_interactive", 59_675L);
    attrs.put("timing.load_event_start", 60_025L);
    attrs.put("timing.load_event_end", 60_075L);
    // page_stable 仅统计 load_event_end 之后至 SDK loading_time 的稳定耗时。
    attrs.put("view.loading_time_source", "auto");
    attrs.put("view.load_event", 1075);
    attrs.put("view.loading_time", 60_125L);
    attrs.put("web_vitals.cls", 0.15);
    attrs.put("web_vitals.inp", 200);
    attrs.put("web_vitals.fcp", 500);
    attrs.put("web_vitals.ttfb", 100);
    RumEvent route = pageEvent(65_000L, "view-b", "start");
    route.getSpan().getAttributes().putAll(attrs);
    route.getSpan().getAttributes().put("view.id", "view-b");
    route.getSpan().getAttributes().put("view.phase", "start");
    route.getSpan().getAttributes().put("view.loading_type", "route_change");
    DataStream<RumEvent> input =
        env.fromData(
                List.of(
                    vital(61_000L, "lcp", 1200),
                    start,
                    route,
                    snapshot,
                    vital(92_000L, "lcp", 2100),
                    vital(93_000L, "lcp", 1800),
                    vital(94_000L, "fcp", 800),
                    vital(95_000L, "ttfb", 0),
                    vital(96_000L, "cls", Double.NaN),
                    vital(97_000L, "inp", -1),
                    snapshot))
            .assignTimestampsAndWatermarks(
                WatermarkStrategy.<RumEvent>forBoundedOutOfOrderness(Duration.ofMinutes(2))
                    .withTimestampAssigner(
                        (event, ts) -> event.getEventTime() / TimeUtils.US_TO_MS));

    List<MetricSample> samples = collect(MetricsPipeline.build(env, input));

    Map<String, Double> expected =
        Map.of(
            "view_lcp_seconds",
            2.1,
            "view_inp_seconds",
            0.2,
            "view_cls",
            0.15,
            "view_fcp_seconds",
            0.8,
            "view_ttfb_seconds",
            0.1);
    for (Map.Entry<String, Double> metric : expected.entrySet()) {
      assertThat(samples)
          .filteredOn(
              s ->
                  s.getName().equals(metric.getKey() + "_sum")
                      && "initial_load".equals(s.getLabels().get("loading_type")))
          .singleElement()
          .satisfies(
              s -> {
                assertThat(s.getTimestampMs()).isEqualTo(60_000L);
                assertThat(s.getValue()).isEqualTo(metric.getValue());
                assertThat(s.getLabels()).hasSize(19).containsEntry("url_template", "/home");
              });
    }
    assertThat(samples)
        .filteredOn(
            s ->
                s.getName().equals("view_lcp_seconds_bucket")
                    && "2".equals(s.getLabels().get("le")))
        .extracting(MetricSample::getValue)
        .containsExactly(0.0);
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("view_lcp_seconds_count"))
        .extracting(MetricSample::getValue)
        .containsExactly(1.0);
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("view_load_phase_duration_seconds_sum"))
        .hasSize(9)
        .allSatisfy(
            s -> {
              assertThat(s.getTimestampMs()).isEqualTo(60_000L);
              assertThat(s.getLabels()).hasSize(20).containsEntry("loading_type", "initial_load");
            })
        .extracting(s -> s.getLabels().get("load_phase"), MetricSample::getValue)
        .containsExactlyInAnyOrder(
            tuple("prepare", 0.005),
            tuple("dns", 0.01),
            tuple("tcp", 0.02),
            tuple("tls", 0.04),
            tuple("first_byte", 0.1),
            tuple("download", 0.2),
            tuple("dom_parse", 0.3),
            tuple("resource_load", 0.4),
            tuple("page_stable", 0.05));
    assertThat(samples)
        .filteredOn(
            s ->
                s.getName().equals("view_load_phase_duration_seconds_count")
                    && "page_stable".equals(s.getLabels().get("load_phase")))
        .extracting(MetricSample::getValue)
        .containsExactly(1.0);
  }

  @Test
  void viewExperienceFinalizesEarlyOnEndAndCapsIdleOrLongLivedViews() throws Exception {
    long endGraceMs = MetricsPipeline.DEFAULT_EXPERIENCE_END_GRACE.toMillis();
    long idleTimeoutMs = MetricsPipeline.DEFAULT_EXPERIENCE_IDLE_TIMEOUT.toMillis();
    long maxWaitMs = MetricsPipeline.DEFAULT_EXPERIENCE_MAX_WAIT.toMillis();
    try (KeyedOneInputStreamOperatorTestHarness<String, ViewExperienceInput, ViewExperienceState>
        harness =
            new KeyedOneInputStreamOperatorTestHarness<>(
                new KeyedProcessOperator<>(
                    new ViewExperienceFunction(endGraceMs, idleTimeoutMs, maxWaitMs)),
                ViewExperienceInput::getEntityKey,
                Types.STRING)) {
      harness.open();

      // 1. 收到 view.phase=end 后仅等 1m 宽限即发射并清状态（期间仍接收乱序 vital）。
      RumEvent endViewStart = pageEvent(10_000L, "view-end", "start");
      RumEvent endViewEnd = pageEvent(20_000L, "view-end", "end");
      RumEvent endViewVital = vital(25_000L, "lcp", 1500);
      endViewVital.getSpan().getAttributes().put("view.id", "view-end");
      harness.processElement(toExperienceInput(endViewStart), 10_000L);
      harness.processElement(toExperienceInput(endViewEnd), 20_000L);
      harness.processElement(toExperienceInput(endViewVital), 25_000L);

      harness.processWatermark(20_000L + endGraceMs - 1);
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.processWatermark(20_000L + endGraceMs);
      assertThat(harness.extractOutputValues()).hasSize(1);
      assertThat(harness.extractOutputValues().get(0).vitals[0]).isEqualTo(1.5);
      assertThat(harness.numEventTimeTimers()).isZero();

      // 2. 未收到 end 时，空闲 15m 后自动发射并清状态。
      long base = 100_000L;
      RumEvent idleVital = vital(base, "lcp", 900);
      idleVital.getSpan().getAttributes().put("view.id", "view-idle");
      harness.processElement(toExperienceInput(idleVital), base);
      harness.processWatermark(base + idleTimeoutMs - 1);
      assertThat(harness.extractOutputValues()).hasSize(1);
      harness.processWatermark(base + idleTimeoutMs);
      assertThat(harness.extractOutputValues()).hasSize(2);
      assertThat(harness.numEventTimeTimers()).isZero();

      // 3. 持续活跃且无 end 时，到达开始分钟 + 30m 上限强制发射并清状态。
      long longBase = 2_000_000L;
      long longMinuteEnd = (longBase / 60_000L + 1) * 60_000L;
      RumEvent longStart = pageEvent(longBase, "view-long", "start");
      RumEvent longVital1 = vital(longBase + 10 * 60_000L, "lcp", 1100);
      longVital1.getSpan().getAttributes().put("view.id", "view-long");
      RumEvent longVital2 = vital(longBase + 22 * 60_000L, "lcp", 2200);
      longVital2.getSpan().getAttributes().put("view.id", "view-long");
      harness.processElement(toExperienceInput(longStart), longBase);
      harness.processElement(toExperienceInput(longVital1), longBase + 10 * 60_000L);
      harness.processElement(toExperienceInput(longVital2), longBase + 22 * 60_000L);

      harness.processWatermark(longMinuteEnd + maxWaitMs - 2);
      assertThat(harness.extractOutputValues()).hasSize(2);
      harness.processWatermark(longMinuteEnd + maxWaitMs - 1);
      assertThat(harness.extractOutputValues()).hasSize(3);
      assertThat(harness.extractOutputValues().get(2).vitals[0]).isEqualTo(2.2);
      assertThat(harness.numEventTimeTimers()).isZero();
    }
  }

  private static ViewExperienceInput toExperienceInput(RumEvent event) {
    return ViewExperienceInput.from(event, VisitOutcomeFunction.Scope.VIEW.key(event), 512);
  }

  private static RumEvent vital(long ms, String metric, double value) {
    RumEvent event = viewEvent(100, "app-a", ms);
    event.setSpanType("vital");
    event
        .getSpan()
        .setAttributes(
            new LinkedHashMap<>(
                Map.of("view.id", "view-a", "vital.metric", metric, "vital.value", value)));
    return event;
  }

  @Test
  void emitsFirstErrorBeforeWatermarkAndWaitsForCloseOnSuccess() throws Exception {
    var scope = VisitOutcomeFunction.Scope.VIEW;
    var operator = new KeyedProcessOperator<>(new VisitOutcomeFunction(scope, 900_000L, 14_400_000L));
    try (var harness =
        new KeyedOneInputStreamOperatorTestHarness<>(operator, OutcomeInput::getEntityKey, Types.STRING)) {
      harness.open();
      harness.processElement(scope.toInput(outcomeEvent(1, "s", "a", "view", "start"), 512), 60_000L);
      harness.processElement(scope.toInput(outcomeEvent(5, "s", "a", "view", "end"), 512), 300_000L);
      assertThat(harness.extractOutputValues()).isEmpty();

      // end 先到，水位线尚未确认关闭。错误应立即输出，无需等待关窗。
      harness.processElement(scope.toInput(outcomeEvent(4, "s", "a", "error", ""), 512), 240_000L);
      assertThat(harness.extractOutputValues())
          .extracting(v -> v.f1, v -> v.f2)
          .containsExactly(tuple("exception", 300_000L));
      harness.processElement(scope.toInput(outcomeEvent(3, "s", "a", "error", ""), 512), 180_000L);
      harness.processElement(scope.toInput(outcomeEvent(1, "s", "b", "view", "start"), 512), 60_000L);
      harness.processElement(scope.toInput(outcomeEvent(5, "s", "b", "view", "end"), 512), 300_000L);
      harness.processWatermark(299_999L);
      assertThat(harness.extractOutputValues()).hasSize(1);
      harness.processWatermark(300_000L);
      assertThat(harness.extractOutputValues())
          .extracting(v -> v.f1, v -> v.f2)
          .containsExactly(tuple("exception", 300_000L), tuple("success", 360_000L));
      harness.processWatermark(2_000_000L);
      assertThat(harness.extractOutputValues()).hasSize(2);
      assertThat(harness.numKeyedStateEntries()).isZero();
    }
  }

  @Test
  void sessionEmitsOnFirstErrorAcrossPagesAndIgnoresViewEnd() throws Exception {
    var scope = VisitOutcomeFunction.Scope.SESSION;
    var operator = new KeyedProcessOperator<>(new VisitOutcomeFunction(scope, 900_000L, 14_400_000L));
    try (var harness =
        new KeyedOneInputStreamOperatorTestHarness<>(operator, OutcomeInput::getEntityKey, Types.STRING)) {
      harness.open();
      RumEvent rotate = outcomeEvent(1, "s", "", "session", "rotate");
      rotate.getSpan().getAttributes().put("user.ext1", "gold");
      harness.processElement(scope.toInput(rotate, 512), 60_000L);
      harness.processElement(scope.toInput(outcomeEvent(2, "s", "a", "view", "end"), 512), 120_000L);
      harness.processWatermark(120_000L);
      assertThat(harness.extractOutputValues()).isEmpty();

      harness.processElement(scope.toInput(outcomeEvent(4, "s", "b", "error", ""), 512), 240_000L);
      assertThat(harness.extractOutputValues())
          .extracting(v -> v.f0.getUserExt1(), v -> v.f1, v -> v.f2)
          .containsExactly(tuple("gold", "exception", 300_000L));
      harness.processElement(scope.toInput(outcomeEvent(3, "s", "a", "error", ""), 512), 180_000L);
      harness.processElement(scope.toInput(outcomeEvent(5, "s", "", "session", "end"), 512), 300_000L);
      harness.processWatermark(2_000_000L);
      assertThat(harness.extractOutputValues()).hasSize(1);
      assertThat(harness.numKeyedStateEntries()).isZero();
    }
  }

  @Test
  void countsViewAndSessionOutcomesOnceAndIgnoresLateCorrections() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    env.setParallelism(1);
    env.getConfig().enableObjectReuse();
    // 页面结束不能关闭会话，HTTP 500 也不能代替 Error Span。
    RumEvent first = outcomeEvent(1, "s", "a", "view", "start");
    RumEvent error = outcomeEvent(4, "s", "b", "error", "");
    RumEvent failedHttp = outcomeEvent(1, "s", "a", "resource", "");
    failedHttp.getSpan().getAttributes().put("http.response.status_code", "500");
    DataStream<RumEvent> input =
        env.fromData(
                List.of(
                    first,
                    first,
                    failedHttp,
                    outcomeEvent(2, "s", "a", "view", "end"),
                    outcomeEvent(3, "s", "b", "view", "start"),
                    outcomeEvent(6, "s", "b", "view", "end"),
                    outcomeEvent(7, "s", "", "session", "end"),
                    // 首个错误立即确定结果。跨分钟的其他错误、重传和 end 均不能再次计数。
                    outcomeEvent(8, "", "e", "view", "start"),
                    outcomeEvent(9, "", "e", "error", ""),
                    outcomeEvent(9, "", "e", "error", ""),
                    viewEvent(100, "app-a", 10 * 60_000L),
                    outcomeEvent(11, "", "e", "error", ""),
                    outcomeEvent(12, "", "e", "view", "end"),
                    // 页面和会话已经关闭，迟到的错误不能改写已输出的成功结果。
                    viewEvent(100, "app-a", 25 * 60_000L),
                    outcomeEvent(5, "s", "b", "error", ""),
                    error,
                    error,
                    // 同一会话的两页分别报错，首次异常决定会话结果。另一会话同分钟报错，合并计数。
                    outcomeEvent(26, "multi", "x", "error", ""),
                    outcomeEvent(27, "multi", "y", "error", ""),
                    outcomeEvent(28, "multi", "", "session", "end"),
                    outcomeEvent(26, "other", "", "error", ""),
                    // 水位线前的旧事件跳过，随后验证空闲关闭和同 ID 重开。
                    outcomeEvent(10, "bridge", "d", "view", "start"),
                    outcomeEvent(32, "bridge", "d", "view", "update"),
                    outcomeEvent(21, "bridge", "d", "view", "update"),
                    viewEvent(100, "app-a", 50 * 60_000L),
                    outcomeEvent(60, "bridge", "d", "view", "start"),
                    outcomeEvent(61, "bridge", "d", "view", "end"),
                    outcomeEvent(62, "bridge", "", "session", "end"),
                    // 清理后到达的更早错误不能改变已经确定的成功结果。
                    viewEvent(100, "app-a", 200 * 60_000L),
                    outcomeEvent(1, "s", "a", "error", ""),
                    viewEvent(100, "app-a", 500 * 60_000L)))
            .assignTimestampsAndWatermarks(
                WatermarkStrategy.<RumEvent>forGenerator(ctx -> new VisitWatermarks())
                    .withTimestampAssigner(
                        (event, ts) -> event.getEventTime() / TimeUtils.US_TO_MS));

    List<MetricSample> samples = collect(MetricsPipeline.build(env, input));

    assertThat(samples).noneMatch(s -> s.getName().equals("view_error_count"));
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("view_count"))
        .allSatisfy(s -> assertThat(s.getLabels()).hasSize(19))
        .extracting(
            s -> s.getLabels().get("url_template"),
            s -> s.getLabels().get("code_type"),
            MetricSample::getTimestampMs,
            MetricSample::getValue)
        .containsExactlyInAnyOrder(
            tuple("/a", "success", 180_000L, 1.0),
            tuple("/b", "success", 420_000L, 1.0),
            tuple("/e", "exception", 600_000L, 1.0),
            tuple("/x", "exception", 27 * 60_000L, 1.0),
            tuple("/y", "exception", 28 * 60_000L, 1.0),
            tuple("/d", "success", 48 * 60_000L, 1.0),
            tuple("/d", "success", 62 * 60_000L, 1.0));
    assertThat(samples)
        .filteredOn(s -> s.getName().equals("session_count"))
        .allSatisfy(s -> assertThat(s.getLabels()).hasSize(18).doesNotContainKey("url_template"))
        .extracting(
            s -> s.getLabels().get("code_type"),
            MetricSample::getTimestampMs,
            MetricSample::getValue)
        .containsExactlyInAnyOrder(
            tuple("success", 8 * 60_000L, 1.0),
            tuple("exception", 27 * 60_000L, 2.0),
            tuple("success", 48 * 60_000L, 1.0),
            tuple("success", 63 * 60_000L, 1.0));
  }

  private static final class VisitWatermarks implements WatermarkGenerator<RumEvent> {
    @Override
    public void onEvent(RumEvent event, long time, WatermarkOutput output) {
      if (event.getSessionId() == null) {
        output.emitWatermark(new Watermark(time));
      }
    }

    @Override
    public void onPeriodicEmit(WatermarkOutput output) {}
  }

  private static RumEvent outcomeEvent(
      long minute, String session, String view, String type, String phase) {
    RumEvent event = viewEvent(100, "app-a", minute * 60_000L);
    event.setSessionId(session);
    event.setSpanType(type);
    Map<String, Object> attrs = new LinkedHashMap<>();
    attrs.put("view.id", view);
    attrs.put("view.url_template", "/" + view);
    attrs.put(type + ".phase", phase);
    event.getSpan().setAttributes(attrs);
    return event;
  }

  private static RumEvent visit(long ms, String viewId, String userId) {
    RumEvent event = pageEvent(ms, viewId, "start");
    event.getSpan().getAttributes().put("user.id", userId);
    return event;
  }

  private static RumEvent pageEvent(long ms, String id, String phase) {
    RumEvent event = viewEvent(100, "app-a", ms);
    event
        .getSpan()
        .setAttributes(
            new LinkedHashMap<>(
                Map.of("view.id", id, "view.phase", phase, "view.url_template", "/home")));
    return event;
  }

  private static Map<String, Object> exceptionEvent(String name, String type) {
    Map<String, Object> event = new LinkedHashMap<>();
    event.put("name", name);
    event.put("attributes", new LinkedHashMap<>(Map.of("exception.type", type)));
    return event;
  }

  private static List<MetricSample> collect(DataStream<MetricSample> stream) throws Exception {
    List<MetricSample> result = new ArrayList<>();
    try (CloseableIterator<MetricSample> it = stream.executeAndCollect()) {
      while (it.hasNext()) {
        result.add(it.next());
      }
    }
    return result;
  }

  private static RumEvent resourceEvent(
      int bkBizId,
      String appName,
      long startTimeMs,
      long durationUs,
      int statusCode,
      Resource resource,
      Map<String, Object> attrs) {
    long startUs = startTimeMs * TimeUtils.US_TO_MS;
    long endUs = startUs + durationUs;
    Span span = new Span();
    span.setBkBizId(bkBizId);
    span.setAppName(appName);
    span.setStartTime(startUs);
    span.setEndTime(endUs);
    span.setElapsedTime(durationUs);
    span.setAttributes(attrs);

    SpanStatus status = new SpanStatus();
    status.setCode(statusCode);
    span.setStatus(status);

    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setResource(resource);
    event.setStatus(status);
    event.setSpanType("resource");
    event.setEventTime(startUs);
    event.setEndTime(endUs);
    return event;
  }

  private static RumEvent viewEvent(int bkBizId, String appName, long startTimeMs) {
    long startUs = startTimeMs * TimeUtils.US_TO_MS;
    Span span = new Span();
    span.setBkBizId(bkBizId);
    span.setAppName(appName);
    span.setSpanName("view.load");
    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setSpanType("view");
    event.setEventTime(startUs);
    event.setEndTime(startUs);
    return event;
  }

  private static Resource fullResource() {
    Resource res = new Resource();
    res.setServiceName("web-portal");
    res.setServiceVersion("1.2.3");
    res.setDeploymentEnvironmentName("prod");
    res.setTelemetrySdkName("blueking");
    res.setTelemetrySdkVersion("2.0.0");
    res.setTelemetrySdkLanguage("webjs");
    res.setDeviceType("desktop");
    res.setUserAgentName("Chrome");
    res.setUserAgentVersion("120.0");
    res.setUserAgentOsName("Mac OS");
    return res;
  }

  private static Map<String, Object> apiAttrs(
      String viewUrl, String targetUrl, Integer transferSize) {
    Map<String, Object> attrs = new LinkedHashMap<>();
    attrs.put("network.connection.type", "wifi");
    attrs.put("network.effective_type", "4g");
    attrs.put("user.ext1", "e1");
    attrs.put("user.ext2", "e2");
    attrs.put("user.ext3", "e3");
    attrs.put("view.url_template", viewUrl);
    attrs.put("url.template", targetUrl);
    attrs.put("resource.type", "fetch");
    attrs.put("http.request.method", "GET");
    attrs.put("http.response.status_code", "200");
    if (transferSize != null) {
      attrs.put("resource.transfer_size", transferSize);
    }
    return attrs;
  }

  private static Map<String, Object> assetAttrs(
      String viewUrl, String targetUrl, String initiator, int transferSize) {
    Map<String, Object> attrs = new LinkedHashMap<>();
    attrs.put("network.connection.type", "wifi");
    attrs.put("network.effective_type", "4g");
    attrs.put("user.ext1", "e1");
    attrs.put("user.ext2", "e2");
    attrs.put("user.ext3", "e3");
    attrs.put("view.url_template", viewUrl);
    attrs.put("url.template", targetUrl);
    attrs.put("resource.type", initiator);
    attrs.put("resource.initiator_type", initiator);
    attrs.put("http.response.status_code", "200");
    attrs.put("resource.transfer_size", transferSize);
    return attrs;
  }

  private static Map<String, String> commonLabels() {
    Map<String, String> map = new LinkedHashMap<>();
    map.put("bk_biz_id", "100");
    map.put("app_name", "app-a");
    map.put("service_name", "web-portal");
    map.put("service_version", "1.2.3");
    map.put("env_name", "prod");
    map.put("sdk_name", "blueking");
    map.put("sdk_version", "2.0.0");
    map.put("sdk_language", "webjs");
    map.put("device_type", "desktop");
    map.put("user_agent_name", "Chrome");
    map.put("user_agent_version", "120.0");
    map.put("user_agent_os_name", "Mac OS");
    map.put("network_connection_type", "wifi");
    map.put("network_effective_type", "4g");
    map.put("user_ext1", "e1");
    map.put("user_ext2", "e2");
    map.put("user_ext3", "e3");
    map.put("url_template", "/home");
    return map;
  }

  private static Map<String, String> expectedApiLabels() {
    Map<String, String> map = commonLabels();
    map.put("target_url_template", "/api/v1/items");
    map.put("resource_type", "api");
    map.put("http_method", "GET");
    map.put("code_type", "success");
    map.put("code", "200");
    return map;
  }

  private static Map<String, String> expectedAssetLabels() {
    Map<String, String> map = commonLabels();
    map.put("target_url_template", "/static/app.js");
    map.put("resource_type", "static");
    map.put("code_type", "success");
    map.put("code", "200");
    map.put("initiator_type", "script");
    return map;
  }

  private static Map<String, String> withLe(Map<String, String> base, String le) {
    Map<String, String> copy = new LinkedHashMap<>(base);
    copy.put("le", le);
    return copy;
  }

  private static MetricSample sample(
      String name, Map<String, String> labels, double value, long timestampMs) {
    return new MetricSample(name, labels, value, timestampMs);
  }
}
