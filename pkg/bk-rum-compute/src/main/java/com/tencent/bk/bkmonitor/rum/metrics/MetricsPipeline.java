// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import static org.apache.flink.table.api.Expressions.$;

import com.tencent.bk.bkmonitor.rum.identity.RumEventIdentity;
import com.tencent.bk.bkmonitor.rum.model.MetricInputEvent;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import com.tencent.bk.bkmonitor.rum.model.OutcomeInput;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import java.time.Duration;
import java.time.ZoneOffset;
import java.util.ArrayList;
import java.util.List;
import java.util.function.Function;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.state.StateTtlConfig;
import org.apache.flink.api.common.state.ValueState;
import org.apache.flink.api.common.state.ValueStateDescriptor;
import org.apache.flink.api.java.tuple.Tuple2;
import org.apache.flink.api.java.tuple.Tuple3;
import org.apache.flink.metrics.Counter;
import org.apache.flink.streaming.api.datastream.DataStream;
import org.apache.flink.streaming.api.datastream.SingleOutputStreamOperator;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.functions.KeyedProcessFunction;
import org.apache.flink.streaming.api.functions.ProcessFunction;
import org.apache.flink.table.api.ApiExpression;
import org.apache.flink.table.api.DataTypes;
import org.apache.flink.table.api.Schema;
import org.apache.flink.table.api.Table;
import org.apache.flink.table.api.TableConfig;
import org.apache.flink.table.api.bridge.java.StreamTableEnvironment;
import org.apache.flink.util.Collector;
import org.apache.flink.util.OutputTag;

/**
 * 基于 Flink SQL 的多指标域聚合流水线。
 *
 * <p>上游共享同一 {@link DataStream}&lt;{@link RumEvent}&gt; 与 Watermark，经单次前置过滤与拍平注册为
 * {@code rum_events} 临时视图；开启 MiniBatch + Local-Global 两阶段聚合缓解热点 key 倾斜，并行执行
 * {@link SqlMetricRule#defaultRules()} 后 {@code union} 为统一 {@link MetricSample} 流写入 VM。
 */
public final class MetricsPipeline {

  public static final String SOURCE_VIEW_NAME = "rum_events";

  // 未传会话窗口配置时使用以下默认值，依次为空闲间隔、最长会话时长和允许迟到时长。
  private static final Duration DEFAULT_GAP = Duration.ofMinutes(15);
  private static final Duration DEFAULT_MAX_DURATION = Duration.ofHours(4);
  private static final Duration DEFAULT_LATENESS = Duration.ofHours(2);
  private static final long MINUTE_MS = 60_000L;
  // 页面 start 和缺少去重身份的资源、错误事件从这里直接进入 SQL 聚合。
  private static final OutputTag<MetricInputEvent> BYPASS_DEDUP =
      new OutputTag<MetricInputEvent>("metrics-bypass-dedup") {};

  private MetricsPipeline() {}

  /** 使用默认字符串截断上限（512）装配 SQL 统计分支。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env, DataStream<RumEvent> events) {
    return build(env, events, MetricInputEvent.DEFAULT_MAX_STRING_CHARS);
  }

  /** 在给定 {@link StreamExecutionEnvironment} 上装配 SQL 统计分支，返回合并后的通用指标流。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env, DataStream<RumEvent> events, int maxStringChars) {
    return build(env, events, maxStringChars, DEFAULT_GAP, DEFAULT_MAX_DURATION, DEFAULT_LATENESS);
  }

  /** 独立指定体验指标延迟，访问结果仍采用默认会话窗口。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env,
      DataStream<RumEvent> events,
      int maxStringChars,
      Duration experienceDelay) {
    return buildWithExperienceDelay(
        env,
        events,
        maxStringChars,
        DEFAULT_GAP,
        DEFAULT_MAX_DURATION,
        experienceDelay);
  }

  /** 仅页面体验等待迟到修正，页面与会话结果使用原水位线。 */
  public static DataStream<MetricSample> build(
      StreamExecutionEnvironment env,
      DataStream<RumEvent> events,
      int maxStringChars,
      Duration gap,
      Duration maxDuration,
      Duration lateness) {
    return buildWithExperienceDelay(
        env,
        events,
        maxStringChars,
        gap,
        maxDuration,
        maxDuration.plus(gap).plus(lateness));
  }

