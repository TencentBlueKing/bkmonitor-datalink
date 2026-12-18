// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import com.tencent.bk.bkmonitor.rum.metrics.LocalMetricMiniBatchOperator.LocalBatchEntry;
import com.tencent.bk.bkmonitor.rum.model.MetricInputEvent;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import com.tencent.bk.bkmonitor.rum.monitoring.QpsMetrics;
import com.tencent.bk.bkmonitor.rum.monitoring.SlidingWindowHistogram;
import java.io.Serializable;
import java.time.Duration;
import java.util.Arrays;
import java.util.List;
import javax.annotation.Nullable;
import org.apache.flink.api.common.functions.AggregateFunction;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.state.MapState;
import org.apache.flink.api.common.state.MapStateDescriptor;
import org.apache.flink.api.common.state.StateTtlConfig;
import org.apache.flink.api.java.tuple.Tuple3;
import org.apache.flink.metrics.Counter;
import org.apache.flink.metrics.MetricGroup;
import org.apache.flink.streaming.api.functions.KeyedProcessFunction;
import org.apache.flink.streaming.api.functions.windowing.ProcessWindowFunction;
import org.apache.flink.streaming.api.windowing.windows.TimeWindow;
import org.apache.flink.util.Collector;

/**
 * 基于 DataStream 的 1 分钟滚动窗口增量指标聚合与直方图展开算子。
 *
 * <p>直方图在摄取阶段仅对命中的单个桶执行 {@code O(log B)} 二分定位与 {@code long[]} 计数递增，
 * 窗口发射时再做一次前缀和生成 Prometheus 累计桶（含 {@code +Inf}），避免 SQL 多列 {@code COUNT FILTER}
 * 与 {@code DataStream <-> RowData} 转换开销。
 */
public final class MetricWindowFunctions {

  /** 页面、错误与资源指标共享的 17 个公共维度和页面路径（声明顺序决定对外发布标签顺序）。 */
  public static final List<String> COMMON_LABELS =
      List.of(
          "bk_biz_id",
          "app_name",
          "service_name",
          "service_version",
          "env_name",
          "sdk_name",
          "sdk_version",
          "sdk_language",
          "device_type",
          "user_agent_name",
          "user_agent_version",
          "user_agent_os_name",
          "network_connection_type",
          "network_effective_type",
          "user_ext1",
          "user_ext2",
          "user_ext3",
          "url_template");

  private static final int COMMON_COUNT = COMMON_LABELS.size();
  private static final int SESSION_COMMON_COUNT = COMMON_COUNT - 1;

  static final String[] API_LABELS =
      concatCommon("target_url_template", "resource_type", "http_method", "code_type", "code");
  static final String[] STATIC_LABELS =
      concatCommon("target_url_template", "resource_type", "code_type", "code", "initiator_type");
  static final String[] ERROR_LABELS = concatCommon("error_type", "error_source");
  static final String[] PV_UV_LABELS = COMMON_LABELS.toArray(new String[0]);
  static final String[] VIEW_OUTCOME_LABELS = concatCommon("code_type");
  static final String[] SESSION_OUTCOME_LABELS = sessionLabels();
  static final String[] VITALS_LABELS = concatCommon("loading_type");
  static final String[] LOAD_PHASE_LABELS = concatCommon("loading_type", "load_phase");

  private MetricWindowFunctions() {}

  private static String[] concatCommon(String... extra) {
    String[] labels = new String[COMMON_COUNT + extra.length];
    for (int i = 0; i < COMMON_COUNT; i++) {
      labels[i] = COMMON_LABELS.get(i);
    }
    System.arraycopy(extra, 0, labels, COMMON_COUNT, extra.length);
    return labels;
  }

  private static String[] sessionLabels() {
    String[] labels = new String[SESSION_COMMON_COUNT + 1];
    for (int i = 0; i < SESSION_COMMON_COUNT; i++) {
      labels[i] = COMMON_LABELS.get(i);
    }
    labels[SESSION_COMMON_COUNT] = "code_type";
    return labels;
  }

  // ---- 维度提取与无碰撞分组 Key 构造 ----

