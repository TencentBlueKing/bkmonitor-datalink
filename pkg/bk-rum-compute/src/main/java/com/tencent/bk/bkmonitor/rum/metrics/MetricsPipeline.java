// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import com.tencent.bk.bkmonitor.rum.identity.RumEntityKey;
import com.tencent.bk.bkmonitor.rum.identity.RumEventIdentity;
import com.tencent.bk.bkmonitor.rum.metrics.LocalMetricMiniBatchOperator.LocalBatchEntry;
import com.tencent.bk.bkmonitor.rum.metrics.LocalMetricMiniBatchOperator.SerializableKeyExtractor;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.ApiAggregate;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.BatchMergeAggregate;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.ErrorAggregate;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.HistogramDef;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.LoadPhaseAggregate;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.MetricWindowEmitter;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.OutcomeAggregate;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.PvUvWindowFunction;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.StaticAssetAggregate;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.VitalsAggregate;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.WindowAccumulator;
import com.tencent.bk.bkmonitor.rum.model.MetricInputEvent;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import com.tencent.bk.bkmonitor.rum.model.OutcomeInput;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.ViewExperienceInput;
import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import java.time.Duration;
import java.util.List;
import java.util.Map;
import org.apache.flink.api.common.functions.AggregateFunction;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.state.StateTtlConfig;
import org.apache.flink.api.common.state.ValueState;
import org.apache.flink.api.common.state.ValueStateDescriptor;
import org.apache.flink.api.common.typeinfo.TypeInformation;
import org.apache.flink.api.java.tuple.Tuple2;
import org.apache.flink.api.java.tuple.Tuple3;
import org.apache.flink.metrics.Counter;
import org.apache.flink.streaming.api.datastream.DataStream;
import org.apache.flink.streaming.api.datastream.SingleOutputStreamOperator;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.functions.KeyedProcessFunction;
import org.apache.flink.streaming.api.functions.ProcessFunction;
import org.apache.flink.streaming.api.windowing.assigners.TumblingEventTimeWindows;
import org.apache.flink.util.Collector;
import org.apache.flink.util.OutputTag;

/**
 * 基于 DataStream 的多指标域 1 分钟滚动窗口聚合流水线。
 *
 * <p>上游共享同一 {@link DataStream}&lt;{@link RumEvent}&gt; 与 Watermark，前置按指标域侧输出分流后直接进入各自的
 * 1 分钟事件时间滚动窗口增量聚合，最后 {@code union} 为统一 {@link MetricSample} 流写入 VM，彻底消除
 * {@code DataStream <-> RowData} 转换与跨规则重复广播。
 */
public final class MetricsPipeline {

  // 未传会话窗口配置时使用以下默认值，依次为空闲间隔、最长会话时长和允许迟到时长。
  private static final Duration DEFAULT_GAP = Duration.ofMinutes(15);
  private static final Duration DEFAULT_MAX_DURATION = Duration.ofHours(4);
  private static final Duration DEFAULT_LATENESS = Duration.ofHours(2);
  // 页面体验独立于 Session/View 明细窗口：收到 end 后短宽限即清理，未收到 end 按空闲与上限兜底。
  static final Duration DEFAULT_EXPERIENCE_END_GRACE = Duration.ofMinutes(1);
  static final Duration DEFAULT_EXPERIENCE_IDLE_TIMEOUT = Duration.ofMinutes(15);
  static final Duration DEFAULT_EXPERIENCE_MAX_WAIT = Duration.ofMinutes(30);
  private static final Duration ONE_MINUTE = Duration.ofMinutes(1);
  private static final long MINUTE_MS = 60_000L;
  private static final HistogramDef[] NO_HISTOGRAMS = new HistogramDef[0];

