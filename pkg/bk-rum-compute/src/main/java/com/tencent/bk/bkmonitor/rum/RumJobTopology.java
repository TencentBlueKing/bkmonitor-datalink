// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum;

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.SessionEvent;
import com.tencent.bk.bkmonitor.rum.model.ViewEventDocument;
import com.tencent.bk.bkmonitor.rum.process.dedup.RumEventDedupFunction;
import com.tencent.bk.bkmonitor.rum.process.window.RumWindowProcessFunction;
import org.apache.flink.streaming.api.functions.ProcessFunction;
import org.apache.flink.util.Collector;
import com.tencent.bk.bkmonitor.rum.serde.RumEventDeserializationSchema;
import com.tencent.bk.bkmonitor.rum.serde.RumEventSerializationSchema;
import com.tencent.bk.bkmonitor.rum.sink.PrecalculateElasticsearchSink;
import com.tencent.bk.bkmonitor.rum.utils.RumEntityKey;
import com.tencent.bk.bkmonitor.rum.utils.RumEventIdentity;
import com.tencent.bk.bkmonitor.rum.utils.TimeUtils;
import java.time.Duration;
import java.util.Map;
import org.apache.flink.api.common.eventtime.WatermarkStrategy;
import org.apache.flink.connector.base.DeliveryGuarantee;
import org.apache.flink.connector.kafka.sink.KafkaRecordSerializationSchema;
import org.apache.flink.connector.kafka.sink.KafkaSink;
import org.apache.flink.connector.kafka.sink.KafkaSinkBuilder;
import org.apache.flink.connector.kafka.source.KafkaSource;
import org.apache.flink.connector.kafka.source.KafkaSourceBuilder;
import org.apache.flink.connector.kafka.source.enumerator.initializer.OffsetsInitializer;
import org.apache.flink.streaming.api.datastream.DataStream;
import org.apache.flink.streaming.api.datastream.SingleOutputStreamOperator;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.windowing.assigners.ProcessingTimeSessionWindows;
import org.apache.flink.streaming.api.windowing.triggers.ContinuousProcessingTimeTrigger;
import org.apache.kafka.clients.consumer.OffsetResetStrategy;
import org.apache.kafka.clients.producer.ProducerConfig;

/**
 * RUM 作业拓扑装配层。
 *
 * <p>两条分支共用同一架构：
 *
 * <pre>
 *   Kafka -> watermark -> 过滤非法 / 缺身份事件 -> dedup(事件身份 TTL)
 *          -> keyBy(会话 / 视图 ID)
 *          -> processing-time Session Window（15 分钟空闲关闭，每分钟快照）
 * </pre>
 */
public final class RumJobTopology {
  private static final Duration SESSION_GAP = Duration.ofMinutes(15);
  private static final Duration SNAPSHOT_INTERVAL = Duration.ofMinutes(1);

  private RumJobTopology() {}

  /**
   * 装配完整作业 DAG。该方法只向 {@link StreamExecutionEnvironment} 注册算子，不执行或提交作业，因此可在单测中直接检查执行计划。
   */
  public static void build(StreamExecutionEnvironment env, RumJobConfig config) {
    KafkaSource<RumEvent> source = createSource(config.kafka());
    WatermarkStrategy<RumEvent> watermarkStrategy = createWatermarkStrategy(config.watermark());
    DataStream<RumEvent> events =
        env.fromSource(source, watermarkStrategy, "rum-events-source")
            .name("rum-events-source")
            .uid("rum-events-source");

    SingleOutputStreamOperator<RumEvent> sessionEvents = events
        .filter(RumEvent::hasSessionAndTime)
        .name("drop-malformed-events")
        .uid("drop-malformed-events")
        .process(new SessionIdentityFilter())
        .name("drop-missing-identity")
        .uid("drop-missing-identity");
    writeDedupAuditSink(config, sessionEvents.getSideOutput(RumEventDedupFunction.AUDIT_EVENTS));
    SingleOutputStreamOperator<SessionEvent> sessions = buildSessionStream(sessionEvents, config);
    writeSessionSink(config, sessions);

    SingleOutputStreamOperator<ViewEventDocument> views = buildViewStream(events, config);
    writeViewSink(config, views);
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
            .setProperty("max.partition.fetch.bytes", Long.toString(config.maxPartitionFetchBytes()))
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
    // idleness 防止无数据的 Kafka partition 长期卡住全局 watermark。
    return WatermarkStrategy.<RumEvent>forBoundedOutOfOrderness(
            Duration.ofSeconds(config.outOfOrdernessSeconds()))
        // 事件时间在链路内为微秒；Flink watermark 域固定为毫秒，此处降精度对齐。
        .withTimestampAssigner((event, recordTimestamp) -> event.getEventTime() / TimeUtils.US_TO_MS)
        .withIdleness(Duration.ofMinutes(config.idleMinutes()));
  }