  static String apiKey(MetricInputEvent e) {
    StringBuilder sb = startCommonKey(e, 256);
    appendField(sb, e.getTargetUrlTemplate());
    appendField(sb, e.getResourceType());
    appendField(sb, e.getHttpRequestMethod());
    appendField(sb, e.getCodeType());
    appendField(sb, e.getCode());
    return sb.toString();
  }

  static String staticKey(MetricInputEvent e) {
    StringBuilder sb = startCommonKey(e, 256);
    appendField(sb, e.getTargetUrlTemplate());
    appendField(sb, e.getResourceType());
    appendField(sb, e.getCodeType());
    appendField(sb, e.getCode());
    appendField(sb, e.getInitiatorType());
    return sb.toString();
  }

  static String errorKey(MetricInputEvent e) {
    StringBuilder sb = startCommonKey(e, 192);
    appendField(sb, e.getErrorType());
    appendField(sb, e.getErrorSource());
    return sb.toString();
  }

  static String pvUvKey(MetricInputEvent e) {
    return startCommonKey(e, 160).toString();
  }

  static String viewOutcomeKey(Tuple3<MetricInputEvent, String, Long> t) {
    StringBuilder sb = startCommonKey(t.f0, 192);
    appendField(sb, t.f1);
    sb.append(t.f2);
    return sb.toString();
  }

  static String sessionOutcomeKey(Tuple3<MetricInputEvent, String, Long> t) {
    StringBuilder sb = startSessionCommonKey(t.f0, 192);
    appendField(sb, t.f1);
    sb.append(t.f2);
    return sb.toString();
  }

  static String vitalsKey(ViewExperienceState view) {
    StringBuilder sb = startCommonKey(view.labels, 192);
    appendField(sb, view.loadingType);
    sb.append(view.minuteEnd);
    return sb.toString();
  }

  static String loadPhaseKey(Tuple3<ViewExperienceState, String, Double> t) {
    StringBuilder sb = startCommonKey(t.f0.labels, 224);
    appendField(sb, t.f0.loadingType);
    appendField(sb, t.f1);
    sb.append(t.f0.minuteEnd);
    return sb.toString();
  }

  private static StringBuilder startCommonKey(MetricInputEvent e, int capacity) {
    StringBuilder sb = startSessionCommonKey(e, capacity);
    appendField(sb, e.getUrlTemplate());
    return sb;
  }

  private static StringBuilder startSessionCommonKey(MetricInputEvent e, int capacity) {
    StringBuilder sb = new StringBuilder(capacity);
    appendField(sb, e.getBkBizId() == null ? "" : e.getBkBizId().toString());
    appendField(sb, e.getAppName());
    appendField(sb, e.getServiceName());
    appendField(sb, e.getServiceVersion());
    appendField(sb, e.getEnvName());
    appendField(sb, e.getSdkName());
    appendField(sb, e.getSdkVersion());
    appendField(sb, e.getSdkLanguage());
    appendField(sb, e.getDeviceType());
    appendField(sb, e.getUserAgentName());
    appendField(sb, e.getUserAgentVersion());
    appendField(sb, e.getUserAgentOsName());
    appendField(sb, e.getNetworkConnectionType());
    appendField(sb, e.getNetworkEffectiveType());
    appendField(sb, e.getUserExt1());
    appendField(sb, e.getUserExt2());
    appendField(sb, e.getUserExt3());
    return sb;
  }

  private static void appendField(StringBuilder sb, @Nullable String value) {
    if (value == null || value.isEmpty()) {
      sb.append("0:");
      return;
    }
    sb.append(value.length()).append(':').append(value);
  }

  private static void fillCommonValues(MetricInputEvent e, String[] out) {
    fillSessionCommonValues(e, out);
    out[17] = nonNull(e.getUrlTemplate());
  }