  // 前置分流侧输出：统一在 PrepareMetrics 中只提取 1 次公共维度后按指标域分流，消除 Source 线程多路重复提取。
  private static final OutputTag<MetricInputEvent> VIEW_STARTS =
      new OutputTag<MetricInputEvent>("metrics-view-starts") {};
  private static final OutputTag<MetricInputEvent> API_BYPASS_DEDUP =
      new OutputTag<MetricInputEvent>("metrics-api-bypass-dedup") {};
  private static final OutputTag<MetricInputEvent> STATIC_BYPASS_DEDUP =
      new OutputTag<MetricInputEvent>("metrics-static-bypass-dedup") {};
  private static final OutputTag<MetricInputEvent> ERROR_BYPASS_DEDUP =
      new OutputTag<MetricInputEvent>("metrics-error-bypass-dedup") {};
  private static final OutputTag<ViewExperienceInput> VIEW_EXPERIENCE =
      new OutputTag<ViewExperienceInput>("metrics-view-experience") {};
  private static final OutputTag<OutcomeInput> VIEW_OUTCOMES =
      new OutputTag<OutcomeInput>("metrics-view-outcomes") {};
  private static final OutputTag<OutcomeInput> SESSION_OUTCOMES =
      new OutputTag<OutcomeInput>("metrics-session-outcomes") {};
  private static final OutputTag<MetricInputEvent> STATIC_DEDUP =
      new OutputTag<MetricInputEvent>("metrics-static-dedup") {};
  static final OutputTag<MetricInputEvent> ERROR_DEDUP =
      new OutputTag<MetricInputEvent>("metrics-error-dedup") {};

  private MetricsPipeline() {}

