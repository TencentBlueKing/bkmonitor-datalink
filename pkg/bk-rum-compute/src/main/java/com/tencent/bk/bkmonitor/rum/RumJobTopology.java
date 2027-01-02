// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum;

import com.tencent.bk.bkmonitor.rum.eventtime.IdleProgressWatermarks;
import com.tencent.bk.bkmonitor.rum.identity.RumEntityKey;
import com.tencent.bk.bkmonitor.rum.identity.RumEventIdentity;
import com.tencent.bk.bkmonitor.rum.metrics.MetricsPipeline;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.SessionDocument;
import com.tencent.bk.bkmonitor.rum.model.SessionInput;
import com.tencent.bk.bkmonitor.rum.model.ViewDocument;
import com.tencent.bk.bkmonitor.rum.model.ViewInput;
import com.tencent.bk.bkmonitor.rum.serde.RumEventDeserializationSchema;
import com.tencent.bk.bkmonitor.rum.serde.RumEventSerializationSchema;
import com.tencent.bk.bkmonitor.rum.sink.elasticsearch.ElasticsearchSinkFactory;
import com.tencent.bk.bkmonitor.rum.sink.victoriametrics.VictoriaMetricsSink;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import com.tencent.bk.bkmonitor.rum.window.BoundedEventTimeSessionWindows;
import com.tencent.bk.bkmonitor.rum.window.SessionSnapshotTrigger;
import com.tencent.bk.bkmonitor.rum.window.SessionWindowFunctions;
import com.tencent.bk.bkmonitor.rum.window.ViewWindowFunctions;
import java.time.Duration;
import org.apache.flink.api.common.eventtime.WatermarkStrategy;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.typeinfo.TypeInformation;
import org.apache.flink.connector.base.DeliveryGuarantee;
import org.apache.flink.connector.kafka.sink.KafkaRecordSerializationSchema;
import org.apache.flink.connector.kafka.sink.KafkaSink;
import org.apache.flink.connector.kafka.sink.KafkaSinkBuilder;
import org.apache.flink.connector.kafka.source.KafkaSource;
import org.apache.flink.connector.kafka.source.KafkaSourceBuilder;
import org.apache.flink.connector.kafka.source.enumerator.initializer.OffsetsInitializer;
import org.apache.flink.metrics.Counter;
import org.apache.flink.metrics.MetricGroup;
import org.apache.flink.streaming.api.datastream.DataStream;
import org.apache.flink.streaming.api.datastream.SingleOutputStreamOperator;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.functions.ProcessFunction;
import org.apache.flink.util.Collector;
import org.apache.flink.util.OutputTag;
import org.apache.kafka.clients.consumer.OffsetResetStrategy;
import org.apache.kafka.clients.producer.ProducerConfig;

/**
 * RUM 作业拓扑装配层。
 *
 * <p>单一 KafkaSource + Watermark 分流为 3 条独立窗口分支：
 *
 * <pre>
 *   Kafka(rum-events) + IdleProgressWatermarks
 *     ├─ [1] Session 会话窗口分支
 *     │      过滤缺 sessionId/时间 -> 缺身份事件侧输出审计
 *     │      -> keyBy(biz, app, sessionId)
 *     │      -> BoundedEventTimeSessionWindows(15m 空闲 / 4h 上限 / 1m 快照) -> ES / stdout
 *     │
 *     ├─ [2] View 会话窗口分支
 *     │      过滤缺 view.id/时间
 *     │      -> keyBy(biz, app, viewId)
 *     │      -> BoundedEventTimeSessionWindows(15m 空闲 / 4h 上限 / 1m 快照) -> ES / stdout
 *     │
 *     └─ [3] 指标 1 分钟滚动窗口分支（DataStream）
 *            资源和错误按分钟去重，页面开始事件直接分流
 *            -> TumblingEventTimeWindows(1m) 多指标域增量聚合（API 请求 / 静态资源 / JS 异常 / PV / 分钟 UV / 页面体验 / 访问结果）-> VictoriaMetrics / stdout
 * </pre>
 */
public final class RumJobTopology {
  private static final Duration SESSION_GAP = Duration.ofMinutes(15);
  private static final Duration SNAPSHOT_INTERVAL = Duration.ofMinutes(1);
  static final OutputTag<RumEvent> MISSING_IDENTITY_EVENTS =
      new OutputTag<>("missing-identity-events", TypeInformation.of(RumEvent.class));

  private RumJobTopology() {}