  private static void fillSessionCommonValues(MetricInputEvent e, String[] out) {
    out[0] = e.getBkBizId() == null ? "" : e.getBkBizId().toString();
    out[1] = nonNull(e.getAppName());
    out[2] = nonNull(e.getServiceName());
    out[3] = nonNull(e.getServiceVersion());
    out[4] = nonNull(e.getEnvName());
    out[5] = nonNull(e.getSdkName());
    out[6] = nonNull(e.getSdkVersion());
    out[7] = nonNull(e.getSdkLanguage());
    out[8] = nonNull(e.getDeviceType());
    out[9] = nonNull(e.getUserAgentName());
    out[10] = nonNull(e.getUserAgentVersion());
    out[11] = nonNull(e.getUserAgentOsName());
    out[12] = nonNull(e.getNetworkConnectionType());
    out[13] = nonNull(e.getNetworkEffectiveType());
    out[14] = nonNull(e.getUserExt1());
    out[15] = nonNull(e.getUserExt2());
    out[16] = nonNull(e.getUserExt3());
  }

  private static String nonNull(@Nullable String value) {
    return value == null ? "" : value;
  }

  // ---- POJO 累加器（仅包含基本类型数组与 String[]，避免 Kryo 退化）----

  /** 通用计数 + 扁平化直方图桶的窗口累加器。 */
  public static class WindowAccumulator {
    public String[] labelValues;
    public long count;
    /** 延迟归属分钟右边界（ms）；0 表示使用窗口自身的 {@code window.getEnd()}。 */
    public long minuteEnd;
    public double[] histSums;
    public long[] histCounts;
    /** 所有直方图按顺序拼接的非累计桶计数，窗口发射时再做前缀和。 */
    public long[] histBuckets;

    public WindowAccumulator() {}
  }

  // ---- 直方图规格（轻量序列化配置，预计算导出指标名避免发射期拼接）----

  static final class HistogramDef implements Serializable {
    private static final long serialVersionUID = 1L;
    final String metricName;
    final String sumMetricName;
    final String countMetricName;
    final String bucketMetricName;
    final HistogramBuckets buckets;

    HistogramDef(String metricName, HistogramBuckets buckets) {
      this.metricName = metricName;
      this.sumMetricName = metricName + "_sum";
      this.countMetricName = metricName + "_count";
      this.bucketMetricName = metricName + "_bucket";
      this.buckets = buckets;
    }
  }

  /**
   * 配合 {@link LocalMetricMiniBatchOperator} 使用的 Global 窗口合并聚合器。
   *
   * <p>下游 1 分钟滚动窗口直接把局部预聚合好的 {@link WindowAccumulator} 合入窗口状态，保持与单阶段聚合完全一致的数值语义。
   */
  static final class BatchMergeAggregate
      implements AggregateFunction<LocalBatchEntry, WindowAccumulator, WindowAccumulator> {
    private static final long serialVersionUID = 1L;
    private final int histogramCount;
    private final int totalBuckets;

    BatchMergeAggregate(HistogramDef[] histograms) {
      this.histogramCount = histograms.length;
      this.totalBuckets = totalBuckets(histograms);
    }

    @Override
    public WindowAccumulator createAccumulator() {
      return histogramCount > 0
          ? createHistogramAcc(histogramCount, totalBuckets)
          : new WindowAccumulator();
    }

    @Override
    public WindowAccumulator add(LocalBatchEntry entry, WindowAccumulator acc) {
      if (entry == null || entry.accumulator == null) {
        return acc;
      }
      return mergeWindowAcc(acc, entry.accumulator);
    }

    @Override
    public WindowAccumulator getResult(WindowAccumulator acc) {
      return acc;
    }

    @Override
    public WindowAccumulator merge(WindowAccumulator a, WindowAccumulator b) {
      return mergeWindowAcc(a, b);
    }
  }

  // ---- 增量聚合函数工厂 ----

