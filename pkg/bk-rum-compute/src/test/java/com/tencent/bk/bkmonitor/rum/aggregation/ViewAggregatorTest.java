// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.aggregation;

import static org.assertj.core.api.Assertions.assertThat;

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.SpanLink;
import com.tencent.bk.bkmonitor.rum.model.SpanStatus;
import com.tencent.bk.bkmonitor.rum.model.ViewDocument;
import com.tencent.bk.bkmonitor.rum.serde.RumEventDeserializationSchema;
import java.nio.charset.StandardCharsets;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

class ViewAggregatorTest {

  @Test
  void aggregatesFieldsCountsAndSpanLinksWithoutWindowState() {
    ViewDocument state = new ViewDocument();
    state.setViewId("view-1");

    ViewAggregator.add(
        state,
        event(
            "click",
            1_000L,
            Map.of(
                "view.name", "home",
                "network.effective_type", "4g"),
            List.of(link("0123456789abcdef0123456789abcdef"))));
    ViewAggregator.add(
        state,
        event(
            "resource",
            2_000L,
            Map.of("network.effective_type", "3g", "resource.type", "fetch"),
            List.of(link("0123456789abcdef0123456789abcdef"))));

    assertThat(state.getViewName()).isEqualTo("home");
    assertThat(state.getNetworkType()).isEqualTo("4g");
    assertThat(state.getActionCount()).isEqualTo(1);
    assertThat(state.getResourceCount()).isEqualTo(1);
    assertThat(state.getRequestCount()).isEqualTo(1);
    assertThat(state.getTraceCount()).isEqualTo(2);
    assertThat(state.getLastEventTs()).isEqualTo(2_000L);
}

  @Test
  void classifiesFailedRequestFromResourceFieldsAndStatus() {
    ViewDocument state = new ViewDocument();
    RumEvent event =
        event(
            "resource",
            1_000L,
            Map.of("resource.type", "fetch", "outcome.type", "error"),
            List.of());
    SpanStatus status = new SpanStatus();
    status.setCode(2);
    event.getSpan().setStatus(status);

    ViewAggregator.add(state, event);

    assertThat(state.getResourceCount()).isEqualTo(1);
    assertThat(state.getRequestCount()).isEqualTo(1);
    assertThat(state.getRequestErrorCount()).isEqualTo(1);
    assertThat(state.getErrorCount()).isEqualTo(1);
  }

  @Test
  void keepsClsUnitlessAndConvertsTimeVitalsToMicros() {
    ViewDocument state = new ViewDocument();

    ViewAggregator.add(
        state,
        event(
            "vital",
            1_000L,
            Map.of("vital.metric", "cls", "vital.value", 0.12D),
            List.of()));
    ViewAggregator.add(
        state,
        event(
            "vital",
            2_000L,
            Map.of("vital.metric", "lcp", "vital.value", 123.4D),
            List.of()));

    assertThat(state.getCls()).isEqualTo(0.12D);
    assertThat(state.getLcp()).isEqualTo(123_400L);
  }

  @Test
  void convertsFractionalLoadingTimeToMicrosWithoutTruncatingMilliseconds() {
    ViewDocument state = new ViewDocument();

    ViewAggregator.add(
        state,
        event("view", 1_000L, Map.of("view.loading_time", 737.800048828125D), List.of()));

    assertThat(state.getViewLoadingTime()).isEqualTo(737_800L);
  }

  @Test
  void usesEndTimeForMaxEndTimeAndKeepsFirstIndexDate() {
    ViewDocument state = new ViewDocument();
    RumEvent first = event("view", 86_399_000_000L, Map.of(), List.of());
    first.setEndTime(86_401_000_000L);
    RumEvent outOfOrder = event("view", 1_000_000L, Map.of(), List.of());
    outOfOrder.setEndTime(2_000_000L);

    ViewAggregator.add(state, first);
    ViewAggregator.add(state, outOfOrder);

    assertThat(state.getMaxEndTime()).isEqualTo(86_401_000_000L);
    assertThat(state.getIndexDate()).isEqualTo("1970-01-01");
    assertThat(state.toSummary(1L, false).getDate()).isEqualTo("1970-01-01");
  }

  @Test
  void keepsIndexDateWhenStartedAtArrivesInLaterEvent() {
    RumEvent first = event("view", 86_401_000_000L, Map.of(), List.of());
    RumEvent later = event("view", 86_402_000_000L, Map.of("view.started_at", 1_000L), List.of());
    ViewDocument initialSnapshot = new ViewDocument();
    ViewAggregator.add(initialSnapshot, first);
    ViewDocument nextSnapshot = new ViewDocument();
    ViewAggregator.add(nextSnapshot, first);
    ViewAggregator.add(nextSnapshot, later);

    assertThat(initialSnapshot.getIndexDate()).isEqualTo("1970-01-02");
    assertThat(nextSnapshot.getIndexDate()).isEqualTo(initialSnapshot.getIndexDate());
  }

