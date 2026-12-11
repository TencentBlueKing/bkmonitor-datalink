// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.process.window;

import com.tencent.bk.bkmonitor.rum.aggregation.SessionAggregator;
import com.tencent.bk.bkmonitor.rum.aggregation.ViewAggregator;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.SessionEvent;
import com.tencent.bk.bkmonitor.rum.model.SessionEventDocument;
import com.tencent.bk.bkmonitor.rum.model.ViewEventDocument;
import java.time.Duration;
import java.util.BitSet;
import java.util.Map;
import lombok.Data;
import org.apache.flink.api.common.functions.AggregateFunction;
import org.apache.flink.api.common.state.MapState;
import org.apache.flink.api.common.state.MapStateDescriptor;
import org.apache.flink.api.common.state.StateTtlConfig;
import org.apache.flink.streaming.api.functions.windowing.ProcessWindowFunction;
import org.apache.flink.streaming.api.windowing.windows.TimeWindow;
import org.apache.flink.util.Collector;

/**
 * Flink Session Window 的 Session / View 增量聚合与快照生成器。
 *
 * <p>生产拓扑使用 {@link SessionAggregateFunction} / {@link ViewAggregateFunction} 配合
 * {@link SessionWindowFunction} / {@link ViewWindowFunction} 做 O(1) 增量预聚合，避免在窗口状态中
 * 全量缓存原始 {@link RumEvent} 及每分钟 O(N²) 重放；由于 Merging Window 不允许使用
 * {@code windowState()}，窗口级发射计数保存在按 {@code window.getStart()} 隔离且带 TTL 兜底的
 * {@code MapState} 中。
 */
public final class RumWindowProcessFunction {
  private static final int VIEW_BITMAP_WORDS = 16384 / Long.SIZE;
  private static final MapStateDescriptor<Long, Long> SESSION_EMITTED_COUNTS =
      emittedCountsDescriptor("session-last-emitted-event-counts");
  private static final MapStateDescriptor<Long, Long> VIEW_EMITTED_COUNTS =
      emittedCountsDescriptor("view-last-emitted-event-counts");

  private static MapStateDescriptor<Long, Long> emittedCountsDescriptor(String name) {
    MapStateDescriptor<Long, Long> descriptor =
        new MapStateDescriptor<>(name, Long.class, Long.class);
    descriptor.enableTimeToLive(
        StateTtlConfig.newBuilder(Duration.ofHours(24))
            .cleanupFullSnapshot()
            .cleanupInRocksdbCompactFilter(1000L)
            .build());
    return descriptor;
  }

  private RumWindowProcessFunction() {}

  /** Session 窗口增量累加器（全 POJO 字段，避免 Kryo 退化）。 */
  @Data
  public static class SessionAccumulator {
    private SessionEventDocument document;
    private long[] viewBits;
    private long eventCount;

    public SessionAccumulator() {}

    public SessionAccumulator(int maxStringChars) {
      this.document = new SessionEventDocument(maxStringChars);
    }

    public void markView(String viewId) {
      if (viewId == null || viewId.isEmpty()) {
        return;
      }
      if (viewBits == null) {
        viewBits = new long[VIEW_BITMAP_WORDS];
      }
      int bucket = SessionAggregator.viewBucket(viewId);
      viewBits[bucket >>> 6] |= (1L << (bucket & 63));
    }

    public int viewCardinality() {
      if (viewBits == null) {
        return 0;
      }
      int count = 0;
      for (long word : viewBits) {
        count += Long.bitCount(word);
      }
      return count;
    }

    public void mergeViewBits(long[] other) {
      if (other == null) {
        return;
      }
      if (viewBits == null) {
        viewBits = other.clone();
        return;
      }
      int len = Math.min(viewBits.length, other.length);
      for (int i = 0; i < len; i++) {
        viewBits[i] |= other[i];
      }
    }
  }

  /** View 窗口增量累加器（全 POJO 字段）。 */
  @Data
  public static class ViewAccumulator {
    private ViewEventDocument document;
    private long eventCount;

    public ViewAccumulator() {}

    public static ViewAccumulator empty() {
      ViewAccumulator acc = new ViewAccumulator();
      acc.setDocument(new ViewEventDocument());
      return acc;
    }
  }