  static final class ApiAggregate
      implements AggregateFunction<MetricInputEvent, WindowAccumulator, WindowAccumulator> {
    private static final long serialVersionUID = 1L;
    static final HistogramDef[] HISTOGRAMS = {
      new HistogramDef("api_request_duration_seconds", HistogramBuckets.DURATION_SECONDS),
      new HistogramDef("api_response_size_bytes", HistogramBuckets.API_SIZE_BYTES),
      new HistogramDef("api_transfer_size_bytes", HistogramBuckets.API_SIZE_BYTES)
    };
    private static final int[] OFFSETS = computeOffsets(HISTOGRAMS);
    private static final int TOTAL_BUCKETS = totalBuckets(HISTOGRAMS);

    @Override
    public WindowAccumulator createAccumulator() {
      return createHistogramAcc(HISTOGRAMS.length, TOTAL_BUCKETS);
    }

    @Override
    public WindowAccumulator add(MetricInputEvent e, WindowAccumulator acc) {
      if (acc.labelValues == null) {
        String[] labels = new String[API_LABELS.length];
        fillCommonValues(e, labels);
        labels[18] = nonNull(e.getTargetUrlTemplate());
        labels[19] = nonNull(e.getResourceType());
        labels[20] = nonNull(e.getHttpRequestMethod());
        labels[21] = nonNull(e.getCodeType());
        labels[22] = nonNull(e.getCode());
        acc.labelValues = labels;
      }
      acc.count++;
      observe(acc, 0, OFFSETS[0], HISTOGRAMS[0].buckets, e.getDurationSeconds());
      observe(acc, 1, OFFSETS[1], HISTOGRAMS[1].buckets, e.getResponseSizeBytes());
      observe(acc, 2, OFFSETS[2], HISTOGRAMS[2].buckets, e.getTransferSizeBytes());
      return acc;
    }

    @Override
    public WindowAccumulator getResult(WindowAccumulator acc) {
      return acc;
    }

    @Override
    public WindowAccumulator merge(WindowAccumulator a, WindowAccumulator b) {
      return mergeWindowAcc(a, b);
    }
  }

  static final class StaticAssetAggregate
      implements AggregateFunction<MetricInputEvent, WindowAccumulator, WindowAccumulator> {
    private static final long serialVersionUID = 1L;
    static final HistogramDef[] HISTOGRAMS = {
      new HistogramDef("asset_load_duration_seconds", HistogramBuckets.DURATION_SECONDS),
      new HistogramDef("asset_response_size_bytes", HistogramBuckets.ASSET_SIZE_BYTES),
      new HistogramDef("asset_transfer_size_bytes", HistogramBuckets.ASSET_SIZE_BYTES)
    };
    private static final int[] OFFSETS = computeOffsets(HISTOGRAMS);
    private static final int TOTAL_BUCKETS = totalBuckets(HISTOGRAMS);

    @Override
    public WindowAccumulator createAccumulator() {
      return createHistogramAcc(HISTOGRAMS.length, TOTAL_BUCKETS);
    }

    @Override
    public WindowAccumulator add(MetricInputEvent e, WindowAccumulator acc) {
      if (acc.labelValues == null) {
        String[] labels = new String[STATIC_LABELS.length];
        fillCommonValues(e, labels);
        labels[18] = nonNull(e.getTargetUrlTemplate());
        labels[19] = nonNull(e.getResourceType());
        labels[20] = nonNull(e.getCodeType());
        labels[21] = nonNull(e.getCode());
        labels[22] = nonNull(e.getInitiatorType());
        acc.labelValues = labels;
      }
      acc.count++;
      observe(acc, 0, OFFSETS[0], HISTOGRAMS[0].buckets, e.getDurationSeconds());
      observe(acc, 1, OFFSETS[1], HISTOGRAMS[1].buckets, e.getResponseSizeBytes());
      observe(acc, 2, OFFSETS[2], HISTOGRAMS[2].buckets, e.getTransferSizeBytes());
      return acc;
    }

    @Override
    public WindowAccumulator getResult(WindowAccumulator acc) {
      return acc;
    }

    @Override
    public WindowAccumulator merge(WindowAccumulator a, WindowAccumulator b) {
      return mergeWindowAcc(a, b);
    }
  }

  static final class ErrorAggregate
      implements AggregateFunction<MetricInputEvent, WindowAccumulator, WindowAccumulator> {
    private static final long serialVersionUID = 1L;

    @Override
    public WindowAccumulator createAccumulator() {
      return new WindowAccumulator();
    }

    @Override
    public WindowAccumulator add(MetricInputEvent e, WindowAccumulator acc) {
      if (acc.labelValues == null) {
        String[] labels = new String[ERROR_LABELS.length];
        fillCommonValues(e, labels);
        labels[18] = nonNull(e.getErrorType());
        labels[19] = nonNull(e.getErrorSource());
        acc.labelValues = labels;
      }
      acc.count++;
      return acc;
    }

    @Override
    public WindowAccumulator getResult(WindowAccumulator acc) {
      return acc;
    }

    @Override
    public WindowAccumulator merge(WindowAccumulator a, WindowAccumulator b) {
      return mergeWindowAcc(a, b);
    }
  }