  /**
   * 装配完整作业 DAG。该方法只向 {@link StreamExecutionEnvironment} 注册算子，不执行或提交作业，因此可在单测中直接检查执行计划。
   */
  public static void build(StreamExecutionEnvironment env, RumJobConfig config) {
    DataStream<RumEvent> events = buildSourceStream(env, config);

    attachSessionWindowBranch(events, config);
    attachViewWindowBranch(events, config);
    attachMetricsBranch(env, events, config);
  }

  // ---- 0. 公共数据源与 Watermark ----

  private static DataStream<RumEvent> buildSourceStream(
      StreamExecutionEnvironment env, RumJobConfig config) {
    KafkaSource<RumEvent> source = createSource(config.kafka());
    WatermarkStrategy<RumEvent> watermarkStrategy = createWatermarkStrategy(config.watermark());
    return env.fromSource(source, watermarkStrategy, "rum-events-source")
        .name("rum-events-source")
        .uid("rum-events-source");
  }

  private static KafkaSource<RumEvent> createSource(RumJobConfig.KafkaConfig config) {
    // 默认采用攒批 fetch，降低高 QPS 下的小请求和 broker CPU 开销；所有值已由 RumJobConfig 校验。
    KafkaSourceBuilder<RumEvent> builder =
        KafkaSource.<RumEvent>builder()
            .setBootstrapServers(config.bootstrapServers())
            .setTopics(config.topic())
            .setGroupId(config.groupId())
            .setProperty("client.id.prefix", "rum-session-precompute-")
            .setProperty("fetch.min.bytes", Long.toString(config.fetchMinBytes()))
            .setProperty("fetch.max.wait.ms", Long.toString(config.fetchMaxWaitMs()))
            .setProperty(
                "max.partition.fetch.bytes", Long.toString(config.maxPartitionFetchBytes()))
            .setProperty("max.poll.records", Integer.toString(config.maxPollRecords()))
            .setProperty("receive.buffer.bytes", Integer.toString(config.receiveBufferBytes()))
            .setProperty("connections.max.idle.ms", Long.toString(config.connectionsMaxIdleMs()))
            .setProperty(
                "partition.discovery.interval.ms",
                Long.toString(config.partitionDiscoveryIntervalMs()))
            .setStartingOffsets(startingOffsets(config.startupMode()))
            .setDeserializer(new RumEventDeserializationSchema());
    config.auth().toClientProperties().forEach(builder::setProperty);
    return builder.build();
  }

  private static WatermarkStrategy<RumEvent> createWatermarkStrategy(
      RumJobConfig.WatermarkConfig config) {
    return createWatermarkStrategy(config.outOfOrdernessSeconds(), config.idleMinutes());
  }

  private static WatermarkStrategy<RumEvent> createWatermarkStrategy(
      long outOfOrdernessSeconds, long idleMinutes) {
    // 有数据时按事件时间减乱序滞后。分区安静后，空分区标记 idle；已有数据的分区改按处理时间推进，
    // 否则没有后续记录时水位停住，事件时间窗口无法关闭。
    return IdleProgressWatermarks.<RumEvent>strategy(
            Duration.ofSeconds(outOfOrdernessSeconds), Duration.ofMinutes(idleMinutes))
        // 事件时间在链路内为微秒；Flink watermark 域固定为毫秒，此处降精度对齐。
        .withTimestampAssigner((event, recordTimestamp) -> event.getEventTime() / TimeUtils.US_TO_MS);
  }

  /** Kafka 启动位点:latest / earliest / committed 三选一,缺省 latest。 */
  private static OffsetsInitializer startingOffsets(RumJobConfig.StartupMode startupMode) {
    if (startupMode == RumJobConfig.StartupMode.EARLIEST) {
      return OffsetsInitializer.earliest();
    }
    if (startupMode == RumJobConfig.StartupMode.COMMITTED) {
      return OffsetsInitializer.committedOffsets(OffsetResetStrategy.EARLIEST);
    }
    return OffsetsInitializer.latest();
  }

  // ---- 1. Session 会话窗口分支（15m 空闲 / 4h 上限 / 1m 快照 -> ES + 缺身份审计侧输出）----

