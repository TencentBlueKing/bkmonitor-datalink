// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.monitoring;

import java.util.Arrays;
import org.apache.flink.metrics.Histogram;
import org.apache.flink.metrics.HistogramStatistics;
import org.apache.flink.metrics.MetricGroup;

/**
 * 固定大小环形缓冲的轻量级 Flink {@link Histogram} 实现。
 *
 * <p>热路径 {@link #update(long)} 零堆分配且 O(1)，仅在 Prometheus 等 Reporter 拉取
 * {@link #getStatistics()} 时对当前窗口快照排序计算分位数（P50/P95/P99 等），避免引入额外依赖。
 */
public final class SlidingWindowHistogram implements Histogram {
  public static final int DEFAULT_WINDOW_SIZE = 1024;

  private final long[] window;
  private long count;

  public SlidingWindowHistogram() {
    this(DEFAULT_WINDOW_SIZE);
  }

  public SlidingWindowHistogram(int windowSize) {
    if (windowSize <= 0) {
      throw new IllegalArgumentException("windowSize must be positive: " + windowSize);
    }
    this.window = new long[windowSize];
  }

  /** 在指定 {@link MetricGroup} 上注册默认窗口大小（1024）的直方图指标。 */
  public static SlidingWindowHistogram register(MetricGroup group, String name) {
    return group.histogram(name, new SlidingWindowHistogram());
  }

  @Override
  public synchronized void update(long value) {
    window[(int) (count % window.length)] = value;
    count++;
  }

  @Override
  public synchronized long getCount() {
    return count;
  }

  @Override
  public HistogramStatistics getStatistics() {
    long[] snapshot;
    synchronized (this) {
      int size = (int) Math.min(count, window.length);
      if (size == 0) {
        return EmptyStatistics.INSTANCE;
      }
      snapshot = Arrays.copyOf(window, size);
    }
    Arrays.sort(snapshot);
    return new SortedSnapshotStatistics(snapshot);
  }

  private static final class EmptyStatistics extends HistogramStatistics {
    private static final EmptyStatistics INSTANCE = new EmptyStatistics();
    private static final long[] EMPTY = new long[0];

    @Override
    public double getQuantile(double quantile) {
      return 0.0;
    }

    @Override
    public long[] getValues() {
      return EMPTY;
    }

    @Override
    public int size() {
      return 0;
    }

    @Override
    public double getMean() {
      return 0.0;
    }

    @Override
    public double getStdDev() {
      return 0.0;
    }

    @Override
    public long getMax() {
      return 0L;
    }

    @Override
    public long getMin() {
      return 0L;
    }
  }

  private static final class SortedSnapshotStatistics extends HistogramStatistics {
    private final long[] sorted;

    private SortedSnapshotStatistics(long[] sorted) {
      this.sorted = sorted;
    }

    @Override
    public double getQuantile(double quantile) {
      if (quantile < 0.0 || quantile > 1.0) {
        throw new IllegalArgumentException("quantile must be in [0, 1]: " + quantile);
      }
      if (quantile == 0.0) {
        return sorted[0];
      }
      if (quantile == 1.0) {
        return sorted[sorted.length - 1];
      }
      double pos = quantile * (sorted.length + 1);
      if (pos < 1.0) {
        return sorted[0];
      }
      if (pos >= sorted.length) {
        return sorted[sorted.length - 1];
      }
      int index = (int) pos;
      double fraction = pos - index;
      long lower = sorted[index - 1];
      long upper = sorted[index];
      return lower + fraction * (upper - lower);
    }

    @Override
    public long[] getValues() {
      return sorted.clone();
    }

    @Override
    public int size() {
      return sorted.length;
    }

    @Override
    public double getMean() {
      double sum = 0.0;
      for (long value : sorted) {
        sum += value;
      }
      return sum / sorted.length;
    }

    @Override
    public double getStdDev() {
      if (sorted.length <= 1) {
        return 0.0;
      }
      double mean = getMean();
      double varianceSum = 0.0;
      for (long value : sorted) {
        double diff = value - mean;
        varianceSum += diff * diff;
      }
      return Math.sqrt(varianceSum / sorted.length);
    }

    @Override
    public long getMax() {
      return sorted[sorted.length - 1];
    }

    @Override
    public long getMin() {
      return sorted[0];
    }
  }
}