  private static DataStream<MetricSample> buildWithExperienceDelay(
      StreamExecutionEnvironment env,
      DataStream<RumEvent> events,
      int maxStringChars,
      Duration gap,
      Duration maxDuration,
      Duration experienceDelay) {
    SingleOutputStreamOperator<Tuple2<String, MetricInputEvent>> prepared =
        events
            .process(new PrepareMetrics(maxStringChars))
            .name("metrics-prepare-resource-events")
            .uid("prepare-sql-metric-events");

    DataStream<MetricInputEvent> metricEvents =
        prepared
            .keyBy(pair -> pair.f0)
            .process(new DeduplicateMetrics())
            .name("metrics-deduplicate-resources")
            .uid("metrics-deduplicate-resources")
            .union(prepared.getSideOutput(BYPASS_DEDUP));

    StreamTableEnvironment tableEnv = StreamTableEnvironment.create(env);
    configureTablePerformance(tableEnv.getConfig());
    DataStream<Tuple3<ViewExperienceState, String, Double>> experience =
        events
            .filter(ViewExperienceFunction::accepts)
            .name("metrics-filter-experience")
            .uid("metrics-filter-experience")
            .keyBy(VisitOutcomeFunction.Scope.VIEW::key)
            .process(new ViewExperienceFunction(maxStringChars, experienceDelay.toMillis()))
            .name("metrics-finalize-experience")
            .uid("metrics-finalize-experience");
    registerSourceView(tableEnv, metricEvents, experience);
    for (VisitOutcomeFunction.Scope scope : VisitOutcomeFunction.Scope.values()) {
      String filterUid = "metrics-filter-" + scope.spanType + "-outcome";
      String projectUid = "metrics-project-" + scope.spanType + "-outcome";
      String outcomeUid = scope == VisitOutcomeFunction.Scope.VIEW
          ? "metrics-view-outcome" : "metrics-finalize-session-outcome";
      DataStream<Tuple3<MetricInputEvent, String, Long>> outcomes =
          events.filter(scope::accepts)
              .name(filterUid)
              .uid(filterUid)
              .map(event -> scope.toInput(event, maxStringChars))
              .name(projectUid)
              .uid(projectUid)
              .keyBy(OutcomeInput::getEntityKey)
              .process(new VisitOutcomeFunction(scope, gap.toMillis(), maxDuration.toMillis()))
              .name(outcomeUid)
              .uid(outcomeUid);
      registerOutcome(tableEnv, scope == VisitOutcomeFunction.Scope.VIEW
          ? SqlMetricRule.VIEW_OUTCOMES : SqlMetricRule.SESSION_OUTCOMES, outcomes);
    }

    List<SqlMetricRule> rules = SqlMetricRule.defaultRules();
    List<DataStream<MetricSample>> ruleStreams = new ArrayList<>(rules.size());
    for (SqlMetricRule rule : rules) {
      String opUid = "sql-metrics-" + rule.name();
      String opName = "metrics-1m-tumble-" + rule.name();
      DataStream<MetricSample> stream =
          tableEnv
              .toDataStream(tableEnv.sqlQuery(rule.sql()))
              .flatMap(new MetricRowMapper(rule))
              .name(opName)
              .uid(opUid);
      ruleStreams.add(stream);
    }
    return unionStreams(ruleStreams);
  }

  private static void configureTablePerformance(TableConfig tableConfig) {
    // 固定使用 UTC 解释 TIMESTAMP，保证 window_end 转 epoch 毫秒与机器本地时区无关。
    tableConfig.setLocalTimeZone(ZoneOffset.UTC);
    // 开启 MiniBatch + Local-Global 两阶段聚合，缓解热门接口/应用的数据倾斜并降低 RocksDB 读写频率。
    tableConfig.set("table.exec.mini-batch.enabled", "true");
    tableConfig.set("table.exec.mini-batch.allow-latency", "1 s");
    tableConfig.set("table.exec.mini-batch.size", "5000");
    tableConfig.set("table.optimizer.agg-phase-strategy", "TWO_PHASE");
  }

