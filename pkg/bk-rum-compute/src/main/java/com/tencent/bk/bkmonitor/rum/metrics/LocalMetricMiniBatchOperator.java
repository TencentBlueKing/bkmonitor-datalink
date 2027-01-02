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
package com.tencent.bk.bkmonitor.rum.metrics;

import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.WindowAccumulator;
import java.io.Serializable;
import java.util.HashMap;
import java.util.Iterator;
import java.util.Map;
import org.apache.flink.api.common.functions.AggregateFunction;
import org.apache.flink.streaming.api.operators.AbstractStreamOperator;
import org.apache.flink.streaming.api.operators.OneInputStreamOperator;
import org.apache.flink.streaming.api.watermark.Watermark;
import org.apache.flink.streaming.runtime.streamrecord.StreamRecord;

/**
 * 面向 1 分钟自然窗口的 {@code keyBy} 前置 Local MiniBatch 预聚合算子（Local-Global 两阶段聚合的 Local 阶段）。
 *
 * <p>在当前 Subtask 堆内按 {@code (minuteEnd, groupKey)} 合并相同维度的事件为局部 {@link WindowAccumulator}，
 * 满足任一条件即刷出到下游 {@code keyBy} + 1 分钟滚动窗口：
 *
 * <ul>
 *   <li>单批累计事件数达到 {@code maxBundleSize}；
 *   <li>堆内去重 Key 总数达到 {@code maxBundleKeys}（防止高基数场景撑爆堆内存）；
 *   <li>距本批首条事件达到 {@code maxBundleTimeMs} 处理时间；
 *   <li>上游 {@link Watermark} 推进到某分钟右边界（先刷出该分钟再转发 Watermark，避免误判迟到）；
 *   <li>{@link #prepareSnapshotPreBarrier(long)} 或 {@link #finish()} 触发时强制全量刷出，保证 {@code
 *       EXACTLY_ONCE} Checkpoint 与有界流无数据丢失。
 * </ul>
 */
