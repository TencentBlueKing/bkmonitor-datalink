// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.window;

import com.tencent.bk.bkmonitor.rum.aggregation.SessionAggregate;
import com.tencent.bk.bkmonitor.rum.aggregation.SessionAggregator;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.SessionDocument;
import com.tencent.bk.bkmonitor.rum.model.SessionInput;
import com.tencent.bk.bkmonitor.rum.monitoring.QpsMetrics;
import java.time.Duration;
import java.util.BitSet;
import lombok.Data;
import org.apache.flink.api.common.functions.AggregateFunction;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.state.MapState;
import org.apache.flink.api.common.state.MapStateDescriptor;
import org.apache.flink.metrics.Counter;
import org.apache.flink.metrics.MetricGroup;
import org.apache.flink.streaming.api.functions.windowing.ProcessWindowFunction;
import org.apache.flink.streaming.api.windowing.windows.TimeWindow;
import org.apache.flink.util.Collector;

/** Session 窗口的增量聚合、合并与快照输出。 */
public final class SessionWindowFunctions {
  private SessionWindowFunctions() {}

  private static final int VIEW_BITMAP_WORDS = 16384 / Long.SIZE;
  private static final String SESSION_EMITTED_COUNTS_STATE_NAME =
      "session-last-emitted-event-counts";
  private static final MapStateDescriptor<Long, Long> DEFAULT_SESSION_EMITTED_COUNTS =
      WindowSupport.emittedCountsDescriptor(SESSION_EMITTED_COUNTS_STATE_NAME, WindowSupport.DEFAULT_EMITTED_COUNTS_TTL);
  /** Session 窗口增量累加器（全 POJO 字段，避免 Kryo 退化）。 */
  @Data
  public static class SessionAccumulator {
    private SessionAggregate document;
    private long[] viewBits;
    private long eventCount;
    /** 窗口首次进入事件时的创建时间与进程内单调序号，合并窗口时用于保留更早创建窗口的稳定 windowId。 */
    private long createdAtMs;
    private long createdSeq;

    public SessionAccumulator() {}

    public SessionAccumulator(int maxStringChars) {
      this.document = new SessionAggregate(maxStringChars);
    }

