// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance
// with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License
// is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See
// the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.aggregation;

import static org.assertj.core.api.Assertions.assertThat;

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.SpanLink;
import com.tencent.bk.bkmonitor.rum.model.ViewDocument;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

class AggregationMergeTest {
  @Test
  void preservesFractionalSdkLoadingTimeInSessionAndViewAggregates() {
    RumEvent event = event("view", 1_000L, Map.of("view.loading_time", 737.800048828125D));
    SessionAggregate session = new SessionAggregate();
    ViewDocument view = new ViewDocument();

    SessionAggregator.add(session, event);
    ViewAggregator.add(view, event);

    assertThat(session.getTotalLoadTimeUs()).isEqualTo(737_800L);
    assertThat(session.toSummary(1L, false).getAvgLoadTimeUs()).isEqualTo(737_800L);
    assertThat(view.getViewLoadingTime()).isEqualTo(737_800L);
  }

  @Test
  void mergingWindowsMatchesAddingTheSameEventsDirectly() {
    RumEvent request =
        event("resource", 4_000L, Map.of("resource.type", "fetch", "outcome.type", "error"));
    request.getSpan().setLinks(List.of(new SpanLink()));
    // 同一请求重复输入两次，验证聚合层按输入次数计数。
    List<RumEvent> events =
        List.of(
            event("view", 500L, Map.of()),
            event("view", 1_000L, Map.of("view.loading_time", 100L)),
            request,
            event("action", 3_000L, Map.of("action.frustration.type", "rage_click")),
            event("long_task", 5_000L, Map.of()),
            request,
            event("view", 6_000L, Map.of("view.loading_time", 300L)),
            event("vital", 7_000L, Map.of("vital.metric", "lcp", "vital.value", 123.4D)));
    SessionAggregate session = new SessionAggregate();
    ViewDocument view = new ViewDocument();
    for (RumEvent event : events) {
      SessionAggregator.add(session, event);
      ViewAggregator.add(view, event);
    }
    assertThat(session.getRequestErrorCount()).isEqualTo(2);
    assertThat(view.getRequestErrorCount()).isEqualTo(2);
    assertThat(session.getTotalLoadTimeUs()).isEqualTo(400_000L);
    assertThat(view.getTraceCount()).isEqualTo(2);
    assertThat(view.getLongTaskCount()).isEqualTo(1);
    assertThat(session.getFrustrationCount()).isEqualTo(1);
    assertThat(session.getMaxLcpUs()).isEqualTo(123_400L);

    // 遍历切分点，覆盖字段仅在右侧出现以及两侧都需要累加的情况。
    for (int split = 1; split < events.size(); split++) {
      SessionAggregate leftSession = new SessionAggregate();
      SessionAggregate rightSession = new SessionAggregate();
      ViewDocument leftView = new ViewDocument();
      ViewDocument rightView = new ViewDocument();
      for (int i = 0; i < events.size(); i++) {
        SessionAggregator.add(i < split ? leftSession : rightSession, events.get(i));
        ViewAggregator.add(i < split ? leftView : rightView, events.get(i));
      }

      SessionAggregator.merge(leftSession, rightSession);
      ViewAggregator.merge(leftView, rightView);

      assertThat(leftSession)
          .as("session split=%s", split)
          .usingRecursiveComparison()
          .isEqualTo(session);
      assertThat(leftView).as("view split=%s", split).usingRecursiveComparison().isEqualTo(view);
    }
  }