  private static void attachSessionWindowBranch(DataStream<RumEvent> events, RumJobConfig config) {
    SingleOutputStreamOperator<RumEvent> sessionEvents =
        events
            .filter(RumEvent::hasSessionAndTime)
            .name("session-filter-malformed")
            .uid("session-filter-malformed")
            .process(new SessionIdentityFilter())
            .name("session-audit-missing-identity")
            .uid("session-audit-missing-identity");
    writeMissingIdentityAuditSink(config, sessionEvents.getSideOutput(MISSING_IDENTITY_EVENTS));

    int maxStringChars = config.maxStringChars();
    SingleOutputStreamOperator<SessionDocument> sessions =
        sessionEvents
            .map(event -> SessionInput.from(event, maxStringChars))
            .name("session-project-input")
            .uid("session-project-input")
            .keyBy(
                input ->
                    RumEntityKey.of(
                        input.getBkBizId(), input.getAppName(), input.sessionIdForKey()))
            .window(sessionWindows(config))
            .allowedLateness(config.window().allowedLateness())
            .trigger(SessionSnapshotTrigger.of(SNAPSHOT_INTERVAL))
            .aggregate(
                new SessionWindowFunctions.SessionAggregateFunction(maxStringChars),
                new SessionWindowFunctions.SessionWindowFunction(emittedStateTtl(config)))
            .name(windowOperatorName("session-window", config))
            .uid("session-window");
    writeSessionSink(config, sessions);
  }

  private static void writeSessionSink(
      RumJobConfig config, SingleOutputStreamOperator<SessionDocument> sessions) {
    if (config.sinkMode() == RumJobConfig.SinkMode.ELASTICSEARCH) {
      sessions
          .sinkTo(ElasticsearchSinkFactory.forSession(config.rawParameters()))
          .name("session-precalculate-es-sink")
          .uid("session-precalculate-es-sink");
      return;
    }
    sessions.print("session-precalculate").uid("session-precalculate-stdout-sink");
  }

  private static void writeMissingIdentityAuditSink(RumJobConfig config, DataStream<RumEvent> audit) {
    if (config.lateSinkMode() == RumJobConfig.LateSinkMode.KAFKA) {
      KafkaSinkBuilder<RumEvent> builder =
          KafkaSink.<RumEvent>builder()
              .setBootstrapServers(config.lateKafkaBootstrapServers())
              .setRecordSerializer(
                  KafkaRecordSerializationSchema.<RumEvent>builder()
                      .setTopic(config.lateKafkaTopic())
                      .setValueSerializationSchema(new RumEventSerializationSchema())
                      .build())
              .setDeliveryGuarantee(DeliveryGuarantee.AT_LEAST_ONCE)
              // kafka-clients 3.x 默认开启 enable.idempotence，但 AT_LEAST_ONCE 审计 Sink 不需要幂等事务，
              // 关闭它可兼容开启旧消息格式（log.message.format.version < 0.11.0）或未授予 IDEMPOTENT_WRITE 权限的 Kafka 0.11 集群。
              .setProperty(ProducerConfig.ENABLE_IDEMPOTENCE_CONFIG, "false");
      config.lateKafkaAuth().toClientProperties().forEach(builder::setProperty);
      audit
          .sinkTo(builder.build())
          .name("session-audit-kafka-sink")
          .uid("session-audit-kafka-sink");
      return;
    }
    if (config.lateSinkMode() == RumJobConfig.LateSinkMode.STDOUT) {
      audit.print("late-rum-events").uid("session-audit-stdout-sink");
    }
    // NONE 模式故意不注册 sink。
  }

  // ---- 2. View 会话窗口分支（15m 空闲 / 4h 上限 / 1m 快照 -> ES）----

  private static void attachViewWindowBranch(DataStream<RumEvent> events, RumJobConfig config) {
    int maxStringChars = config.maxStringChars();
    SingleOutputStreamOperator<ViewDocument> views =
        events
            .filter(WindowInputFilters::hasViewIdAndTime)
            .name("view-filter-events")
            .uid("view-filter-events")
            .map(event -> ViewInput.from(event, maxStringChars))
            .name("view-project-input")
            .uid("view-project-input")
            .keyBy(
                input ->
                    RumEntityKey.of(input.getBkBizId(), input.getAppName(), input.getViewId()))
            .window(sessionWindows(config))
            .allowedLateness(config.window().allowedLateness())
            .trigger(SessionSnapshotTrigger.of(SNAPSHOT_INTERVAL))
            .aggregate(
                new ViewWindowFunctions.ViewAggregateFunction(maxStringChars),
                new ViewWindowFunctions.ViewWindowFunction(emittedStateTtl(config)))
            .name(windowOperatorName("view-window", config))
            .uid("view-window");
    writeViewSink(config, views);
  }

  private static void writeViewSink(
      RumJobConfig config, SingleOutputStreamOperator<ViewDocument> views) {
    if (config.sinkMode() == RumJobConfig.SinkMode.ELASTICSEARCH) {
      views
          .sinkTo(ElasticsearchSinkFactory.forView(config.rawParameters()))
          .name("view-precalculate-es-sink")
          .uid("view-precalculate-es-sink");
      return;
    }
    views.print("view-precalculate").uid("view-precalculate-stdout-sink");
  }