  /** 使用默认字符串截断上限（512）装配指标统计分支。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env, DataStream<RumEvent> events) {
    return build(env, events, MetricInputEvent.DEFAULT_MAX_STRING_CHARS);
  }

  /** 在给定 {@link StreamExecutionEnvironment} 上装配指标统计分支，返回合并后的通用指标流。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env, DataStream<RumEvent> events, int maxStringChars) {
    return build(env, events, maxStringChars, DEFAULT_GAP, DEFAULT_MAX_DURATION, DEFAULT_LATENESS);
  }

  /** 独立指定体验指标最长等待时长，访问结果仍采用默认会话窗口。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env,
      DataStream<RumEvent> events,
      int maxStringChars,
      Duration experienceDelay) {
    Duration endGrace =
        experienceDelay.compareTo(DEFAULT_EXPERIENCE_END_GRACE) < 0
            ? experienceDelay
            : DEFAULT_EXPERIENCE_END_GRACE;
    Duration idleTimeout =
        experienceDelay.compareTo(DEFAULT_EXPERIENCE_IDLE_TIMEOUT) < 0
            ? experienceDelay
            : DEFAULT_EXPERIENCE_IDLE_TIMEOUT;
    return buildWithExperienceTimeouts(
        events,
        maxStringChars,
        DEFAULT_GAP,
        DEFAULT_MAX_DURATION,
        endGrace,
        idleTimeout,
        experienceDelay,
        true);
  }

  /** 访问结果沿用会话窗口配置；页面体验使用独立的短周期（1m end 宽限 / 15m 空闲 / 30m 上限），默认开启 Local MiniBatch。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env,
      DataStream<RumEvent> events,
      int maxStringChars,
      Duration gap,
      Duration maxDuration,
      Duration lateness) {
    return build(env, events, maxStringChars, gap, maxDuration, lateness, true);
  }

  /** 访问结果沿用会话窗口配置；可通过 {@code localBatchEnabled} 控制是否开启 1m 指标窗口的 Local MiniBatch 预聚合。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env,
      DataStream<RumEvent> events,
      int maxStringChars,
      Duration gap,
      Duration maxDuration,
      Duration lateness,
      boolean localBatchEnabled) {
    return buildWithExperienceTimeouts(
        events,
        maxStringChars,
        gap,
        maxDuration,
        DEFAULT_EXPERIENCE_END_GRACE,
        DEFAULT_EXPERIENCE_IDLE_TIMEOUT,
        DEFAULT_EXPERIENCE_MAX_WAIT,
        localBatchEnabled);
  }

  private static DataStream<MetricSample> buildWithExperienceTimeouts(
      DataStream<RumEvent> events,
      int maxStringChars,
      Duration gap,
      Duration maxDuration,
      Duration experienceEndGrace,
      Duration experienceIdleTimeout,
      Duration experienceMaxWait,
      boolean localBatchEnabled) {
    SingleOutputStreamOperator<Tuple2<String, MetricInputEvent>> prepared =
        events
            .process(new PrepareMetrics(maxStringChars))
            .name("metrics-extract-events")
            .uid("metrics-extract-events");

    SingleOutputStreamOperator<MetricInputEvent> dedupedApi =
        prepared
            .keyBy(pair -> pair.f0)
            .process(new DeduplicateMetrics())
            .name("metrics-dedup-resource-error")
            .uid("metrics-dedup-resource-error");

    DataStream<MetricSample> apiRequests =
        build1mMetricWindow(
            dedupedApi.union(prepared.getSideOutput(API_BYPASS_DEDUP)),
            MetricWindowFunctions::apiKey,
            new ApiAggregate(),
            MetricWindowFunctions.API_LABELS,
            "api_request_count",
            ApiAggregate.HISTOGRAMS,
            "api-requests",
            localBatchEnabled);

    DataStream<MetricSample> staticAssets =
        build1mMetricWindow(
            dedupedApi
                .getSideOutput(STATIC_DEDUP)
                .union(prepared.getSideOutput(STATIC_BYPASS_DEDUP)),
            MetricWindowFunctions::staticKey,
            new StaticAssetAggregate(),
            MetricWindowFunctions.STATIC_LABELS,
            "asset_load_count",
            StaticAssetAggregate.HISTOGRAMS,
            "static-assets",
            localBatchEnabled);

    DataStream<MetricSample> pvAndUv =
        prepared
            .getSideOutput(VIEW_STARTS)
            .keyBy(MetricWindowFunctions::pvUvKey)
            .process(new PvUvWindowFunction())
            .name("metrics-1m-window-pv-and-uv")
            .uid("metrics-1m-window-pv-and-uv");

    DataStream<MetricSample> jsErrors =
        build1mMetricWindow(
            dedupedApi
                .getSideOutput(ERROR_DEDUP)
                .union(prepared.getSideOutput(ERROR_BYPASS_DEDUP)),
            MetricWindowFunctions::errorKey,
            new ErrorAggregate(),
            MetricWindowFunctions.ERROR_LABELS,
            "error_count",
            NO_HISTOGRAMS,
            "js-errors",
            localBatchEnabled);

    SingleOutputStreamOperator<ViewExperienceState> experience =
        prepared
            .getSideOutput(VIEW_EXPERIENCE)
            .keyBy(ViewExperienceInput::getEntityKey)
            .process(
                new ViewExperienceFunction(
                    experienceEndGrace.toMillis(),
                    experienceIdleTimeout.toMillis(),
                    experienceMaxWait.toMillis()))
            .name("metrics-collect-web-vitals-and-load-phases")
            .uid("metrics-collect-web-vitals-and-load-phases");

    DataStream<MetricSample> webVitals =
        experience
            .keyBy(MetricWindowFunctions::vitalsKey)
            .window(TumblingEventTimeWindows.of(ONE_MINUTE))
            .aggregate(
                new VitalsAggregate(),
                new MetricWindowEmitter(
                    MetricWindowFunctions.VITALS_LABELS, null, VitalsAggregate.HISTOGRAMS))
            .name("metrics-1m-window-web-vitals")
            .uid("metrics-1m-window-web-vitals");

    DataStream<MetricSample> loadPhases =
        experience
            .getSideOutput(ViewExperienceFunction.LOAD_PHASES_OUTPUT)
            .keyBy(MetricWindowFunctions::loadPhaseKey)
            .window(TumblingEventTimeWindows.of(ONE_MINUTE))
            .aggregate(
                new LoadPhaseAggregate(),
                new MetricWindowEmitter(
                    MetricWindowFunctions.LOAD_PHASE_LABELS, null, LoadPhaseAggregate.HISTOGRAMS))
            .name("metrics-1m-window-page-load-phases")
            .uid("metrics-1m-window-page-load-phases");

    DataStream<MetricSample> viewOutcomes =
        buildOutcomeWindow(
            prepared.getSideOutput(VIEW_OUTCOMES),
            VisitOutcomeFunction.Scope.VIEW,
            gap,
            maxDuration,
            MetricWindowFunctions.VIEW_OUTCOME_LABELS,
            "view_count",
            true,
            "metrics-1m-window-view-success-error");

    DataStream<MetricSample> sessionOutcomes =
        buildOutcomeWindow(
            prepared.getSideOutput(SESSION_OUTCOMES),
            VisitOutcomeFunction.Scope.SESSION,
            gap,
            maxDuration,
            MetricWindowFunctions.SESSION_OUTCOME_LABELS,
            "session_count",
            false,
            "metrics-1m-window-session-success-error");

    return unionStreams(
        List.of(
            apiRequests,
            staticAssets,
            pvAndUv,
            viewOutcomes,
            webVitals,
            loadPhases,
            sessionOutcomes,
            jsErrors));
  }

  private static DataStream<MetricSample> build1mMetricWindow(
      DataStream<MetricInputEvent> input,
      SerializableKeyExtractor<MetricInputEvent> keyExtractor,
      AggregateFunction<MetricInputEvent, WindowAccumulator, WindowAccumulator> aggregateFunction,
      String[] labelNames,
      String scalarMetricName,
      HistogramDef[] histograms,
      String domain,
      boolean localBatchEnabled) {
    String windowOpId = "metrics-1m-window-" + domain;
    MetricWindowEmitter emitter = new MetricWindowEmitter(labelNames, scalarMetricName, histograms);
    if (!localBatchEnabled) {
      return input
          .keyBy(keyExtractor::extract)
          .window(TumblingEventTimeWindows.of(ONE_MINUTE))
          .aggregate(aggregateFunction, emitter)
          .name(windowOpId)
          .uid(windowOpId);
    }
    String localOpId = "metrics-local-batch-" + domain;
    return input
        .transform(
            localOpId,
            TypeInformation.of(LocalBatchEntry.class),
            new LocalMetricMiniBatchOperator<>(keyExtractor, aggregateFunction))
        .uid(localOpId)
        .keyBy(LocalBatchEntry::getGroupKey)
        .window(TumblingEventTimeWindows.of(ONE_MINUTE))
        .aggregate(new BatchMergeAggregate(histograms), emitter)
        .name(windowOpId)
        .uid(windowOpId);
  }

  private static DataStream<MetricSample> buildOutcomeWindow(
      DataStream<OutcomeInput> inputs,
      VisitOutcomeFunction.Scope scope,
      Duration gap,
      Duration maxDuration,
      String[] labelNames,
      String metricName,
      boolean includeUrlTemplate,
      String windowOpId) {
    String judgeId = "metrics-judge-" + scope.spanType + "-success-error";
    DataStream<Tuple3<MetricInputEvent, String, Long>> outcomes =
        inputs
            .keyBy(OutcomeInput::getEntityKey)
            .process(new VisitOutcomeFunction(scope, gap.toMillis(), maxDuration.toMillis()))
            .name(judgeId)
            .uid(judgeId);
    return outcomes
        .keyBy(
            includeUrlTemplate
                ? MetricWindowFunctions::viewOutcomeKey
                : MetricWindowFunctions::sessionOutcomeKey)
        .window(TumblingEventTimeWindows.of(ONE_MINUTE))
        .aggregate(
            new OutcomeAggregate(includeUrlTemplate),
            new MetricWindowEmitter(labelNames, metricName, NO_HISTOGRAMS))
        .name(windowOpId)
        .uid(windowOpId);
  }

  private static DataStream<MetricSample> unionStreams(List<DataStream<MetricSample>> streams) {
    DataStream<MetricSample> first = streams.get(0);
    if (streams.size() == 1) {
      return first;
    }
    // DataStream.union 变参需要泛型数组，streams 元素类型已由调用方保证为 DataStream<MetricSample>。
    @SuppressWarnings("unchecked")
    DataStream<MetricSample>[] rest = streams.subList(1, streams.size()).toArray(new DataStream[0]);
    return first.union(rest);
  }

  /**
   * 指标分支统一前置分流算子：对每条有效事件仅提取 1 次 18 个公共维度，按域路由到去重主输出与各侧输出
   *（资源/错误旁路、PV/UV、页面体验、页面与会话结果），避免 Source 线程在多个独立分支中重复解析属性。
   */
  private static final class PrepareMetrics
      extends ProcessFunction<RumEvent, Tuple2<String, MetricInputEvent>> {
    private static final long serialVersionUID = 1L;
    private final int maxStringChars;
    private transient Counter resourceEvents;
    private transient Counter missingIdentity;
    private transient Counter missingErrorIdentity;

    private PrepareMetrics(int maxStringChars) {
      this.maxStringChars = maxStringChars;
    }

    @Override
    public void open(OpenContext context) {
      var metrics = getRuntimeContext().getMetricGroup().addGroup("metrics");
      resourceEvents = metrics.counter("resource_events_in");
      missingIdentity = metrics.counter("resource_missing_identity");
      missingErrorIdentity = metrics.counter("error_missing_identity");
    }

    @Override
    public void processElement(
        RumEvent event, Context ctx, Collector<Tuple2<String, MetricInputEvent>> out) {
      if (event == null || event.getEventTime() <= 0L) {
        return;
      }
      Span span = event.getSpan();
      if (span == null || span.getBkBizId() == null) {
        return;
      }
      String appName = span.getAppName();
      if (appName == null || appName.trim().isEmpty()) {
        return;
      }

      Map<String, Object> attrs = span.getAttributes();
      String normalizedType = event.normalizedSpanType();
      String resolvedType = MetricInputEvent.resolveSpanType(event, span);
      String viewId = event.viewId();
      String sessionId = event.sessionIdForKey();

      boolean needViewOutcome = !viewId.isEmpty();
      boolean needSessionOutcome = !sessionId.isEmpty();
      boolean needExperience =
          needViewOutcome && ("view".equals(normalizedType) || "vital".equals(normalizedType));
      boolean needResource = "resource".equals(resolvedType);
      boolean needError = "error".equals(resolvedType);
      boolean needViewStart =
          "view".equals(resolvedType)
              && needViewOutcome
              && "start".equals(SpanAttributes.getAttributeStringTrimmed(attrs, "view.phase"));

      if (!needViewOutcome
          && !needSessionOutcome
          && !needExperience
          && !needResource
          && !needError
          && !needViewStart) {
        return;
      }

      MetricInputEvent common = MetricInputEvent.commonLabels(event, maxStringChars);
      String viewEntityKey = needViewOutcome ? RumEntityKey.of(span, viewId) : null;

      if (needViewOutcome) {
        ctx.output(
            VIEW_OUTCOMES,
            OutcomeInput.fromCommon(
                event, viewEntityKey, "view", "view.phase", false, normalizedType, common));
      }
      if (needSessionOutcome) {
        ctx.output(
            SESSION_OUTCOMES,
            OutcomeInput.fromCommon(
                event,
                RumEntityKey.of(span, sessionId),
                "session",
                "session.phase",
                true,
                normalizedType,
                common));
      }
      if (needExperience) {
        MetricInputEvent expLabels =
            (needViewStart || needResource || needError) ? common.copyCommonLabels() : common;
        ctx.output(
            VIEW_EXPERIENCE,
            ViewExperienceInput.fromCommon(event, viewEntityKey, maxStringChars, expLabels));
      }

      if (!needViewStart && !needResource && !needError) {
        return;
      }

      MetricInputEvent flat =
          MetricInputEvent.enrichEligibleEvent(
              event, span, attrs, resolvedType, maxStringChars, common);
      if (needViewStart) {
        ctx.output(VIEW_STARTS, flat);
        return;
      }
      if (!needError) {
        resourceEvents.inc();
      }
      String identity = RumEventIdentity.of(event);
      if (identity == null) {
        if (needError) {
          missingErrorIdentity.inc();
          ctx.output(ERROR_BYPASS_DEDUP, flat);
        } else {
          missingIdentity.inc();
          routeResourceBypass(flat, ctx);
        }
        return;
      }
      long minute = ctx.timestamp() / MINUTE_MS;
      out.collect(Tuple2.of(minute + (needError ? ":error:" : ":") + identity, flat));
    }

    private static void routeResourceBypass(MetricInputEvent flat, Context ctx) {
      if (MetricInputEvent.RESOURCE_TYPE_API.equals(flat.getResourceType())) {
        ctx.output(API_BYPASS_DEDUP, flat);
      } else if (MetricInputEvent.RESOURCE_TYPE_STATIC.equals(flat.getResourceType())) {
        ctx.output(STATIC_BYPASS_DEDUP, flat);
      }
    }
  }