final class LocalMetricMiniBatchOperator<IN>
    extends AbstractStreamOperator<LocalMetricMiniBatchOperator.LocalBatchEntry>
    implements OneInputStreamOperator<IN, LocalMetricMiniBatchOperator.LocalBatchEntry> {

  private static final long serialVersionUID = 1L;
  private static final long MINUTE_MS = 60_000L;

  static final int DEFAULT_MAX_BUNDLE_SIZE = 5_000;
  static final int DEFAULT_MAX_BUNDLE_KEYS = 2_000;
  static final long DEFAULT_MAX_BUNDLE_TIME_MS = 1_000L;

  @FunctionalInterface
  interface SerializableKeyExtractor<T> extends Serializable {
    String extract(T value);
  }

  /** Local MiniBatch 输出给下游 {@code keyBy} 的纯 POJO 载体（零 Kryo）。 */
  public static class LocalBatchEntry {
    public String groupKey = "";
    public WindowAccumulator accumulator;

    public LocalBatchEntry() {}

    public LocalBatchEntry(String groupKey, WindowAccumulator accumulator) {
      this.groupKey = groupKey;
      this.accumulator = accumulator;
    }

    public String getGroupKey() {
      return groupKey;
    }
  }

  private final SerializableKeyExtractor<IN> keyExtractor;
  private final AggregateFunction<IN, WindowAccumulator, WindowAccumulator> aggregateFunction;
  private final int maxBundleSize;
  private final int maxBundleKeys;
  private final long maxBundleTimeMs;

  // 外层按 minuteEnd 分桶（实时流通常仅 1~2 个活跃分钟），避免为每条事件分配组合 Key 对象。
  private transient Map<Long, Map<String, WindowAccumulator>> buckets;
  private transient int bufferedEvents;
  private transient int bufferedKeys;
  private transient long currentWatermark;
  private transient long scheduledFlushTime;

  LocalMetricMiniBatchOperator(
      SerializableKeyExtractor<IN> keyExtractor,
      AggregateFunction<IN, WindowAccumulator, WindowAccumulator> aggregateFunction) {
    this(
        keyExtractor,
        aggregateFunction,
        DEFAULT_MAX_BUNDLE_SIZE,
        DEFAULT_MAX_BUNDLE_KEYS,
        DEFAULT_MAX_BUNDLE_TIME_MS);
  }

  LocalMetricMiniBatchOperator(
      SerializableKeyExtractor<IN> keyExtractor,
      AggregateFunction<IN, WindowAccumulator, WindowAccumulator> aggregateFunction,
      int maxBundleSize,
      int maxBundleKeys,
      long maxBundleTimeMs) {
    this.keyExtractor = keyExtractor;
    this.aggregateFunction = aggregateFunction;
    this.maxBundleSize = maxBundleSize;
    this.maxBundleKeys = maxBundleKeys;
    this.maxBundleTimeMs = maxBundleTimeMs;
  }

  @Override
  public void open() throws Exception {
    super.open();
    this.buckets = new HashMap<>(4);
    this.bufferedEvents = 0;
    this.bufferedKeys = 0;
    this.currentWatermark = Long.MIN_VALUE;
    this.scheduledFlushTime = -1L;
  }

  @Override
  public void processElement(StreamRecord<IN> element) throws Exception {
    long eventTimeMs = element.getTimestamp();
    long minuteEnd = (eventTimeMs / MINUTE_MS + 1L) * MINUTE_MS;
    // 与下游 allowedLateness=0 的 1 分钟滚动窗口一致：已过水位线的迟到事件直接丢弃。
    if (minuteEnd - 1L <= currentWatermark) {
      return;
    }

    String groupKey = keyExtractor.extract(element.getValue());
    Map<String, WindowAccumulator> minuteBucket =
        buckets.computeIfAbsent(minuteEnd, ignored -> new HashMap<>(64));
    WindowAccumulator acc = minuteBucket.get(groupKey);
    if (acc == null) {
      acc = aggregateFunction.createAccumulator();
      minuteBucket.put(groupKey, acc);
      bufferedKeys++;
    }
    aggregateFunction.add(element.getValue(), acc);
    bufferedEvents++;

    if (bufferedEvents >= maxBundleSize || bufferedKeys >= maxBundleKeys) {
      flushAll();
    } else {
      ensureFlushTimerScheduled();
    }
  }

  @Override
  public void processWatermark(Watermark mark) throws Exception {
    long wm = mark.getTimestamp();
    currentWatermark = Math.max(currentWatermark, wm);
    // 在转发 Watermark 前先刷出所有将被该 Watermark 关闭的分钟桶，确保下游绝不会误判迟到。
    if (!buckets.isEmpty()) {
      flushMinutesUpTo(wm);
    }
    super.processWatermark(mark);
  }

  @Override
  public void prepareSnapshotPreBarrier(long checkpointId) throws Exception {
    // Checkpoint barrier 下发前全量刷出，状态随下游窗口一起持久化，保证 EXACTLY_ONCE 无丢数。
    flushAll();
    super.prepareSnapshotPreBarrier(checkpointId);
  }

  @Override
  public void finish() throws Exception {
    flushAll();
    super.finish();
  }

  @Override
  public void close() throws Exception {
    if (buckets != null) {
      buckets.clear();
    }
    super.close();
  }

  private void ensureFlushTimerScheduled() {
    if (scheduledFlushTime >= 0L || maxBundleTimeMs <= 0L) {
      return;
    }
    long fireTime = getProcessingTimeService().getCurrentProcessingTime() + maxBundleTimeMs;
    scheduledFlushTime = fireTime;
    getProcessingTimeService()
        .registerTimer(
            fireTime,
            timestamp -> {
              if (scheduledFlushTime == timestamp) {
                scheduledFlushTime = -1L;
                flushAll();
              }
            });
  }

  private void flushMinutesUpTo(long watermark) {
    Iterator<Map.Entry<Long, Map<String, WindowAccumulator>>> it = buckets.entrySet().iterator();
    while (it.hasNext()) {
      Map.Entry<Long, Map<String, WindowAccumulator>> entry = it.next();
      long minuteEnd = entry.getKey();
      if (minuteEnd - 1L <= watermark) {
        Map<String, WindowAccumulator> minuteBucket = entry.getValue();
        it.remove();
        emitMinuteBucket(minuteEnd, minuteBucket);
      }
    }
    if (buckets.isEmpty()) {
      bufferedEvents = 0;
      bufferedKeys = 0;
    }
  }

  private void flushAll() {
    if (buckets == null || buckets.isEmpty()) {
      return;
    }
    for (Map.Entry<Long, Map<String, WindowAccumulator>> entry : buckets.entrySet()) {
      emitMinuteBucket(entry.getKey(), entry.getValue());
    }
    buckets.clear();
    bufferedEvents = 0;
    bufferedKeys = 0;
  }

  private void emitMinuteBucket(long minuteEnd, Map<String, WindowAccumulator> minuteBucket) {
    long emitTimestamp = minuteEnd - 1L;
    for (Map.Entry<String, WindowAccumulator> kv : minuteBucket.entrySet()) {
      output.collect(
          new StreamRecord<>(new LocalBatchEntry(kv.getKey(), kv.getValue()), emitTimestamp));
    }
    bufferedKeys = Math.max(0, bufferedKeys - minuteBucket.size());
  }
}