  // ---- 3. 指标 1 分钟滚动窗口分支（DataStream 1m 滚动窗口 -> VictoriaMetrics）----

  private static void attachMetricsBranch(
      StreamExecutionEnvironment env, DataStream<RumEvent> events, RumJobConfig config) {
    DataStream<RumEvent> metricsInput = events;
    Long metricsOutOfOrderness = config.watermark().metricsOutOfOrdernessSeconds();
    if (metricsOutOfOrderness != null) {
      metricsInput =
          events
              .assignTimestampsAndWatermarks(
                  createWatermarkStrategy(metricsOutOfOrderness, config.watermark().idleMinutes()))
              .name("metrics-watermark(" + metricsOutOfOrderness + "s-ooo)")
              .uid("metrics-watermark");
    }
    DataStream<MetricSample> metrics =
        MetricsPipeline.build(
            env,
            metricsInput,
            config.maxStringChars(),
            SESSION_GAP,
            config.window().maxDuration(),
            config.window().allowedLateness(),
            config.metricsLocalBatchEnabled());
    writeMetricsSink(config, metrics);
  }

  private static void writeMetricsSink(RumJobConfig config, DataStream<MetricSample> metrics) {
    if (config.sinkMode() == RumJobConfig.SinkMode.ELASTICSEARCH) {
      metrics
          .sinkTo(new VictoriaMetricsSink(config.victoriaMetrics()))
          .name("metrics-remote-write-sink")
          .uid("metrics-remote-write-sink");
      return;
    }
    metrics.print("metrics").uid("metrics-stdout-sink");
  }

  // ---- Session / View 共享窗口工具与入口过滤器 ----

  static String windowOperatorName(String prefix, RumJobConfig config) {
    return prefix
        + "("
        + SESSION_GAP.toMinutes()
        + "m-idle,"
        + config.window().maxDurationHours()
        + "h-max,"
        + config.window().allowedLatenessHours()
        + "h-late)";
  }

  private static BoundedEventTimeSessionWindows sessionWindows(RumJobConfig config) {
    return BoundedEventTimeSessionWindows.of(SESSION_GAP, config.window().maxDuration());
  }

  private static Duration viewRetention(RumJobConfig config) {
    return config.window().maxDuration().plus(SESSION_GAP).plus(config.window().allowedLateness());
  }

  /** 发射计数状态的兜底 TTL，覆盖窗口最长存活期（maxDuration + gap + allowedLateness）及 1h 缓冲。 */
  private static Duration emittedStateTtl(RumJobConfig config) {
    return viewRetention(config).plusHours(1);
  }

  private static final class SessionIdentityFilter extends ProcessFunction<RumEvent, RumEvent> {
    private static final long serialVersionUID = 1L;
    private transient Counter validIdentityCounter;
    private transient Counter missingIdentityCounter;

    @Override
    public void open(OpenContext openContext) {
      MetricGroup group = getRuntimeContext().getMetricGroup().addGroup("session");
      this.validIdentityCounter = group.counter("valid_identity_events");
      this.missingIdentityCounter = group.counter("missing_identity_events");
    }

    @Override
    public void processElement(RumEvent event, Context context, Collector<RumEvent> out) {
      if (!WindowInputFilters.hasFullEventIdentity(event)) {
        if (missingIdentityCounter != null) {
          missingIdentityCounter.inc();
        }
        context.output(MISSING_IDENTITY_EVENTS, event);
        return;
      }
      if (validIdentityCounter != null) {
        validIdentityCounter.inc();
      }
      out.collect(event);
    }
  }

  /** 窗口入口过滤器：view.id 存在，或 Session 事件身份完整。 */
  static final class WindowInputFilters {
    private WindowInputFilters() {}

    /** 事件身份（bkBizId + appName + traceId + spanId）全部存在。缺任一字段的 Session 事件进入审计侧输出。 */
    static boolean hasFullEventIdentity(RumEvent event) {
      return RumEventIdentity.hasFullIdentity(event);
    }

    /** 判定是否为带有效事件时间和 view.id 的 span。 */
    static boolean hasViewIdAndTime(RumEvent event) {
      return event != null && event.getEventTime() > 0L && hasViewId(event);
    }

    /** 判定是否为带 view.id 的 span。 */
    static boolean hasViewId(RumEvent event) {
      return event != null && !event.viewId().isEmpty();
    }
  }
}