  /** Session 增量聚合函数，将窗口状态从 O(N) 原始事件收敛为 O(1) 累加器。 */
  public static final class SessionAggregateFunction
      implements AggregateFunction<RumEvent, SessionAccumulator, SessionAccumulator> {
    private static final long serialVersionUID = 1L;
    private final int maxStringChars;

    public SessionAggregateFunction(int maxStringChars) {
      this.maxStringChars = maxStringChars;
    }

    @Override
    public SessionAccumulator createAccumulator() {
      return new SessionAccumulator(maxStringChars);
    }

    @Override
    public SessionAccumulator add(RumEvent event, SessionAccumulator accumulator) {
      if (accumulator.getDocument() == null) {
        accumulator.setDocument(new SessionEventDocument(maxStringChars));
      }
      SessionAggregator.add(accumulator.getDocument(), event);
      accumulator.setEventCount(accumulator.getEventCount() + 1L);
      if (event != null && event.getSpan() != null) {
        Map<String, Object> attributes = event.getSpan().getAttributes();
        if (attributes != null && attributes.get("view.id") != null) {
          String viewId = attributes.get("view.id").toString().trim();
          if (!viewId.isEmpty()) {
            accumulator.markView(viewId);
          }
        }
      }
      return accumulator;
    }

    @Override
    public SessionAccumulator getResult(SessionAccumulator accumulator) {
      return accumulator;
    }

    @Override
    public SessionAccumulator merge(SessionAccumulator a, SessionAccumulator b) {
      if (a.getDocument() == null) {
        return b;
      }
      if (b.getDocument() == null) {
        return a;
      }
      SessionAggregator.merge(a.getDocument(), b.getDocument());
      a.mergeViewBits(b.getViewBits());
      a.setEventCount(a.getEventCount() + b.getEventCount());
      return a;
    }
  }

  /** Session 增量窗口快照发射器，配合 {@link SessionAggregateFunction} 使用。 */
  public static final class SessionWindowFunction
      extends ProcessWindowFunction<SessionAccumulator, SessionEvent, String, TimeWindow> {
    private static final long serialVersionUID = 1L;

    @Override
    public void process(
        String key,
        Context context,
        Iterable<SessionAccumulator> elements,
        Collector<SessionEvent> out)
        throws Exception {
      SessionAccumulator accumulator = elements.iterator().next();
      if (accumulator == null || accumulator.getDocument() == null) {
        return;
      }
      long now = context.currentProcessingTime();
      boolean closed = now >= context.window().maxTimestamp();
      long windowStart = context.window().getStart();
      MapState<Long, Long> emittedCounts =
          context.globalState().getMapState(SESSION_EMITTED_COUNTS);
      if (!shouldEmit(emittedCounts, windowStart, accumulator.getEventCount(), closed)) {
        return;
      }
      SessionEventDocument summary = accumulator.getDocument();
      summary.setWindowId(Long.toString(windowStart));
      summary.setViewCount(accumulator.viewCardinality());
      out.collect(summary.toSummary(now, closed, closed ? "idle_timeout" : null));
      emittedCounts.put(windowStart, accumulator.getEventCount());
    }

    @Override
    public void clear(Context context) throws Exception {
      context.globalState().getMapState(SESSION_EMITTED_COUNTS).remove(context.window().getStart());
    }
  }

  /** View 增量聚合函数，将窗口状态从 O(N) 原始事件收敛为 O(1) 累加器。 */
  public static final class ViewAggregateFunction
      implements AggregateFunction<RumEvent, ViewAccumulator, ViewAccumulator> {
    private static final long serialVersionUID = 1L;
    private final int maxStringChars;

    public ViewAggregateFunction(int maxStringChars) {
      this.maxStringChars = maxStringChars;
    }

    @Override
    public ViewAccumulator createAccumulator() {
      return ViewAccumulator.empty();
    }

    @Override
    public ViewAccumulator add(RumEvent event, ViewAccumulator accumulator) {
      if (accumulator.getDocument() == null) {
        accumulator.setDocument(new ViewEventDocument());
      }
      ViewEventDocument doc = accumulator.getDocument();
      accumulator.setEventCount(accumulator.getEventCount() + 1L);
      if (doc.getViewId() == null
          && event != null
          && event.getSpan() != null
          && event.getSpan().getAttributes() != null
          && event.getSpan().getAttributes().get("view.id") != null) {
        String viewId = event.getSpan().getAttributes().get("view.id").toString().trim();
        if (!viewId.isEmpty()) {
          doc.setViewId(viewId);
        }
      }
      ViewAggregator.add(doc, event, maxStringChars);
      return accumulator;
    }

    @Override
    public ViewAccumulator getResult(ViewAccumulator accumulator) {
      return accumulator;
    }

    @Override
    public ViewAccumulator merge(ViewAccumulator a, ViewAccumulator b) {
      if (a.getDocument() == null) {
        return b;
      }
      if (b.getDocument() == null) {
        return a;
      }
      ViewAggregator.merge(a.getDocument(), b.getDocument());
      a.setEventCount(a.getEventCount() + b.getEventCount());
      return a;
    }
  }