  @Test
  void failedRequestSaturatesCountsWithoutBlockingOtherCounters() {
    RumEvent request =
        event("resource", 1_000L, Map.of("resource.type", "fetch", "outcome.type", "error"));
    request.getSpan().setLinks(List.of(new SpanLink(), new SpanLink()));
    SessionAggregate session = new SessionAggregate();
    session.setRequestCount(Integer.MAX_VALUE);
    session.setRequestErrorCount(Integer.MAX_VALUE);
    session.setTraceCount(Integer.MAX_VALUE - 1);
    ViewDocument view = new ViewDocument();
    view.setRequestCount(Integer.MAX_VALUE);
    view.setRequestErrorCount(Integer.MAX_VALUE);
    view.setTraceCount(Integer.MAX_VALUE - 1);

    SessionAggregator.add(session, request);
    ViewAggregator.add(view, request);

    assertThat(session.getRequestCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(session.getRequestErrorCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(view.getRequestCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(view.getRequestErrorCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(session.getTraceCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(view.getTraceCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(session.getErrorCount()).isOne();
    assertThat(view.getResourceCount()).isOne();
  }

  @Test
  void mergedCountersSaturateInsteadOfWrapping() {
    SessionAggregate session = new SessionAggregate();
    session.setRequestCount(Integer.MAX_VALUE - 1);
    ViewDocument view = new ViewDocument();
    view.setRequestCount(Integer.MAX_VALUE - 1);
    SessionAggregate otherSession = new SessionAggregate();
    otherSession.setRequestCount(2);
    ViewDocument otherView = new ViewDocument();
    otherView.setRequestCount(2);
    session.setTraceCount(Integer.MAX_VALUE - 1);
    view.setTraceCount(Integer.MAX_VALUE - 1);
    otherSession.setTraceCount(2);
    otherView.setTraceCount(2);

    SessionAggregator.merge(session, otherSession);
    ViewAggregator.merge(view, otherView);

    assertThat(session.getRequestCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(view.getRequestCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(session.getTraceCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(view.getTraceCount()).isEqualTo(Integer.MAX_VALUE);
  }

  @Test
  void loadTimeSumAndSampleCountStopTogetherAtTheLimit() {
    SessionAggregate session = new SessionAggregate();
    session.setLoadTimeSampleCount(Integer.MAX_VALUE - 1);
    session.setTotalLoadTimeUs((Integer.MAX_VALUE - 1L) * 1_000L);
    SessionAggregate other = new SessionAggregate();
    other.setLoadTimeSampleCount(2);
    other.setTotalLoadTimeUs(6_000L);

    // 只剩一个样本的位置，按右侧窗口均值并入 3,000 μs，后续事件不再增加总时长。
    SessionAggregator.merge(session, other);
    SessionAggregator.add(session, event("view", 1_000L, Map.of("view.loading_time", 100L)));

    assertThat(session.getLoadTimeSampleCount()).isEqualTo(Integer.MAX_VALUE);
    assertThat(session.getTotalLoadTimeUs()).isEqualTo((Integer.MAX_VALUE - 1L) * 1_000L + 3_000L);
  }

  @Test
  void sessionMergeCopiesStoredValuesWithoutTruncatingAgain() {
    SessionAggregate left = new SessionAggregate();
    left.setMaxStringChars(2);
    left.setUserExt1("");
    SessionAggregate right = new SessionAggregate();
    right.setMaxStringChars(4);
    SessionAggregator.add(
        right, event("view", 1_000L, Map.of("user.id", "abc def", "user.ext1", "x")));

    SessionAggregator.merge(left, right);

    // 右侧截断后末尾保留空格。合并时不能再 trim 或按左侧限制截断。
    assertThat(left.getUserId()).isEqualTo("abc ");
    assertThat(right.getUserId()).isEqualTo("abc ");
    assertThat(left.getUserExt1()).isEmpty();
    assertThat(left.getSessionId()).isEqualTo("session-1");
  }

  @Test
  void viewKeepsFirstStartWithinWindowButMergesEarliestPositiveStart() {
    ViewDocument left = new ViewDocument();
    ViewDocument right = new ViewDocument();
    long start = 1_700_000_000_000_000L;
    ViewAggregator.add(left, event("view", start, Map.of("view.started_at", start)));
    RumEvent earlier = event("view", start - 1_000, Map.of("view.started_at", start - 1_000));
    ViewAggregator.add(left, earlier);
    ViewAggregator.add(right, earlier);
    assertThat(left.getMinStartTime()).isEqualTo(start);

    ViewAggregator.merge(left, right);

    assertThat(left.getMinStartTime()).isEqualTo(start - 1_000);
    right.setMinStartTime(0L);
    ViewAggregator.merge(left, right);
    assertThat(left.getMinStartTime()).isEqualTo(start - 1_000);
  }

  private static RumEvent event(String type, long time, Map<String, Object> fields) {
    Map<String, Object> attributes = new HashMap<>(fields);
    attributes.put("span_type", type);
    attributes.put("view.id", "view-1");
    Span span = new Span();
    span.setAttributes(attributes);
    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setSessionId("session-1");
    event.setSpanType(type);
    event.setEventTime(time);
    event.setEndTime(time);
    return event;
  }
}
