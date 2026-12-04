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
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction.SessionAggregateFunction;
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction.SessionWindowFunction;
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction.ViewAggregateFunction;
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction.ViewWindowFunction;
import java.time.Duration;
import java.util.List;
import java.util.Map;
import org.apache.flink.api.common.typeinfo.Types;
import org.apache.flink.streaming.api.datastream.SingleOutputStreamOperator;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.transformations.OneInputTransformation;
import org.apache.flink.streaming.api.windowing.assigners.ProcessingTimeSessionWindows;
import org.apache.flink.streaming.api.windowing.triggers.ContinuousProcessingTimeTrigger;
import org.apache.flink.streaming.util.KeyedOneInputStreamOperatorTestHarness;
import org.junit.jupiter.api.Test;

class SessionWindowTest {
  @Test
  void emitsCumulativeSnapshotsAndClosesAfterInactivity() throws Exception {
    RumEvent event = event();
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<SessionEvent> result = env.fromData(event)
        .keyBy(value -> value.getSessionId())
        .window(ProcessingTimeSessionWindows.withGap(Duration.ofMinutes(15)))
        .trigger(ContinuousProcessingTimeTrigger.of(Duration.ofMinutes(1)))
        .aggregate(new SessionAggregateFunction(512), new SessionWindowFunction());
    @SuppressWarnings("unchecked") // The transformation is created by the window operator above.
    OneInputTransformation<RumEvent, SessionEvent> transformation =
        (OneInputTransformation<RumEvent, SessionEvent>) result.getTransformation();
    try (KeyedOneInputStreamOperatorTestHarness<String, RumEvent, SessionEvent> harness =
        new KeyedOneInputStreamOperatorTestHarness<>(
            transformation.getOperatorFactory(), RumEvent::getSessionId, Types.STRING)) {
      harness.open();
      harness.setProcessingTime(1_000);
      harness.processElement(event, 0);
      harness.setProcessingTime(60_000);
      List<SessionEvent> first = harness.extractOutputValues();
      assertThat(first).hasSize(1);
      assertThat(first.get(0).getActionCount()).isEqualTo(1);
      assertThat(first.get(0).isClosed()).isFalse();
      String windowId = first.get(0).getWindowId();
      harness.getOutput().clear();
      harness.setProcessingTime(70_000);
      harness.processElement(event(), 0);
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
      harness.setProcessingTime(969_998);
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.setProcessingTime(969_999);
      List<SessionEvent> closed = harness.extractOutputValues();
      assertThat(closed).hasSize(1);
      assertThat(closed.get(0).isClosed()).isTrue();
      assertThat(closed.get(0).getActionCount()).isEqualTo(2);
      assertThat(closed.get(0).getWindowId()).isEqualTo(windowId);
      harness.getOutput().clear();
      harness.setProcessingTime(971_000);
      harness.processElement(event(), 0);
      harness.setProcessingTime(971_100);
      harness.processElement(event(), 0);
      harness.setProcessingTime(1_020_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getWindowId()).isNotEqualTo(windowId);
        assertThat(value.getActionCount()).isEqualTo(2);
      });
    }
  }

  @Test
  void viewAccumulatesAndClosesAfterInactivity() throws Exception {
    RumEvent event = event();
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    SingleOutputStreamOperator<ViewEventDocument> result = env.fromData(event)
        .keyBy(value -> value.getSpan().getAttributes().get("view.id").toString())
        .window(ProcessingTimeSessionWindows.withGap(Duration.ofMinutes(15)))
        .trigger(ContinuousProcessingTimeTrigger.of(Duration.ofMinutes(1)))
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
      harness.processElement(event, 0);
      harness.setProcessingTime(60_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getActionCount()).isEqualTo(1);
        assertThat(value.isClosed()).isFalse();
      });
      harness.getOutput().clear();
      harness.setProcessingTime(70_000);
      harness.processElement(event(), 0);
      harness.setProcessingTime(120_000);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getActionCount()).isEqualTo(2);
        assertThat(value.isClosed()).isFalse();
      });
      harness.getOutput().clear();
      for (long time = 180_000; time <= 960_000; time += 60_000) {
        harness.setProcessingTime(time);
      }
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.getOutput().clear();
      harness.setProcessingTime(969_999);
      assertThat(harness.extractOutputValues()).singleElement().satisfies(value -> {
        assertThat(value.getActionCount()).isEqualTo(2);
        assertThat(value.isClosed()).isTrue();
        assertThat(value.getCloseReason()).isEqualTo("idle_timeout");
      });
    }
  }

  private static RumEvent event() {
    Span span = new Span();
    span.setBkBizId(1);
    span.setAppName("app");
    span.setAttributes(Map.of("span_type", "action", "view.id", "view"));
    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setSpanType("action");
    event.setSessionId("session");
    event.setEventTime(1_000_000);
    return event;
  }
}