  /** View 增量窗口快照发射器，配合 {@link ViewAggregateFunction} 使用。 */
  public static final class ViewWindowFunction
      extends ProcessWindowFunction<ViewAccumulator, ViewEventDocument, String, TimeWindow> {
    private static final long serialVersionUID = 1L;

    @Override
    public void process(
        String key,
        Context context,
        Iterable<ViewAccumulator> elements,
        Collector<ViewEventDocument> out)
        throws Exception {
      ViewAccumulator accumulator = elements.iterator().next();
      if (accumulator == null || accumulator.getDocument() == null) {
        return;
      }
      long now = context.currentProcessingTime();
      boolean closed = now >= context.window().maxTimestamp();
      long windowStart = context.window().getStart();
      MapState<Long, Long> emittedCounts = context.globalState().getMapState(VIEW_EMITTED_COUNTS);
      if (!shouldEmit(emittedCounts, windowStart, accumulator.getEventCount(), closed)) {
        return;
      }
      ViewEventDocument summary = accumulator.getDocument();
      summary.setWindowId(Long.toString(windowStart));
      if (closed) {
        summary.setCloseReason("idle_timeout");
      }
      out.collect(summary.toSummary(now, closed));
      emittedCounts.put(windowStart, accumulator.getEventCount());
    }

    @Override
    public void clear(Context context) throws Exception {
      context.globalState().getMapState(VIEW_EMITTED_COUNTS).remove(context.window().getStart());
    }
  }

  /** 保留向后兼容的全量重放窗口算子（按 windowStart 隔离发射计数）。 */
  public static final class SessionSnapshot
      extends ProcessWindowFunction<RumEvent, SessionEvent, String, TimeWindow> {
    private static final long serialVersionUID = 1L;
    private final int maxStringChars;

    public SessionSnapshot(int maxStringChars) {
      this.maxStringChars = maxStringChars;
    }

    @Override
    public void process(
        String key, Context context, Iterable<RumEvent> events, Collector<SessionEvent> out)
        throws Exception {
      SessionEventDocument summary = new SessionEventDocument(maxStringChars);
      long windowStart = context.window().getStart();
      summary.setWindowId(Long.toString(windowStart));
      BitSet views = new BitSet(16384);
      long eventCount = 0L;
      for (RumEvent event : events) {
        SessionAggregator.add(summary, event);
        eventCount++;
        Map<String, Object> attributes = event.getSpan().getAttributes();
        if (attributes != null && attributes.get("view.id") != null) {
          String viewId = attributes.get("view.id").toString().trim();
          if (!viewId.isEmpty()) {
            views.set(SessionAggregator.viewBucket(viewId));
          }
        }
      }
      summary.setViewCount(views.cardinality());
      long now = context.currentProcessingTime();
      boolean closed = now >= context.window().maxTimestamp();
      MapState<Long, Long> emittedCounts =
          context.globalState().getMapState(SESSION_EMITTED_COUNTS);
      if (!shouldEmit(emittedCounts, windowStart, eventCount, closed)) {
        return;
      }
      out.collect(summary.toSummary(now, closed, closed ? "idle_timeout" : null));
      emittedCounts.put(windowStart, eventCount);
    }

    @Override
    public void clear(Context context) throws Exception {
      context.globalState().getMapState(SESSION_EMITTED_COUNTS).remove(context.window().getStart());
    }
  }

  /** 保留向后兼容的全量重放窗口算子（按 windowStart 隔离发射计数与 viewId trim）。 */
  public static final class ViewSnapshot
      extends ProcessWindowFunction<RumEvent, ViewEventDocument, String, TimeWindow> {
    private static final long serialVersionUID = 1L;

    @Override
    public void process(
        String key, Context context, Iterable<RumEvent> events, Collector<ViewEventDocument> out)
        throws Exception {
      ViewEventDocument summary = new ViewEventDocument();
      long windowStart = context.window().getStart();
      summary.setWindowId(Long.toString(windowStart));
      long eventCount = 0L;
      for (RumEvent event : events) {
        eventCount++;
        if (summary.getViewId() == null) {
          summary.setViewId(event.getSpan().getAttributes().get("view.id").toString().trim());
        }
        ViewAggregator.add(summary, event);
      }
      long now = context.currentProcessingTime();
      boolean closed = now >= context.window().maxTimestamp();
      if (closed) {
        summary.setCloseReason("idle_timeout");
      }
      MapState<Long, Long> emittedCounts = context.globalState().getMapState(VIEW_EMITTED_COUNTS);
      if (!shouldEmit(emittedCounts, windowStart, eventCount, closed)) {
        return;
      }
      out.collect(summary.toSummary(now, closed));
      emittedCounts.put(windowStart, eventCount);
    }

    @Override
    public void clear(Context context) throws Exception {
      context.globalState().getMapState(VIEW_EMITTED_COUNTS).remove(context.window().getStart());
    }
  }

  private static boolean shouldEmit(
      MapState<Long, Long> emittedCounts, long windowStart, long eventCount, boolean closed)
      throws Exception {
    Long previousCount = emittedCounts.get(windowStart);
    return closed || previousCount == null || previousCount != eventCount;
  }
}