  /**
   * 基于 {@link MapState} 的 1 分钟滚动 PV / 分钟 UV 聚合算子。
   *
   * <p>每个 {@code userId} 作为独立 RocksDB Map key 读写，彻底避免把整张去重表放进 POJO 累加器导致每条事件
   * 触发全表 Kryo 序列化/反序列化（O(N^2) CPU 放大）。
   */
  static final class PvUvWindowFunction
      extends KeyedProcessFunction<String, MetricInputEvent, MetricSample> {
    private static final long serialVersionUID = 1L;
    private static final long MINUTE_MS = 60_000L;
    private static final Duration SEEN_USER_TTL = Duration.ofMinutes(5);

    private transient MapState<Long, Long> pvCounts;
    private transient MapState<Long, Long> uvCounts;
    private transient MapState<Long, String[]> windowLabels;
    private transient MapState<String, Boolean> seenUsers;

    private transient QpsMetrics emitQps;
    private transient Counter rowsInCounter;
    private transient Counter samplesEmittedCounter;
    private transient SlidingWindowHistogram windowEmitLatencyHistogram;

    @Override
    public void open(OpenContext openContext) {
      pvCounts =
          getRuntimeContext()
              .getMapState(new MapStateDescriptor<>("pv-counts", Long.class, Long.class));
      uvCounts =
          getRuntimeContext()
              .getMapState(new MapStateDescriptor<>("uv-counts", Long.class, Long.class));
      windowLabels =
          getRuntimeContext()
              .getMapState(new MapStateDescriptor<>("pv-uv-labels", Long.class, String[].class));

      MapStateDescriptor<String, Boolean> seenDesc =
          new MapStateDescriptor<>("uv-seen-users", String.class, Boolean.class);
      seenDesc.enableTimeToLive(
          StateTtlConfig.newBuilder(SEEN_USER_TTL)
              .setUpdateType(StateTtlConfig.UpdateType.OnCreateAndWrite)
              .setStateVisibility(StateTtlConfig.StateVisibility.NeverReturnExpired)
              .cleanupFullSnapshot()
              .cleanupInRocksdbCompactFilter(1000L)
              .build());
      seenUsers = getRuntimeContext().getMapState(seenDesc);

      MetricGroup root = getRuntimeContext().getMetricGroup();
      this.emitQps = QpsMetrics.register(root, "metrics_emit");
      MetricGroup metricsGroup = root.addGroup("metrics");
      this.rowsInCounter = metricsGroup.counter("rows_in");
      this.samplesEmittedCounter = metricsGroup.counter("samples_emitted");
      this.windowEmitLatencyHistogram =
          SlidingWindowHistogram.register(metricsGroup, "window_emit_latency_ms");
    }

    @Override
    public void processElement(MetricInputEvent e, Context ctx, Collector<MetricSample> out)
        throws Exception {
      Long ts = ctx.timestamp();
      if (ts == null) {
        return;
      }
      long minuteEnd = (ts / MINUTE_MS + 1L) * MINUTE_MS;
      long fireTime = minuteEnd - 1L;
      // 对齐 TumblingEventTimeWindows（allowedLateness = 0）：窗口已关闭则丢弃迟到记录。
      if (fireTime <= ctx.timerService().currentWatermark()) {
        return;
      }

      Long currentPv = pvCounts.get(minuteEnd);
      if (currentPv == null) {
        String[] labels = new String[PV_UV_LABELS.length];
        fillCommonValues(e, labels);
        windowLabels.put(minuteEnd, labels);
        pvCounts.put(minuteEnd, 1L);
        ctx.timerService().registerEventTimeTimer(fireTime);
      } else {
        pvCounts.put(minuteEnd, currentPv + 1L);
      }

      String userId = e.getUserId();
      if (userId != null) {
        String userKey = minuteEnd + ":" + userId;
        if (!seenUsers.contains(userKey)) {
          seenUsers.put(userKey, Boolean.TRUE);
          Long currentUv = uvCounts.get(minuteEnd);
          uvCounts.put(minuteEnd, currentUv == null ? 1L : currentUv + 1L);
        }
      }
    }

    @Override
    public void onTimer(long timestamp, OnTimerContext ctx, Collector<MetricSample> out)
        throws Exception {
      long minuteEnd = timestamp + 1L;
      Long pv = pvCounts.get(minuteEnd);
      String[] labels = windowLabels.get(minuteEnd);
      Long uv = uvCounts.get(minuteEnd);
      pvCounts.remove(minuteEnd);
      windowLabels.remove(minuteEnd);
      uvCounts.remove(minuteEnd);
      if (pv == null || labels == null) {
        return;
      }
      if (rowsInCounter != null) {
        rowsInCounter.inc();
      }
      if (windowEmitLatencyHistogram != null && minuteEnd > 0L) {
        windowEmitLatencyHistogram.update(Math.max(0L, System.currentTimeMillis() - minuteEnd));
      }

      long uniqueVisitors = uv == null ? 0L : uv;
      out.collect(new MetricSample("page_views", PV_UV_LABELS, labels, pv, minuteEnd));
      out.collect(
          new MetricSample("minutely_unique_visitors", PV_UV_LABELS, labels, uniqueVisitors, minuteEnd));
      recordEmitted(2L, emitQps, samplesEmittedCounter);
    }
  }