  private static void registerSourceView(
      StreamTableEnvironment tableEnv,
      DataStream<MetricInputEvent> metricEvents,
      DataStream<Tuple3<ViewExperienceState, String, Double>> experience) {
    Schema sourceSchema =
        Schema.newBuilder()
            .columnByMetadata("event_time", DataTypes.TIMESTAMP_LTZ(3), "rowtime")
            .watermark("event_time", "SOURCE_WATERMARK()")
            .build();
    Table view =
        tableEnv
            .fromDataStream(metricEvents, sourceSchema)
            .select(
                columns(
                    name -> $(name),
                    $("spanType").as("span_type"),
                    $("userId").as("user_id"),
                    $("errorType").as("error_type"),
                    $("errorSource").as("error_source"),
                    $("targetUrlTemplate").as("target_url_template"),
                    $("resourceType").as("resource_type"),
                    $("httpRequestMethod").as("http_method"),
                    $("initiatorType").as("initiator_type"),
                    $("codeType").as("code_type"),
                    $("code").as("code"),
                    $("durationSeconds").as("duration_seconds"),
                    $("responseSizeBytes").as("response_size_bytes"),
                    $("transferSizeBytes").as("transfer_size_bytes"),
                    $("event_time")));
    tableEnv.createTemporaryView(SOURCE_VIEW_NAME, view);
    Table samples =
        tableEnv
            .fromDataStream(experience, sourceSchema)
            .select(
                columns(
                    name -> $("f0").get("labels").get(name),
                    $("f0").get("loadingType").as("loading_type"),
                    $("f0").get("minuteEnd").as("minute_end"),
                    $("f0").get("vitals").at(1).as("lcp"),
                    $("f0").get("vitals").at(2).as("inp"),
                    $("f0").get("vitals").at(3).as("cls"),
                    $("f0").get("vitals").at(4).as("fcp"),
                    $("f0").get("vitals").at(5).as("ttfb"),
                    $("f1").as("load_phase"),
                    $("f2").as("phase_seconds"),
                    $("event_time")));
    tableEnv.createTemporaryView(SqlMetricRule.EXPERIENCE_VIEW, samples);
  }

  private static void registerOutcome(
      StreamTableEnvironment tableEnv,
      String tableName,
      DataStream<Tuple3<MetricInputEvent, String, Long>> results) {
    // f2 是结果分钟的右边界，减 1 ms 使事件落回所属分钟。
    Schema schema =
        Schema.newBuilder()
            .columnByExpression("event_time", "TO_TIMESTAMP_LTZ(f2 - 1, 3)")
            .watermark("event_time", "SOURCE_WATERMARK()")
            .build();
    Table table =
        tableEnv
            .fromDataStream(results, schema)
            .select(
                columns(
                    field -> $("f0").get(field),
                    $("f1").as("code_type"),
                    $("f2").as("minute_end"),
                    $("event_time")));
    tableEnv.createTemporaryView(tableName, table);
  }

  private static ApiExpression[] columns(Function<String, ApiExpression> field, ApiExpression... extra) {
    List<ApiExpression> columns = new ArrayList<>(SqlMetricRule.COMMON_LABELS.size() + extra.length);
    for (SqlMetricRule.CommonLabel label : SqlMetricRule.CommonLabel.values()) {
      columns.add(field.apply(label.field).as(label.column));
    }
    columns.addAll(List.of(extra));
    return columns.toArray(new ApiExpression[0]);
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

  /** 页面开始事件和缺少身份的 Span 直接计数，跳过去重分区。 */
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
      MetricInputEvent flat = MetricInputEvent.fromEligibleEvent(event, maxStringChars);
      if (flat == null) {
        return;
      }
      if ("view".equals(flat.getSpanType())) {
        ctx.output(BYPASS_DEDUP, flat);
        return;
      }
      boolean error = "error".equals(flat.getSpanType());
      if (!error) {
        resourceEvents.inc();
      }
      String identity = RumEventIdentity.of(event);
      if (identity == null) {
        (error ? missingErrorIdentity : missingIdentity).inc();
        ctx.output(BYPASS_DEDUP, flat);
        return;
      }
      long minute = ctx.timestamp() / MINUTE_MS;
      out.collect(Tuple2.of(minute + (error ? ":error:" : ":") + identity, flat));
    }
  }

  /**
   * 按事件分钟与 Span 身份去重；使用处理时间 State TTL + RocksDB Compaction Filter 后台异步回收，
   * 避免为每条 Span 注册整分钟 EventTime Timer 导致高 QPS 下整分钟集中清理毛刺。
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
      if (seen.value() != null) {
        if ("error".equals(input.f1.getSpanType())) {
          errorDuplicates.inc();
        } else {
          duplicates.inc();
        }
        return;
      }
      seen.update(true);
      out.collect(input.f1);
    }
  }
}