    public void markCreatedIfAbsent() {
      if (createdAtMs == 0L) {
        createdAtMs = System.currentTimeMillis();
        createdSeq = WindowSupport.nextCreationSequence();
      }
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

  /** Session 增量聚合函数，将窗口状态从 O(N) 原始事件收敛为 O(1) 累加器。 */
  public static final class SessionAggregateFunction
      implements AggregateFunction<SessionInput, SessionAccumulator, SessionAccumulator> {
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
    public SessionAccumulator add(SessionInput event, SessionAccumulator accumulator) {
      if (accumulator.getDocument() == null) {
        accumulator.setDocument(new SessionAggregate(maxStringChars));
      }
      SessionAggregate doc = accumulator.getDocument();
      if (doc.getWindowId() == null && event != null) {
        doc.setWindowId(WindowSupport.initialWindowId(event.getEventTime()));
      }
      accumulator.markCreatedIfAbsent();
      SessionAggregator.add(doc, event);
      accumulator.setEventCount(accumulator.getEventCount() + 1L);
      if (event != null) {
        String viewId = event.getViewId();
        if (viewId != null && !viewId.isEmpty()) {
          accumulator.markView(viewId);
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
      SessionAccumulator earlier =
          WindowSupport.isEarlier(b.getCreatedAtMs(), b.getCreatedSeq(), a.getCreatedAtMs(), a.getCreatedSeq())
              ? b
              : a;
      SessionAccumulator later = earlier == a ? b : a;
      SessionAggregator.merge(earlier.getDocument(), later.getDocument());
      if (earlier.getDocument().getWindowId() == null) {
        earlier.getDocument().setWindowId(later.getDocument().getWindowId());
      }
      earlier.mergeViewBits(later.getViewBits());
      earlier.setEventCount(earlier.getEventCount() + later.getEventCount());
      return earlier;
    }
  }

  /** Session 增量窗口快照发射器，配合 {@link SessionAggregateFunction} 使用。 */
  public static final class SessionWindowFunction
      extends ProcessWindowFunction<SessionAccumulator, SessionDocument, String, TimeWindow> {
    private static final long serialVersionUID = 1L;
    private final MapStateDescriptor<Long, Long> emittedCountsDescriptor;
    private transient QpsMetrics emitQps;
    private transient Counter emittedSnapshotsCounter;
    private transient Counter closedWindowsCounter;
    private transient Counter skippedUnchangedCounter;

    public SessionWindowFunction() {
      this(WindowSupport.DEFAULT_EMITTED_COUNTS_TTL);
    }

    public SessionWindowFunction(Duration emittedCountsTtl) {
      this.emittedCountsDescriptor =
          WindowSupport.emittedCountsDescriptor(SESSION_EMITTED_COUNTS_STATE_NAME, emittedCountsTtl);
    }

    @Override
    public void open(OpenContext openContext) {
      MetricGroup root = getRuntimeContext().getMetricGroup();
      this.emitQps = QpsMetrics.register(root, "session_emit");
      MetricGroup windowGroup = root.addGroup("window");
      this.emittedSnapshotsCounter = windowGroup.counter("emitted_snapshots");
      this.closedWindowsCounter = windowGroup.counter("closed_windows");
      this.skippedUnchangedCounter = windowGroup.counter("skipped_unchanged");
    }

    @Override
    public void process(
        String key,
        Context context,
        Iterable<SessionAccumulator> elements,
        Collector<SessionDocument> out)
        throws Exception {
      SessionAccumulator accumulator = elements.iterator().next();
      if (accumulator == null || accumulator.getDocument() == null) {
        return;
      }
      long updatedAt = context.currentProcessingTime();
      boolean closed = WindowSupport.windowClosed(context);
      long windowStart = context.window().getStart();
      MapState<Long, Long> emittedCounts =
          context.globalState().getMapState(emittedCountsDescriptor);
      if (!WindowSupport.shouldEmit(emittedCounts, windowStart, accumulator.getEventCount(), closed)) {
        WindowSupport.inc(skippedUnchangedCounter);
        return;
      }
      SessionAggregate summary = accumulator.getDocument();
      if (summary.getWindowId() == null) {
        summary.setWindowId(Long.toString(windowStart));
      }
      summary.setViewCount(accumulator.viewCardinality());
      out.collect(summary.toSummary(updatedAt, closed, closed ? "idle_timeout" : null));
      emittedCounts.put(windowStart, WindowSupport.EmitCursor.encode(accumulator.getEventCount(), closed));
      if (emitQps != null) {
        emitQps.mark(1L);
      }
      WindowSupport.inc(emittedSnapshotsCounter);
      if (closed) {
        WindowSupport.inc(closedWindowsCounter);
      }
    }

    @Override
    public void clear(Context context) throws Exception {
      context.globalState().getMapState(emittedCountsDescriptor).remove(context.window().getStart());
    }
  }

  /** 保留向后兼容的全量重放窗口算子（按 windowStart 隔离发射计数）。 */
  public static final class SessionSnapshotFunction
      extends ProcessWindowFunction<RumEvent, SessionDocument, String, TimeWindow> {
    private static final long serialVersionUID = 1L;
    private final int maxStringChars;

    public SessionSnapshotFunction(int maxStringChars) {
      this.maxStringChars = maxStringChars;
    }

    @Override
    public void process(
        String key, Context context, Iterable<RumEvent> events, Collector<SessionDocument> out)
        throws Exception {
      SessionAggregate summary = new SessionAggregate(maxStringChars);
      long windowStart = context.window().getStart();
      summary.setWindowId(Long.toString(windowStart));
      BitSet views = new BitSet(16384);
      long eventCount = 0L;
      for (RumEvent event : events) {
        SessionAggregator.add(summary, event);
        eventCount++;
        String viewId = event.viewId();
        if (!viewId.isEmpty()) {
          views.set(SessionAggregator.viewBucket(viewId));
        }
      }
      summary.setViewCount(views.cardinality());
      long updatedAt = context.currentProcessingTime();
      boolean closed = WindowSupport.windowClosed(context);
      MapState<Long, Long> emittedCounts =
          context.globalState().getMapState(DEFAULT_SESSION_EMITTED_COUNTS);
      if (!WindowSupport.shouldEmit(emittedCounts, windowStart, eventCount, closed)) {
        return;
      }
      out.collect(summary.toSummary(updatedAt, closed, closed ? "idle_timeout" : null));
      emittedCounts.put(windowStart, WindowSupport.EmitCursor.encode(eventCount, closed));
    }

    @Override
    public void clear(Context context) throws Exception {
      context
          .globalState()
          .getMapState(DEFAULT_SESSION_EMITTED_COUNTS)
          .remove(context.window().getStart());
    }
  }
}