  static final class OutcomeAggregate
      implements AggregateFunction<
          Tuple3<MetricInputEvent, String, Long>, WindowAccumulator, WindowAccumulator> {
    private static final long serialVersionUID = 1L;
    private final boolean includeUrlTemplate;

    OutcomeAggregate(boolean includeUrlTemplate) {
      this.includeUrlTemplate = includeUrlTemplate;
    }

    @Override
    public WindowAccumulator createAccumulator() {
      return new WindowAccumulator();
    }

    @Override
    public WindowAccumulator add(Tuple3<MetricInputEvent, String, Long> t, WindowAccumulator acc) {
      if (acc.labelValues == null) {
        if (includeUrlTemplate) {
          String[] labels = new String[VIEW_OUTCOME_LABELS.length];
          fillCommonValues(t.f0, labels);
          labels[18] = nonNull(t.f1);
          acc.labelValues = labels;
        } else {
          String[] labels = new String[SESSION_OUTCOME_LABELS.length];
          fillSessionCommonValues(t.f0, labels);
          labels[17] = nonNull(t.f1);
          acc.labelValues = labels;
        }
        acc.minuteEnd = t.f2;
      }
      acc.count++;
      return acc;
    }

    @Override
    public WindowAccumulator getResult(WindowAccumulator acc) {
      return acc;
    }

    @Override
    public WindowAccumulator merge(WindowAccumulator a, WindowAccumulator b) {
      return mergeWindowAcc(a, b);
    }
  }

  static final class VitalsAggregate
      implements AggregateFunction<ViewExperienceState, WindowAccumulator, WindowAccumulator> {
    private static final long serialVersionUID = 1L;
    static final HistogramDef[] HISTOGRAMS = {
      new HistogramDef("view_lcp_seconds", HistogramBuckets.PAINT_SECONDS),
      new HistogramDef("view_inp_seconds", HistogramBuckets.INP_SECONDS),
      new HistogramDef("view_cls", HistogramBuckets.CLS),
      new HistogramDef("view_fcp_seconds", HistogramBuckets.PAINT_SECONDS),
      new HistogramDef("view_ttfb_seconds", HistogramBuckets.TTFB_SECONDS)
    };
    private static final int[] OFFSETS = computeOffsets(HISTOGRAMS);
    private static final int TOTAL_BUCKETS = totalBuckets(HISTOGRAMS);

    @Override
    public WindowAccumulator createAccumulator() {
      return createHistogramAcc(HISTOGRAMS.length, TOTAL_BUCKETS);
    }

    @Override
    public WindowAccumulator add(ViewExperienceState view, WindowAccumulator acc) {
      if (acc.labelValues == null) {
        String[] labels = new String[VITALS_LABELS.length];
        fillCommonValues(view.labels, labels);
        labels[18] = nonNull(view.loadingType);
        acc.labelValues = labels;
        acc.minuteEnd = view.minuteEnd;
      }
      for (int i = 0; i < HISTOGRAMS.length; i++) {
        observe(acc, i, OFFSETS[i], HISTOGRAMS[i].buckets, view.vitals[i]);
      }
      return acc;
    }

    @Override
    public WindowAccumulator getResult(WindowAccumulator acc) {
      return acc;
    }

    @Override
    public WindowAccumulator merge(WindowAccumulator a, WindowAccumulator b) {
      return mergeWindowAcc(a, b);
    }
  }

