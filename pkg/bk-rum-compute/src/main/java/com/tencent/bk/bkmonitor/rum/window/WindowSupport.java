// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.window;

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.time.Duration;
import java.util.concurrent.atomic.AtomicLong;
import javax.annotation.Nullable;
import org.apache.flink.api.common.state.MapState;
import org.apache.flink.api.common.state.MapStateDescriptor;
import org.apache.flink.api.common.state.StateTtlConfig;
import org.apache.flink.metrics.Counter;
import org.apache.flink.streaming.api.functions.windowing.ProcessWindowFunction;
import org.apache.flink.streaming.api.windowing.windows.TimeWindow;

/** Session 和 View 共用的窗口创建顺序、合并判断与快照发射规则。 */
final class WindowSupport {
  private static final AtomicLong WINDOW_CREATION_SEQ = new AtomicLong(0L);
  /** 默认兜底 TTL：覆盖默认 4h maxDuration + 15m gap + 2h allowedLateness 及额外缓冲。 */
  static final Duration DEFAULT_EMITTED_COUNTS_TTL = Duration.ofHours(8);

  static MapStateDescriptor<Long, Long> emittedCountsDescriptor(String name, Duration ttl) {
    if (ttl == null || ttl.isZero() || ttl.isNegative()) {
      throw new IllegalArgumentException("emitted counts state ttl must be positive");
    }
    MapStateDescriptor<Long, Long> descriptor =
        new MapStateDescriptor<>(name, Long.class, Long.class);
    descriptor.enableTimeToLive(
        StateTtlConfig.newBuilder(ttl)
            .cleanupFullSnapshot()
            .cleanupInRocksdbCompactFilter(1000L)
            .build());
    return descriptor;
  }

  private WindowSupport() {}

  static long nextCreationSequence() {
    return WINDOW_CREATION_SEQ.incrementAndGet();
  }

  static void inc(Counter counter) {
    if (counter != null) {
      counter.inc();
    }
  }

  static boolean shouldEmit(
      MapState<Long, Long> emittedCounts, long windowStart, long eventCount, boolean closed)
      throws Exception {
    Long encoded = emittedCounts.get(windowStart);
    if (encoded == null) {
      return true;
    }
    if (EmitCursor.count(encoded) != eventCount) {
      return true;
    }
    // 关闭后只在首次关闭或迟到事件改变计数时再输出，避免宽限期内每分钟重复写同一份结果。
    return closed && !EmitCursor.closed(encoded);
  }

  /** 把已输出的计数和是否已按关闭状态输出过编进一个 long。计数本身不会为负。 */
  static final class EmitCursor {
    private EmitCursor() {}

    static long encode(long count, boolean closed) {
      return closed ? -count - 1L : count;
    }

    private static boolean closed(long encoded) {
      return encoded < 0L;
    }

    private static long count(long encoded) {
      return encoded < 0L ? -encoded - 1L : encoded;
    }
  }

  /** 窗口末端是事件时间。Watermark 越过末端后视为关闭；文档更新时间仍用处理时间。 */
  static boolean windowClosed(ProcessWindowFunction<?, ?, ?, TimeWindow>.Context context) {
    return context.currentWatermark() >= context.window().maxTimestamp();
  }

  @Nullable
  static String initialWindowId(@Nullable RumEvent event) {
    return event == null ? null : initialWindowId(event.getEventTime());
  }

  @Nullable
  static String initialWindowId(long eventTime) {
    if (eventTime <= 0L) {
      return null;
    }
    return Long.toString(eventTime / TimeUtils.US_TO_MS);
  }

  static boolean isEarlier(
      long candidateCreatedAtMs,
      long candidateSeq,
      long currentCreatedAtMs,
      long currentSeq) {
    if (candidateCreatedAtMs <= 0L) {
      return false;
    }
    if (currentCreatedAtMs <= 0L) {
      return true;
    }
    if (candidateCreatedAtMs != currentCreatedAtMs) {
      return candidateCreatedAtMs < currentCreatedAtMs;
    }
    return candidateSeq < currentSeq;
  }
}