  /**
   * 按事件分钟与 Span 身份去重，并直接按 API / 静态资源 / 错误分流；使用处理时间 State TTL + RocksDB
   * Compaction Filter 后台异步回收，避免整分钟集中清理毛刺。
   */
  static final class DeduplicateMetrics
      extends KeyedProcessFunction<String, Tuple2<String, MetricInputEvent>, MetricInputEvent> {
    private static final long serialVersionUID = 1L;
    static final Duration STATE_TTL = Duration.ofMinutes(5);
    // 按事件分钟和 Span 身份隔离。null 表示首次到达，true 表示本分钟已经计数。
    private transient ValueState<Boolean> seen;
    // 仅统计被丢弃的重复资源事件，重复错误由 errorDuplicates 单独统计。
    private transient Counter duplicates;
    private transient Counter errorDuplicates;

    @Override
    public void open(OpenContext context) {
      ValueStateDescriptor<Boolean> descriptor = new ValueStateDescriptor<>("seen", Boolean.class);
      descriptor.enableTimeToLive(
          StateTtlConfig.newBuilder(STATE_TTL)
              .setUpdateType(StateTtlConfig.UpdateType.OnCreateAndWrite)
              .setStateVisibility(StateTtlConfig.StateVisibility.NeverReturnExpired)
              .cleanupFullSnapshot()
              .cleanupInRocksdbCompactFilter(1000L)
              .build());
      seen = getRuntimeContext().getState(descriptor);
      var metrics = getRuntimeContext().getMetricGroup().addGroup("metrics");
      duplicates = metrics.counter("resource_duplicates");
      errorDuplicates = metrics.counter("error_duplicates");
    }

    @Override
    public void processElement(
        Tuple2<String, MetricInputEvent> input, Context ctx, Collector<MetricInputEvent> out)
        throws Exception {
      long lastMs = (ctx.timestamp() / MINUTE_MS + 1) * MINUTE_MS - 1;
      if (lastMs <= ctx.timerService().currentWatermark()) {
        return;
      }
      MetricInputEvent event = input.f1;
      boolean error = "error".equals(event.getSpanType());
      if (seen.value() != null) {
        if (error) {
          errorDuplicates.inc();
        } else {
          duplicates.inc();
        }
        return;
      }
      seen.update(true);
      if (error) {
        ctx.output(ERROR_DEDUP, event);
      } else if (MetricInputEvent.RESOURCE_TYPE_API.equals(event.getResourceType())) {
        out.collect(event);
      } else if (MetricInputEvent.RESOURCE_TYPE_STATIC.equals(event.getResourceType())) {
        ctx.output(STATIC_DEDUP, event);
      }
    }
  }
}