  static final class LoadPhaseAggregate
      implements AggregateFunction<
          Tuple3<ViewExperienceState, String, Double>, WindowAccumulator, WindowAccumulator> {
    private static final long serialVersionUID = 1L;
    static final HistogramDef[] HISTOGRAMS = {
      new HistogramDef("view_load_phase_duration_seconds", HistogramBuckets.LOAD_PHASE_SECONDS)
    };
    private static final int TOTAL_BUCKETS = totalBuckets(HISTOGRAMS);

    @Override
    public WindowAccumulator createAccumulator() {
      return createHistogramAcc(1, TOTAL_BUCKETS);
    }

    @Override
    public WindowAccumulator add(
        Tuple3<ViewExperienceState, String, Double> t, WindowAccumulator acc) {
      if (acc.labelValues == null) {
        String[] labels = new String[LOAD_PHASE_LABELS.length];
        fillCommonValues(t.f0.labels, labels);
        labels[18] = nonNull(t.f0.loadingType);
        labels[19] = nonNull(t.f1);
        acc.labelValues = labels;
        acc.minuteEnd = t.f0.minuteEnd;
      }
      observe(acc, 0, 0, HISTOGRAMS[0].buckets, t.f2);
      return acc;
    }

    @Override
    public WindowAccumulator getResult(WindowAccumulator acc) {
      return acc;
    }

    @Override
    public WindowAccumulator merge(WindowAccumulator a, WindowAccumulator b) {
      return mergeWindowAcc(a, b);
    }
  }

  // ---- 窗口发射函数（直接共享标签数组展开为 MetricSample，避免 LinkedHashMap 复制风暴）----

