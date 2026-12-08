// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.process;

import static org.assertj.core.api.Assertions.assertThat;

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.SessionEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.ViewEventDocument;
import com.tencent.bk.bkmonitor.rum.process.window.BoundedEventTimeSessionWindows;
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction.SessionAggregateFunction;
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction.SessionWindowFunction;
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction.ViewAggregateFunction;
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction.ViewWindowFunction;
import com.tencent.bk.bkmonitor.rum.process.window.SessionSnapshotTrigger;
import com.tencent.bk.bkmonitor.rum.utils.TimeUtils;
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
    SingleOutputStreamOperator<SessionEvent> result = env.fromData(eventAt(1_000))
        .keyBy(value -> value.getSessionId())
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction());
    @SuppressWarnings("unchecked") // The transformation is created by the window operator above.
    OneInputTransformation<RumEvent, SessionEvent> transformation =
        (OneInputTransformation<RumEvent, SessionEvent>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, RumEvent, SessionEvent> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), RumEvent::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(eventAt(1_000), 1_000);
      harness.setProcessingTime(60_000);
      List<SessionEvent> first = harness.extractOutputValues();
      assertThat(first).hasSize(1);
      assertThat(first.get(0).getActionCount()).isEqualTo(1);
      assertThat(first.get(0).isClosed()).isFalse();
      String windowId = first.get(0).getWindowId();
      assertThat(windowId).isEqualTo("1000");
      harness.getOutput().clear();
      harness.setProcessingTime(70_000);
      harness.processElement(eventAt(70_000), 70_000);
      harness.setProcessingTime(120_000);
      List<SessionEvent> second = harness.extractOutputValues();
      assertThat(second).hasSize(1);
      assertThat(second.get(0).getActionCount()).isEqualTo(2);
      assertThat(second.get(0).getWindowId()).isEqualTo(windowId);
      harness.getOutput().clear();
      for (long time = 180_000; time <= 960_000; time += 60_000) {
        harness.setProcessingTime(time);
      }
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.getOutput().clear();
      long windowEnd = 70_000 + GAP_MS - 1;
      harness.processWatermark(windowEnd - 1);
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.processWatermark(windowEnd);
      List<SessionEvent> closed = harness.extractOutputValues();
      assertThat(closed).hasSize(1);
      assertThat(closed.get(0).isClosed()).isTrue();
      assertThat(closed.get(0).getActionCount()).isEqualTo(2);
      assertThat(closed.get(0).getWindowId()).isEqualTo(windowId);
      harness.getOutput().clear();
      harness.processElement(eventAt(1_000), 1_000);
      harness.setProcessingTime(971_000);
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.processElement(eventAt(971_000), 971_000);
      harness.processElement(eventAt(971_100), 971_100);
      harness.setProcessingTime(1_020_000);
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
    SingleOutputStreamOperator<ViewEventDocument> result = env.fromData(eventAt(1_000))
        .keyBy(value -> value.getSpan().getAttributes().get("view.id").toString())
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new ViewAggregateFunction(512), new ViewWindowFunction());
    @SuppressWarnings("unchecked") // The transformation is created by the window operator above.
    OneInputTransformation<RumEvent, ViewEventDocument> transformation =
        (OneInputTransformation<RumEvent, ViewEventDocument>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, RumEvent, ViewEventDocument> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(),
            value -> value.getSpan().getAttributes().get("view.id").toString(),
            Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(eventAt(1_000), 1_000);
      harness.setProcessingTime(60_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getActionCount()).isEqualTo(1);
        assertThat(value.isClosed()).isFalse();
        assertThat(value.getWindowId()).isEqualTo("1000");
      });
      harness.getOutput().clear();
      harness.setProcessingTime(70_000);
      harness.processElement(eventAt(70_000), 70_000);
      harness.setProcessingTime(120_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getActionCount()).isEqualTo(2);
        assertThat(value.isClosed()).isFalse();
        assertThat(value.getWindowId()).isEqualTo("1000");
      });
      harness.getOutput().clear();
      for (long time = 180_000; time <= 960_000; time += 60_000) {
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
    SingleOutputStreamOperator<SessionEvent> result = env.fromData(eventAt(1_000))
        .keyBy(RumEvent::getSessionId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), maxDuration))
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction());
    @SuppressWarnings("unchecked")
    OneInputTransformation<RumEvent, SessionEvent> transformation =
        (OneInputTransformation<RumEvent, SessionEvent>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, RumEvent, SessionEvent> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), RumEvent::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(eventAt(1_000), 1_000);
      harness.processElement(eventAt(50_000), 50_000);
      harness.setProcessingTime(60_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isEqualTo("1000");
        assertThat(value.getActionCount()).isEqualTo(2);
      });
      harness.getOutput().clear();
      harness.processElement(eventAt(101_000), 101_000);
      harness.setProcessingTime(120_000);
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
    SingleOutputStreamOperator<SessionEvent> result = env.fromData(eventAt(1_000))
        .keyBy(RumEvent::getSessionId)
        .window(BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4)))
        .allowedLateness(lateness)
        .trigger(SessionSnapshotTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction());
    @SuppressWarnings("unchecked")
    OneInputTransformation<RumEvent, SessionEvent> transformation =
        (OneInputTransformation<RumEvent, SessionEvent>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, RumEvent, SessionEvent> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), RumEvent::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(eventAt(70_000), 70_000);
      harness.setProcessingTime(60_000);
      harness.getOutput().clear();
      long windowEnd = 70_000 + GAP_MS - 1;
      harness.processWatermark(windowEnd);
      harness.setProcessingTime(120_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getWindowId()).isEqualTo("70000");
        assertThat(value.getActionCount()).isEqualTo(1);
      });
      harness.getOutput().clear();
      harness.processElement(eventAt(70_000), 70_000);
      harness.setProcessingTime(180_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getWindowId()).isEqualTo("70000");
        assertThat(value.getActionCount()).isEqualTo(2);
      });
      harness.getOutput().clear();
      harness.processWatermark(windowEnd + lateness.toMillis());
      harness.processElement(eventAt(70_000), 70_000);
      harness.setProcessingTime(240_000);
      assertThat(harness.extractOutputValues()).isEmpty();
    }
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