  @Test
  void usesViewStartSpanTimeWhenSdkOmitsStartedAt() {
    long viewStartUs = 1_785_847_595_000_000L;
    ViewDocument state = new ViewDocument();

    ViewAggregator.add(
        state,
        event("view", viewStartUs, Map.of("view.phase", "start"), List.of()));

    assertThat(state.getMinStartTime()).isEqualTo(viewStartUs);
    assertThat(state.getIndexDate()).isEqualTo("2026-08-04");
  }

  @Test
  void derivesViewStartFromLatestSdkFlatSpanAfterDeserialization() throws Exception {
    String json =
        "{\"app_name\":\"rum-app\",\"bk_biz_id\":1,\"span_name\":\"browser.view.start\","
            + "\"start_time\":1785847595000000,\"end_time\":1785847595000000,"
            + "\"resource\":{\"telemetry.sdk.version\":\"0.1.11\"},"
            + "\"attributes\":{\"span_type\":\"view\",\"view.id\":\"view-1\","
            + "\"view.phase\":\"start\"}}";
    RumEvent event =
        new RumEventDeserializationSchema()
            .deserializeMany(json.getBytes(StandardCharsets.UTF_8))
            .get(0);
    ViewDocument state = new ViewDocument();

    ViewAggregator.add(state, event);

    assertThat(event.getEventTime()).isEqualTo(1_785_847_595_000_000L);
    assertThat(state.getMinStartTime()).isEqualTo(event.getEventTime());
  }

  @Test
  void recordsNormalCloseFromViewPhase() {
    ViewDocument state = new ViewDocument();
    state.setViewId("view-1");

    ViewAggregator.add(
        state,
        event("view", 1_000L, Map.of("view.phase", "end"), List.of()));

    assertThat(state.isNormalCloseSeen()).isTrue();
  }

  @Test
  void countsSpanLinksWithoutDeduplication() {
    ViewDocument state = new ViewDocument();

    ViewAggregator.add(
        state,
        event(
            "view",
            1_000L,
            Map.of(),
            java.util.Arrays.asList(link("TRACE-ID"), link("TRACE-ID"), link(null))));

    assertThat(state.getTraceCount()).isEqualTo(3);
  }

  @Test
  void normalizesMicrosecondStartedAtAndRejectsZeroOrNonFiniteVitals() {
    ViewDocument state = new ViewDocument();
    long eventTimeUs = 1_785_847_595_000_000L;

    ViewAggregator.add(
        state,
        event(
            "view",
            eventTimeUs,
            Map.of(
                "view.started_at", 0L,
                "vital.metric", "cls",
                "vital.value", "NaN"),
            List.of()));
    assertThat(state.getMinStartTime()).isNull();
    assertThat(state.getIndexDate()).isEqualTo("2026-08-04");
    assertThat(state.getCls()).isEqualTo(0.0);

    ViewAggregator.add(
        state,
        event(
            "view",
            eventTimeUs,
            Map.of(
                "view.started_at", eventTimeUs,
                "vital.metric", "cls",
                "vital.value", 0.25),
            List.of()));
    assertThat(state.getMinStartTime()).isEqualTo(eventTimeUs);
    assertThat(state.getCls()).isEqualTo(0.25);

    ViewAggregator.add(
        state,
        event(
            "view",
            eventTimeUs,
            Map.of("vital.metric", "fcp", "vital.value", -100),
            List.of()));
    assertThat(state.getFcp()).isNull();
  }

  @Test
  void truncatesOverlongDisplayFieldsToConfiguredLimit() {
    ViewDocument state = new ViewDocument();
    String overlongUrl = "/" + "a".repeat(600);

    ViewAggregator.add(
        state,
        event("view", 1_785_847_595_000_000L, Map.of("view.url_template", overlongUrl), List.of()),
        64);

    assertThat(state.getUrlTemplate()).hasSize(64);
  }

  private static RumEvent event(
      String spanType, long eventTime, Map<String, Object> attributes, List<SpanLink> links) {
    Map<String, Object> eventAttributes = new HashMap<>(attributes);
    eventAttributes.put("span_type", spanType);
    Span span = new Span();
    span.setAttributes(eventAttributes);
    span.setLinks(links);

    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setSpanType(spanType);
    event.setEventTime(eventTime);
    event.setEndTime(eventTime);
    return event;
  }

  private static SpanLink link(String traceId) {
    SpanLink link = new SpanLink();
    link.setTraceId(traceId);
    return link;
  }
}