  static final class MetricWindowEmitter
      extends ProcessWindowFunction<WindowAccumulator, MetricSample, String, TimeWindow> {
    private static final long serialVersionUID = 1L;
    private final String[] labelNames;
    private final String[] bucketLabelNames;
    @Nullable private final String scalarMetricName;
    private final HistogramDef[] histograms;
    private final int[] bucketOffsets;

    private transient QpsMetrics emitQps;
    private transient Counter rowsInCounter;
    private transient Counter samplesEmittedCounter;
    private transient SlidingWindowHistogram windowEmitLatencyHistogram;

    MetricWindowEmitter(
        String[] labelNames, @Nullable String scalarMetricName, HistogramDef[] histograms) {
      this.labelNames = labelNames;
      this.bucketLabelNames = appendLabel(labelNames, "le");
      this.scalarMetricName = scalarMetricName;
      this.histograms = histograms;
      this.bucketOffsets = computeOffsets(histograms);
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
    public void process(
        String key,
        Context context,
        Iterable<WindowAccumulator> elements,
        Collector<MetricSample> out) {
      WindowAccumulator acc = elements.iterator().next();
      if (acc == null || acc.labelValues == null) {
        return;
      }
      if (rowsInCounter != null) {
        rowsInCounter.inc();
      }
      long timestampMs = acc.minuteEnd > 0L ? acc.minuteEnd : context.window().getEnd();
      if (windowEmitLatencyHistogram != null && timestampMs > 0L) {
        windowEmitLatencyHistogram.update(Math.max(0L, System.currentTimeMillis() - timestampMs));
      }

      String[] baseValues = acc.labelValues;
      long emitted = 0L;

      if (scalarMetricName != null) {
        out.collect(new MetricSample(scalarMetricName, labelNames, baseValues, acc.count, timestampMs));
        emitted++;
      }

      for (int h = 0; h < histograms.length; h++) {
        long count = acc.histCounts[h];
        if (count <= 0L) {
          continue;
        }
        HistogramDef def = histograms[h];
        double sum = acc.histSums[h];
        if (Double.isFinite(sum)) {
          out.collect(new MetricSample(def.sumMetricName, labelNames, baseValues, sum, timestampMs));
          emitted++;
        }
        out.collect(new MetricSample(def.countMetricName, labelNames, baseValues, count, timestampMs));
        emitted++;

        int offset = bucketOffsets[h];
        int bucketCount = def.buckets.size();
        long cumulative = 0L;
        for (int i = 0; i < bucketCount; i++) {
          cumulative += acc.histBuckets[offset + i];
          emitBucket(
              def.bucketMetricName,
              bucketLabelNames,
              baseValues,
              def.buckets.label(i),
              cumulative,
              timestampMs,
              out);
          emitted++;
        }
        emitBucket(
            def.bucketMetricName, bucketLabelNames, baseValues, "+Inf", count, timestampMs, out);
        emitted++;
      }

      recordEmitted(emitted, emitQps, samplesEmittedCounter);
    }
  }

  // ---- 公共内部工具 ----

  private static WindowAccumulator createHistogramAcc(int histogramCount, int totalBuckets) {
    WindowAccumulator acc = new WindowAccumulator();
    acc.histSums = new double[histogramCount];
    acc.histCounts = new long[histogramCount];
    acc.histBuckets = new long[totalBuckets];
    return acc;
  }

  private static void observe(
      WindowAccumulator acc,
      int histIndex,
      int bucketOffset,
      HistogramBuckets buckets,
      @Nullable Double value) {
    if (value == null) {
      return;
    }
    observe(acc, histIndex, bucketOffset, buckets, value.doubleValue());
  }

  private static void observe(
      WindowAccumulator acc,
      int histIndex,
      int bucketOffset,
      HistogramBuckets buckets,
      double v) {
    if (!Double.isFinite(v)) {
      return;
    }
    acc.histSums[histIndex] += v;
    acc.histCounts[histIndex]++;
    int idx = buckets.bucketIndex(v);
    if (idx < buckets.size()) {
      acc.histBuckets[bucketOffset + idx]++;
    }
  }

  private static WindowAccumulator mergeWindowAcc(WindowAccumulator a, WindowAccumulator b) {
    if (a.labelValues == null) {
      a.labelValues = b.labelValues;
    }
    if (a.minuteEnd == 0L) {
      a.minuteEnd = b.minuteEnd;
    }
    a.count += b.count;
    if (a.histCounts != null && b.histCounts != null) {
      for (int i = 0; i < a.histCounts.length; i++) {
        a.histSums[i] += b.histSums[i];
        a.histCounts[i] += b.histCounts[i];
      }
      for (int i = 0; i < a.histBuckets.length; i++) {
        a.histBuckets[i] += b.histBuckets[i];
      }
    }
    return a;
  }

  private static int[] computeOffsets(HistogramDef[] histograms) {
    int[] offsets = new int[histograms.length];
    int offset = 0;
    for (int i = 0; i < histograms.length; i++) {
      offsets[i] = offset;
      offset += histograms[i].buckets.size();
    }
    return offsets;
  }

  private static int totalBuckets(HistogramDef[] histograms) {
    int total = 0;
    for (HistogramDef def : histograms) {
      total += def.buckets.size();
    }
    return total;
  }

  private static String[] appendLabel(String[] names, String extra) {
    String[] result = Arrays.copyOf(names, names.length + 1);
    result[names.length] = extra;
    return result;
  }

  private static void emitBucket(
      String bucketMetricName,
      String[] bucketLabelNames,
      String[] baseValues,
      String le,
      long count,
      long timestampMs,
      Collector<MetricSample> out) {
    String[] bucketValues = Arrays.copyOf(baseValues, baseValues.length + 1);
    bucketValues[baseValues.length] = le;
    out.collect(
        new MetricSample(bucketMetricName, bucketLabelNames, bucketValues, count, timestampMs));
  }

  private static void recordEmitted(
      long emitted, @Nullable QpsMetrics emitQps, @Nullable Counter samplesEmittedCounter) {
    if (emitted <= 0L) {
      return;
    }
    if (emitQps != null) {
      emitQps.mark(emitted);
    }
    if (samplesEmittedCounter != null) {
      samplesEmittedCounter.inc(emitted);
    }
  }
}