  private static SingleOutputStreamOperator<SessionEvent> buildSessionStream(
      DataStream<RumEvent> events, RumJobConfig config) {
    return events
        .keyBy(RumEventIdentity::of)
        .process(new RumEventDedupFunction(config.dedupTtlMs()))
        .name("session-dedup")
        .uid("session-dedup")
        .keyBy(event -> RumEntityKey.of(event.getSpan(), sessionIdOf(event)))
        .window(ProcessingTimeSessionWindows.withGap(SESSION_GAP))
        .trigger(ContinuousProcessingTimeTrigger.of(SNAPSHOT_INTERVAL))
        .aggregate(
            new RumWindowProcessFunction.SessionAggregateFunction(config.maxStringChars()),
            new RumWindowProcessFunction.SessionWindowFunction())
        .name("session-precompute")
        .uid("session-session-window");
  }

  private static SingleOutputStreamOperator<ViewEventDocument> buildViewStream(
      DataStream<RumEvent> events, RumJobConfig config) {
    return events
        .filter(RumEventDedupTopologyFilters::hasViewIdAndTime)
        .name("filter-view-events")
        .uid("filter-view-events")
        .filter(RumEventDedupTopologyFilters::hasFullEventIdentity)
        .name("drop-missing-view-identity")
        .uid("drop-missing-view-identity")
        .keyBy(RumEventIdentity::of)
        .process(new RumEventDedupFunction(config.dedupTtlMs()))
        .name("view-dedup")
        .uid("view-dedup")
        .keyBy(event -> RumEntityKey.of(event.getSpan(), viewIdOf(event)))
        .window(ProcessingTimeSessionWindows.withGap(SESSION_GAP))
        .trigger(ContinuousProcessingTimeTrigger.of(SNAPSHOT_INTERVAL))
        .aggregate(
            new RumWindowProcessFunction.ViewAggregateFunction(config.maxStringChars()),
            new RumWindowProcessFunction.ViewWindowFunction())
        .name("view-precompute")
        .uid("view-session-window");
  }

  /** 提取归一化后的 sessionId；调用前须通过 {@link RumEvent#hasSessionAndTime} 过滤。 */
  private static String sessionIdOf(RumEvent event) {
    String sessionId = event.getSessionId();
    return sessionId == null ? "" : sessionId.trim();
  }

  /** 提取归一化后的 view.id；调用前须通过 {@link RumEventDedupTopologyFilters#hasViewIdAndTime} 过滤。 */
  private static String viewIdOf(RumEvent event) {
    Object viewId = event.getSpan().getAttributes().get("view.id");
    return viewId == null ? "" : viewId.toString().trim();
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

  private static void writeSessionSink(
      RumJobConfig config, SingleOutputStreamOperator<SessionEvent> sessions) {
    if (config.sinkMode() == RumJobConfig.SinkMode.ELASTICSEARCH) {
      sessions
          .sinkTo(PrecalculateElasticsearchSink.forSession(config.rawParameters()))
          .name("session-precalculate-es-sink")
          .uid("session-precalculate-es-sink");
      return;
    }
    sessions.print("session-precalculate").uid("session-precalculate-stdout-sink");
  }

  private static void writeDedupAuditSink(
      RumJobConfig config, DataStream<RumEvent> audit) {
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
      audit.sinkTo(builder.build()).name("late-events-kafka-sink").uid("late-events-kafka-sink");
      return;
    }
    if (config.lateSinkMode() == RumJobConfig.LateSinkMode.STDOUT) {
      audit.print("late-rum-events").uid("late-events-stdout-sink");
    }
    // NONE 模式故意不注册 sink。
  }

  private static void writeViewSink(
      RumJobConfig config, SingleOutputStreamOperator<ViewEventDocument> views) {
    if (config.sinkMode() == RumJobConfig.SinkMode.ELASTICSEARCH) {
      views
          .sinkTo(PrecalculateElasticsearchSink.forView(config.rawParameters()))
          .name("view-precalculate-es-sink")
          .uid("view-precalculate-es-sink");
      return;
    }
    views.print("view-precalculate").uid("view-precalculate-stdout-sink");
  }

  private static final class SessionIdentityFilter extends ProcessFunction<RumEvent, RumEvent> {
    private static final long serialVersionUID = 1L;

    @Override
    public void processElement(RumEvent event, Context context, Collector<RumEvent> out) {
      if (!RumEventDedupTopologyFilters.hasFullEventIdentity(event)) {
        context.output(RumEventDedupFunction.AUDIT_EVENTS, event);
        return;
      }
      out.collect(event);
    }
  }

  /** dedup 入口需要的几条简单过滤器：view.id 存在 / 事件身份完整。 */
  static final class RumEventDedupTopologyFilters {
    private RumEventDedupTopologyFilters() {}

    /** 事件身份（bkBizId + appName + traceId + spanId）全部存在，能进入前置 dedup。 */
    static boolean hasFullEventIdentity(RumEvent event) {
      return RumEventIdentity.of(event) != null;
    }

    /** 判定是否为带有效事件时间和 view.id 的 span。 */
    static boolean hasViewIdAndTime(RumEvent event) {
      return event != null && event.getEventTime() > 0L && hasViewId(event);
    }

    /** 判定是否为带 view.id 的 span。 */
    static boolean hasViewId(RumEvent event) {
      if (event == null || event.getSpan() == null) {
        return false;
      }
      Map<String, Object> attrs = event.getSpan().getAttributes();
      if (attrs == null) {
        return false;
      }
      Object viewId = attrs.get("view.id");
      return viewId != null && !viewId.toString().trim().isEmpty();
    }
  }
}
