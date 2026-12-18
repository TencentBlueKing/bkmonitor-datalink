// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.window;

import static org.assertj.core.api.Assertions.assertThat;

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.SessionDocument;
import com.tencent.bk.bkmonitor.rum.model.SessionInput;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.ViewDocument;
import com.tencent.bk.bkmonitor.rum.model.ViewInput;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import com.tencent.bk.bkmonitor.rum.window.SessionWindowFunctions.SessionAggregateFunction;
import com.tencent.bk.bkmonitor.rum.window.SessionWindowFunctions.SessionWindowFunction;
import com.tencent.bk.bkmonitor.rum.window.ViewWindowFunctions.ViewAggregateFunction;
import com.tencent.bk.bkmonitor.rum.window.ViewWindowFunctions.ViewWindowFunction;
import java.time.Duration;
import java.util.List;
import java.util.Map;
import org.apache.flink.api.common.typeinfo.Types;
import org.apache.flink.streaming.api.datastream.SingleOutputStreamOperator;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.transformations.OneInputTransformation;
import org.apache.flink.streaming.util.KeyedOneInputStreamOperatorTestHarness;
import org.junit.jupiter.api.Test;

class SessionWindowTest {
  private static final long GAP_MS = Duration.ofMinutes(15).toMillis();

  @Test
  void emitsCumulativeSnapshotsAndClosesAfterInactivity() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<SessionDocument> result = env.fromData(sessionInputAt(1_000))
        .keyBy(SessionInput::getSessionId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction());
    @SuppressWarnings("unchecked") // The transformation is created by the window operator above.
    OneInputTransformation<SessionInput, SessionDocument> transformation =
        (OneInputTransformation<SessionInput, SessionDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, SessionInput, SessionDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), SessionInput::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(sessionInputAt(1_000), 1_000);
      harness.setProcessingTime(61_000);
      List<SessionDocument> first = harness.extractOutputValues();
      assertThat(first).hasSize(1);
      assertThat(first.get(0).getActionCount()).isEqualTo(1);
      assertThat(first.get(0).isClosed()).isFalse();
      String windowId = first.get(0).getWindowId();
      assertThat(windowId).isEqualTo("1000");
      harness.getOutput().clear();
      harness.setProcessingTime(70_000);
      harness.processElement(sessionInputAt(70_000), 70_000);
      harness.setProcessingTime(130_000);
      List<SessionDocument> second = harness.extractOutputValues();
      assertThat(second).hasSize(1);
      assertThat(second.get(0).getActionCount()).isEqualTo(2);
      assertThat(second.get(0).getWindowId()).isEqualTo(windowId);
      harness.getOutput().clear();
      for (long time = 190_000; time <= 970_000; time += 60_000) {
        harness.setProcessingTime(time);
      }
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.getOutput().clear();
      long windowEnd = 70_000 + GAP_MS - 1;
      harness.processWatermark(windowEnd - 1);
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.processWatermark(windowEnd);
      List<SessionDocument> closed = harness.extractOutputValues();
      assertThat(closed).hasSize(1);
      assertThat(closed.get(0).isClosed()).isTrue();
      assertThat(closed.get(0).getActionCount()).isEqualTo(2);
      assertThat(closed.get(0).getWindowId()).isEqualTo(windowId);
      harness.getOutput().clear();
      harness.processElement(sessionInputAt(1_000), 1_000);
      harness.setProcessingTime(971_000);
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.processElement(sessionInputAt(971_000), 971_000);
      harness.processElement(sessionInputAt(971_100), 971_100);
      harness.setProcessingTime(1_031_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isEqualTo("971000");
        assertThat(value.getActionCount()).isEqualTo(2);
        assertThat(value.isClosed()).isFalse();
      });
    }
  }

  @Test
  void viewAccumulatesAndClosesAfterInactivity() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<ViewDocument> result = env.fromData(viewInputAt(1_000))
        .keyBy(ViewInput::getViewId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new ViewAggregateFunction(512), new ViewWindowFunction());
    @SuppressWarnings("unchecked") // The transformation is created by the window operator above.
    OneInputTransformation<ViewInput, ViewDocument> transformation =
        (OneInputTransformation<ViewInput, ViewDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, ViewInput, ViewDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(),
            ViewInput::getViewId,
            Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(viewInputAt(1_000), 1_000);
      harness.setProcessingTime(61_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getActionCount()).isEqualTo(1);
        assertThat(value.isClosed()).isFalse();
        assertThat(value.getWindowId()).isEqualTo("1000");
      });
      harness.getOutput().clear();
      harness.setProcessingTime(70_000);
      harness.processElement(viewInputAt(70_000), 70_000);
      harness.setProcessingTime(130_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getActionCount()).isEqualTo(2);
        assertThat(value.isClosed()).isFalse();
        assertThat(value.getWindowId()).isEqualTo("1000");
      });
      harness.getOutput().clear();
      for (long time = 190_000; time <= 970_000; time += 60_000) {
        harness.setProcessingTime(time);
      }
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.getOutput().clear();
      harness.processWatermark(70_000 + GAP_MS - 1);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getActionCount()).isEqualTo(2);
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getCloseReason()).isEqualTo("idle_timeout");
        assertThat(value.getWindowId()).isEqualTo("1000");
      });
    }
  }

  @Test
  void splitsSessionWhenEventTimeReachesMaxDuration() throws Exception {
    Duration maxDuration = Duration.ofMillis(100_000);
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<SessionDocument> result = env.fromData(sessionInputAt(1_000))
        .keyBy(SessionInput::getSessionId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), maxDuration))
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction());
    @SuppressWarnings("unchecked")
    OneInputTransformation<SessionInput, SessionDocument> transformation =
        (OneInputTransformation<SessionInput, SessionDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, SessionInput, SessionDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), SessionInput::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(sessionInputAt(1_000), 1_000);
      harness.processElement(sessionInputAt(50_000), 50_000);
      harness.setProcessingTime(61_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isEqualTo("1000");
        assertThat(value.getActionCount()).isEqualTo(2);
      });
      harness.getOutput().clear();
      harness.processElement(sessionInputAt(101_000), 101_000);
      harness.setProcessingTime(121_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isEqualTo("101000");
        assertThat(value.getActionCount()).isEqualTo(1);
        assertThat(value.isClosed()).isFalse();
      });
    }
  }

  @Test
  void lateEventInsideGraceUpdatesTheClosedSession() throws Exception {
    Duration lateness = Duration.ofHours(24);
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<SessionDocument> result = env.fromData(sessionInputAt(1_000))
        .keyBy(SessionInput::getSessionId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .allowedLateness(lateness)
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction());
    @SuppressWarnings("unchecked")
    OneInputTransformation<SessionInput, SessionDocument> transformation =
        (OneInputTransformation<SessionInput, SessionDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, SessionInput, SessionDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), SessionInput::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(sessionInputAt(70_000), 70_000);
      harness.setProcessingTime(61_000);
      harness.getOutput().clear();
      long windowEnd = 70_000 + GAP_MS - 1;
      harness.processWatermark(windowEnd);
      harness.setProcessingTime(121_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getWindowId()).isEqualTo("70000");
        assertThat(value.getActionCount()).isEqualTo(1);
      });
      harness.getOutput().clear();
      harness.processElement(sessionInputAt(70_000), 70_000);
      harness.setProcessingTime(181_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getWindowId()).isEqualTo("70000");
        assertThat(value.getActionCount()).isEqualTo(2);
      });
      harness.getOutput().clear();
      harness.processWatermark(windowEnd + lateness.toMillis());
      harness.processElement(sessionInputAt(70_000), 70_000);
      harness.setProcessingTime(241_000);
      assertThat(harness.extractOutputValues()).isEmpty();
    }
  }

  @Test
  void closedWindowStopsProcessingTimePollingDuringAllowedLateness() throws Exception {
    Duration lateness = Duration.ofHours(24);
    Duration ttl = Duration.ofHours(4).plus(Duration.ofMinutes(15)).plus(lateness).plusHours(1);
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<SessionDocument> result = env.fromData(sessionInputAt(1_000))
        .keyBy(SessionInput::getSessionId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .allowedLateness(lateness)
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction(ttl));
    @SuppressWarnings("unchecked")
    OneInputTransformation<SessionInput, SessionDocument> transformation =
        (OneInputTransformation<SessionInput, SessionDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, SessionInput, SessionDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), SessionInput::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(sessionInputAt(70_000), 70_000);
      assertThat(harness.numProcessingTimeTimers()).isEqualTo(1);

      // 首次快照发出后，无新事件时不再续订处理时间定时器
      harness.setProcessingTime(61_000);
      assertThat(harness.extractOutputValues()).hasSize(1);
      assertThat(harness.numProcessingTimeTimers()).isZero();
      harness.getOutput().clear();

      // 水位到达窗口末端时准时发出关闭快照（无需再等处理时间定时器）
      long windowEnd = 70_000 + GAP_MS - 1;
      harness.processWatermark(windowEnd);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getActionCount()).isEqualTo(1);
      });
      assertThat(harness.numProcessingTimeTimers()).isZero();
      harness.getOutput().clear();

      // 宽限期内推进 7 小时 / 14 小时处理时间，不应有定时器唤醒或重复写 ES
      harness.setProcessingTime(Duration.ofHours(7).toMillis());
      harness.setProcessingTime(Duration.ofHours(14).toMillis());
      assertThat(harness.extractOutputValues()).isEmpty();
      assertThat(harness.numProcessingTimeTimers()).isZero();
    }
  }

  @Test
  void lateEventArrivingRightBeforeCleanupFlushesBeforePurge() throws Exception {
    Duration lateness = Duration.ofHours(24);
    Duration ttl = Duration.ofHours(30);
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<SessionDocument> result = env.fromData(sessionInputAt(1_000))
        .keyBy(SessionInput::getSessionId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .allowedLateness(lateness)
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction(ttl));
    @SuppressWarnings("unchecked")
    OneInputTransformation<SessionInput, SessionDocument> transformation =
        (OneInputTransformation<SessionInput, SessionDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, SessionInput, SessionDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), SessionInput::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(sessionInputAt(70_000), 70_000);
      long windowEnd = 70_000 + GAP_MS - 1;
      harness.processWatermark(windowEnd);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getActionCount()).isEqualTo(1);
      });
      harness.getOutput().clear();

      // 在宽限期结束前收到迟到事件，但尚未推进处理时间到下一分钟，直接触发最终清理水位
      harness.setProcessingTime(100_000);
      harness.processElement(sessionInputAt(70_000), 70_000);
      assertThat(harness.numProcessingTimeTimers()).isEqualTo(1);
      harness.processWatermark(windowEnd + lateness.toMillis());
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getActionCount()).isEqualTo(2);
      });
      assertThat(harness.numProcessingTimeTimers()).isZero();
    }
  }

  @Test
  void outOfOrderMergeKeepsInitialSessionWindowId() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<SessionDocument> result = env.fromData(sessionInputAt(1_000))
        .keyBy(SessionInput::getSessionId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .allowedLateness(Duration.ofHours(2))
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction());
    @SuppressWarnings("unchecked")
    OneInputTransformation<SessionInput, SessionDocument> transformation =
        (OneInputTransformation<SessionInput, SessionDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, SessionInput, SessionDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), SessionInput::getSessionId, Types.STRING)) {
      harness.open();
      // 先收到较晚事件(70_000)，并触发首次 1 分钟快照
      harness.setProcessingTime(10_000);
      harness.processElement(sessionInputAt(70_000), 70_000);
      harness.setProcessingTime(70_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isEqualTo("70000");
        assertThat(value.getActionCount()).isEqualTo(1);
      });
      harness.getOutput().clear();

      // 后收到更早的乱序事件(50_000)，触发窗口合并使 window.getStart() 前移至 50_000
      harness.setProcessingTime(70_000);
      harness.processElement(sessionInputAt(50_000), 50_000);
      harness.setProcessingTime(130_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isEqualTo("70000");
        assertThat(value.getActionCount()).isEqualTo(2);
        assertThat(value.getMinStartTime()).isEqualTo(50_000 * TimeUtils.US_TO_MS);
      });
    }
  }

  @Test
  void outOfOrderMergeKeepsInitialViewWindowId() throws Exception {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<ViewDocument> result = env.fromData(viewInputAt(1_000))
        .keyBy(ViewInput::getViewId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .allowedLateness(Duration.ofHours(2))
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new ViewAggregateFunction(512), new ViewWindowFunction());
    @SuppressWarnings("unchecked")
    OneInputTransformation<ViewInput, ViewDocument> transformation =
        (OneInputTransformation<ViewInput, ViewDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, ViewInput, ViewDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(),
            ViewInput::getViewId,
            Types.STRING)) {
      harness.open();
      harness.setProcessingTime(10_000);
      harness.processElement(viewInputAt(70_000), 70_000);
      harness.setProcessingTime(70_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isEqualTo("70000");
        assertThat(value.getActionCount()).isEqualTo(1);
      });
      harness.getOutput().clear();

      harness.setProcessingTime(70_000);
      harness.processElement(viewInputAt(50_000), 50_000);
      harness.setProcessingTime(130_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isEqualTo("70000");
        assertThat(value.getActionCount()).isEqualTo(2);
      });
    }
  }

  @Test
  void sparseViewBitsUpgradesToDenseBitmapAndMergesAccurately() {
    SessionWindowFunctions.SessionAccumulator a = new SessionWindowFunctions.SessionAccumulator(512);
    SessionWindowFunctions.SessionAccumulator b = new SessionWindowFunctions.SessionAccumulator(512);
    for (int i = 0; i < 10; i++) {
      a.markView("view-" + i);
    }
    // 10 个不同 View 保持稀疏数组（<= 16），远小于 256 words 稠密位图。
    assertThat(a.getViewBits().length).isLessThanOrEqualTo(16);
    assertThat(a.viewCardinality()).isEqualTo(10);

    // 重复写入相同 viewId 不增加长度。
    a.markView("view-0");
    assertThat(a.viewCardinality()).isEqualTo(10);

    // b 写入另外 12 个（其中 2 个与 a 重叠），合并后共 20 个不同 View，自动升级为 256 words 稠密位图。
    for (int i = 8; i < 20; i++) {
      b.markView("view-" + i);
    }
    a.mergeViewBits(b.getViewBits());
    assertThat(a.getViewBits().length).isEqualTo(256);
    assertThat(a.viewCardinality()).isEqualTo(20);
  }

  private static SessionInput sessionInputAt(long timestampMs) {
    return SessionInput.from(eventAt(timestampMs), 512);
  }

  private static ViewInput viewInputAt(long timestampMs) {
    return ViewInput.from(eventAt(timestampMs), 512);
  }

  private static RumEvent eventAt(long timestampMs) {
    Span span = new Span();
    span.setBkBizId(1);
    span.setAppName("app");
    span.setAttributes(Map.of("span_type", "action", "view.id", "view"));
    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setSpanType("action");
    event.setSessionId("session");
    event.setEventTime(timestampMs * TimeUtils.US_TO_MS);
    return event;
  }
}
