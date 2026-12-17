// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.window;

import com.tencent.bk.bkmonitor.rum.aggregation.ViewAggregator;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.ViewDocument;
import com.tencent.bk.bkmonitor.rum.model.ViewInput;
import com.tencent.bk.bkmonitor.rum.monitoring.QpsMetrics;
import java.time.Duration;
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

/** View 窗口的增量聚合、合并与快照输出。 */
public final class ViewWindowFunctions {
  private ViewWindowFunctions() {}

  private static final String VIEW_EMITTED_COUNTS_STATE_NAME = "view-last-emitted-event-counts";
  private static final MapStateDescriptor<Long, Long> DEFAULT_VIEW_EMITTED_COUNTS =
      WindowSupport.emittedCountsDescriptor(VIEW_EMITTED_COUNTS_STATE_NAME, WindowSupport.DEFAULT_EMITTED_COUNTS_TTL);
  /** View 窗口增量累加器（全 POJO 字段）。 */
  @Data
  public static class ViewAccumulator {
    private ViewDocument document;
    private long eventCount;
    /** 窗口首次进入事件时的创建时间与进程内单调序号，合并窗口时用于保留更早创建窗口的稳定 windowId。 */
    private long createdAtMs;
    private long createdSeq;

    public ViewAccumulator() {}

    public static ViewAccumulator empty() {
      ViewAccumulator acc = new ViewAccumulator();
      acc.setDocument(new ViewDocument());
      return acc;
    }

    public void markCreatedIfAbsent() {
      if (createdAtMs == 0L) {
        createdAtMs = System.currentTimeMillis();
        createdSeq = WindowSupport.nextCreationSequence();
      }
    }
  }

  /** View 增量聚合函数，将窗口状态从 O(N) 原始事件收敛为 O(1) 累加器。 */
  public static final class ViewAggregateFunction
      implements AggregateFunction<ViewInput, ViewAccumulator, ViewAccumulator> {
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
    public ViewAccumulator add(ViewInput event, ViewAccumulator accumulator) {
      if (accumulator.getDocument() == null) {
        accumulator.setDocument(new ViewDocument());
      }
      ViewDocument doc = accumulator.getDocument();
      if (doc.getWindowId() == null && event != null) {
        doc.setWindowId(WindowSupport.initialWindowId(event.getEventTime()));
      }
      accumulator.markCreatedIfAbsent();
      accumulator.setEventCount(accumulator.getEventCount() + 1L);
      if (doc.getViewId() == null && event != null) {
        String viewId = event.getViewId();
        if (viewId != null && !viewId.isEmpty()) {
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
      ViewAccumulator earlier =
          WindowSupport.isEarlier(b.getCreatedAtMs(), b.getCreatedSeq(), a.getCreatedAtMs(), a.getCreatedSeq())
              ? b
              : a;
      ViewAccumulator later = earlier == a ? b : a;
      ViewAggregator.merge(earlier.getDocument(), later.getDocument());
      if (earlier.getDocument().getWindowId() == null) {
        earlier.getDocument().setWindowId(later.getDocument().getWindowId());
      }
      earlier.setEventCount(earlier.getEventCount() + later.getEventCount());
      return earlier;
    }
  }

  /** View 增量窗口快照发射器，配合 {@link ViewAggregateFunction} 使用。 */
  public static final class ViewWindowFunction
      extends ProcessWindowFunction<ViewAccumulator, ViewDocument, String, TimeWindow> {
    private static final long serialVersionUID = 1L;
    private final MapStateDescriptor<Long, Long> emittedCountsDescriptor;
    private transient QpsMetrics emitQps;
    private transient Counter emittedSnapshotsCounter;
    private transient Counter closedWindowsCounter;
    private transient Counter skippedUnchangedCounter;

    public ViewWindowFunction() {
      this(WindowSupport.DEFAULT_EMITTED_COUNTS_TTL);
    }

    public ViewWindowFunction(Duration emittedCountsTtl) {
      this.emittedCountsDescriptor =
          WindowSupport.emittedCountsDescriptor(VIEW_EMITTED_COUNTS_STATE_NAME, emittedCountsTtl);
    }

    @Override
    public void open(OpenContext openContext) {
      MetricGroup root = getRuntimeContext().getMetricGroup();
      this.emitQps = QpsMetrics.register(root, "view_emit");
      MetricGroup windowGroup = root.addGroup("window");
      this.emittedSnapshotsCounter = windowGroup.counter("emitted_snapshots");
      this.closedWindowsCounter = windowGroup.counter("closed_windows");
      this.skippedUnchangedCounter = windowGroup.counter("skipped_unchanged");
    }

    @Override
    public void process(
        String key,
        Context context,
        Iterable<ViewAccumulator> elements,
        Collector<ViewDocument> out)
        throws Exception {
      ViewAccumulator accumulator = elements.iterator().next();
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
      ViewDocument summary = accumulator.getDocument();
      if (summary.getWindowId() == null) {
        summary.setWindowId(Long.toString(windowStart));
      }
      if (closed) {
        summary.setCloseReason("idle_timeout");
      }
      out.collect(summary.toSummary(updatedAt, closed));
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

  /** 保留向后兼容的全量重放窗口算子（按 windowStart 隔离发射计数与 viewId trim）。 */
  public static final class ViewSnapshotFunction
      extends ProcessWindowFunction<RumEvent, ViewDocument, String, TimeWindow> {
    private static final long serialVersionUID = 1L;

    @Override
    public void process(
        String key, Context context, Iterable<RumEvent> events, Collector<ViewDocument> out)
        throws Exception {
      ViewDocument summary = new ViewDocument();
      long windowStart = context.window().getStart();
      summary.setWindowId(Long.toString(windowStart));
      long eventCount = 0L;
      for (RumEvent event : events) {
        eventCount++;
        if (summary.getViewId() == null) {
          summary.setViewId(event.viewId());
        }
        ViewAggregator.add(summary, event);
      }
      long updatedAt = context.currentProcessingTime();
      boolean closed = WindowSupport.windowClosed(context);
      if (closed) {
        summary.setCloseReason("idle_timeout");
      }
      MapState<Long, Long> emittedCounts =
          context.globalState().getMapState(DEFAULT_VIEW_EMITTED_COUNTS);
      if (!WindowSupport.shouldEmit(emittedCounts, windowStart, eventCount, closed)) {
        return;
      }
      out.collect(summary.toSummary(updatedAt, closed));
      emittedCounts.put(windowStart, WindowSupport.EmitCursor.encode(eventCount, closed));
    }

    @Override
    public void clear(Context context) throws Exception {
      context
          .globalState()
          .getMapState(DEFAULT_VIEW_EMITTED_COUNTS)
          .remove(context.window().getStart());
    }
  }
}
