// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import com.tencent.bk.bkmonitor.rum.metrics.SqlMetricRule.HistogramSpec;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import com.tencent.bk.bkmonitor.rum.monitoring.QpsMetrics;
import com.tencent.bk.bkmonitor.rum.monitoring.SlidingWindowHistogram;
import java.time.Instant;
import java.time.LocalDateTime;
import java.time.ZoneOffset;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import javax.annotation.Nullable;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.functions.RichFlatMapFunction;
import org.apache.flink.metrics.Counter;
import org.apache.flink.metrics.MetricGroup;
import org.apache.flink.types.Row;
import org.apache.flink.util.Collector;

/**
 * 将 {@link SqlMetricRule} 生成的固定列序 {@link Row} 展开为 {@link MetricSample}（标量指标与直方图）。
 *
 * <p>列序约定：{@code [labels..., window_end, scalarMetrics..., histogram(sum, count, buckets...)...]}。
 */
final class MetricRowMapper extends RichFlatMapFunction<Row, MetricSample> {
  private static final long serialVersionUID = 1L;

  private final String[] labelNames;
  private final String[] scalarMetricNames;
  private final HistogramSpec[] histograms;
  private transient QpsMetrics emitQps;
  // 一行 SQL 结果可展开成多条时序样本，输入行数和输出样本数分别统计。
  private transient Counter rowsInCounter;
  private transient Counter samplesEmittedCounter;
  // 从指标归属分钟结束到输出样本的时间差（毫秒），包含等待迟到事件的时间。
  private transient SlidingWindowHistogram windowEmitLatencyHistogram;

  MetricRowMapper(SqlMetricRule rule) {
    this.labelNames = rule.labelColumns().toArray(new String[0]);
    this.scalarMetricNames = rule.scalarMetricNames().toArray(new String[0]);
    this.histograms = rule.histograms().toArray(new HistogramSpec[0]);
  }

  @Override
  public void open(OpenContext openContext) {
    MetricGroup root = getRuntimeContext().getMetricGroup();
    this.emitQps = QpsMetrics.register(root, "metrics_emit");
    MetricGroup metricsGroup = root.addGroup("metrics");
    this.rowsInCounter = metricsGroup.counter("rows_in");
    this.samplesEmittedCounter = metricsGroup.counter("samples_emitted");
    this.windowEmitLatencyHistogram =
        SlidingWindowHistogram.register(metricsGroup, "window_emit_latency_ms");
  }

  @Override
  public void flatMap(Row row, Collector<MetricSample> out) {
    if (row == null) {
      return;
    }
    if (rowsInCounter != null) {
      rowsInCounter.inc();
    }
    long emitted = 0L;
    int col = 0;
    Map<String, String> mutableLabels = new LinkedHashMap<>(capacityFor(labelNames.length));
    for (String labelName : labelNames) {
      Object val = row.getField(col++);
      mutableLabels.put(labelName, val == null ? "" : val.toString());
    }
    // 标量指标、_sum、_count 共享同一只读 labels Map，零拷贝且避免下游意外修改。
    Map<String, String> sharedLabels = Collections.unmodifiableMap(mutableLabels);

    long timestampMs = extractTimestampMs(row.getField(col++));
    if (windowEmitLatencyHistogram != null && timestampMs > 0L) {
      windowEmitLatencyHistogram.update(Math.max(0L, System.currentTimeMillis() - timestampMs));
    }

    for (String metricName : scalarMetricNames) {
      Object raw = row.getField(col++);
      if (raw instanceof Number) {
        double value = ((Number) raw).doubleValue();
        if (Double.isFinite(value)) {
          out.collect(new MetricSample(metricName, sharedLabels, value, timestampMs));
          emitted++;
        }
      }
    }

    for (HistogramSpec hist : histograms) {
      Object rawSum = row.getField(col++);
      Object rawCount = row.getField(col++);
      List<String> bucketLabels = hist.bucketLabels();
      int bucketStart = col;
      // 即使本项没有有效样本，也要先跳过全部桶列，确保下一项直方图从自己的 sum 列开始。
      col += bucketLabels.size();

      if (!(rawCount instanceof Number)) {
        continue;
      }
      long count = ((Number) rawCount).longValue();
      if (count <= 0L) {
        continue;
      }
      if (rawSum instanceof Number) {
        double sum = ((Number) rawSum).doubleValue();
        if (Double.isFinite(sum)) {
          out.collect(new MetricSample(hist.metricName() + "_sum", sharedLabels, sum, timestampMs));
          emitted++;
        }
      }
      out.collect(new MetricSample(hist.metricName() + "_count", sharedLabels, count, timestampMs));
      emitted++;

      for (int i = 0; i < bucketLabels.size(); i++) {
        Object rawBucket = row.getField(bucketStart + i);
        long bucketCount = rawBucket instanceof Number ? ((Number) rawBucket).longValue() : 0L;
        emitBucket(
            hist.metricName(), sharedLabels, bucketLabels.get(i), bucketCount, timestampMs, out);
        emitted++;
      }
      // 超过最大有限上界的样本仍计入 +Inf，因此直接复用有效样本总数。
      emitBucket(hist.metricName(), sharedLabels, "+Inf", count, timestampMs, out);
      emitted++;
    }

    if (emitted > 0L) {
      if (emitQps != null) {
        emitQps.mark(emitted);
      }
      if (samplesEmittedCounter != null) {
        samplesEmittedCounter.inc(emitted);
      }
    }
  }

  private static void emitBucket(
      String metricName,
      Map<String, String> baseLabels,
      String le,
      long count,
      long timestampMs,
      Collector<MetricSample> out) {
    Map<String, String> bucketLabels = new LinkedHashMap<>(capacityFor(baseLabels.size() + 1));
    bucketLabels.putAll(baseLabels);
    bucketLabels.put("le", le);
    out.collect(new MetricSample(metricName + "_bucket", bucketLabels, count, timestampMs));
  }

  private static int capacityFor(int expectedSize) {
    return (int) (expectedSize / 0.75f) + 1;
  }

  private static long extractTimestampMs(@Nullable Object raw) {
    if (raw instanceof Instant) {
      return ((Instant) raw).toEpochMilli();
    }
    if (raw instanceof LocalDateTime) {
      return ((LocalDateTime) raw).toInstant(ZoneOffset.UTC).toEpochMilli();
    }
    if (raw instanceof Number) {
      return ((Number) raw).longValue();
    }
    throw new IllegalArgumentException("Unsupported window_end value: " + raw);
  }
}
