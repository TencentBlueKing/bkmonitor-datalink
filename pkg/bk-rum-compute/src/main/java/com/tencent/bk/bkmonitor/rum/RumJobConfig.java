// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum;

import com.tencent.bk.bkmonitor.rum.utils.TimeUtils;
import java.util.Locale;
import javax.annotation.Nullable;
import org.apache.flink.util.ParameterTool;

/**
 * 经过归一化和校验的 RUM 作业运行配置。
 *
 * <p>{@link ParameterTool} 只在边界处解析一次，业务拓扑不再散落默认值或字符串 key。ES 适配器仍可通过
 * {@link #rawParameters()} 读取自身的 {@code sink.es.*} 配置。
 */
public final class RumJobConfig {
  /** Flink UI 作业名保留应用前缀；Kafka consumer group 保持原默认值。 */
  public static final String DEFAULT_JOB_NAME = "bk-monitor-datalink-rum-session-precompute";
  private static final String DEFAULT_KAFKA_GROUP_ID = "rum-session-precompute";

  /** KafkaSource 默认每 5 分钟发现一次新增 partition；在 builder 中显式传递，避免依赖隐式默认值。 */
  private static final long DEFAULT_PARTITION_DISCOVERY_INTERVAL_MS = 300_000L;

  /** Kafka Source 初始 offset 策略；用 enum 防止拓扑层继续比较原始字符串。 */
  public enum StartupMode {
    LATEST,
    EARLIEST,
    COMMITTED
  }

  /** Session/View 主输出目标。 */
  public enum SinkMode {
    ELASTICSEARCH,
    STDOUT
  }

  /** 迟到事件可独立选择 Kafka、丢弃或调试输出。 */
  public enum LateSinkMode {
    KAFKA,
    NONE,
    STDOUT
  }

  /** 仅供 ES sink 等基础设施适配器读取自身的扩展参数，不应在拓扑中直接使用。 */
  private final ParameterTool rawParameters;
  private final String jobName;
  private final int parallelism;
  private final CheckpointConfig checkpoint;
  private final KafkaConfig kafka;
  private final WatermarkConfig watermark;
  private final int maxStringChars;
  private final SinkMode sinkMode;
  private final LateSinkMode lateSinkMode;
  private final String lateKafkaBootstrapServers;
  private final String lateKafkaTopic;
  private final ShutdownConfig shutdown;

  /** 前置去重状态的保留时间。 */
  private final long dedupTtlMs;

  private RumJobConfig(
      ParameterTool rawParameters,
      String jobName,
      int parallelism,
      CheckpointConfig checkpoint,
      KafkaConfig kafka,
      WatermarkConfig watermark,
      int maxStringChars,
      SinkMode sinkMode,
      LateSinkMode lateSinkMode,
      String lateKafkaBootstrapServers,
      String lateKafkaTopic,
      ShutdownConfig shutdown,
      long dedupTtlMs) {
    this.rawParameters = rawParameters;
    this.jobName = jobName;
    this.parallelism = parallelism;
    this.checkpoint = checkpoint;
    this.kafka = kafka;
    this.watermark = watermark;
    this.maxStringChars = maxStringChars;
    this.sinkMode = sinkMode;
    this.lateSinkMode = lateSinkMode;
    this.lateKafkaBootstrapServers = lateKafkaBootstrapServers;
    this.lateKafkaTopic = lateKafkaTopic;
    this.shutdown = shutdown;
    this.dedupTtlMs = dedupTtlMs;
  }

  /**
   * 把命令行参数转换为不可变配置。
   *
   * <p>所有必填项、枚举值和数值边界都在此处一次校验，避免作业已提交后才在某个算子中失败。
   */
  public static RumJobConfig from(ParameterTool parameters) {
    // Source 的 broker 和 topic 没有可安全推断的默认值，因此必须显式传入。
    String bootstrapServers = requireNonBlank(parameters, "kafka.bootstrap.servers");
    String topic = requireNonBlank(parameters, "kafka.topic");
    String groupId = nonBlank(parameters.get("kafka.group.id", DEFAULT_KAFKA_GROUP_ID), "kafka.group.id");

    // fetch 参数在这里转换为数值，可在创建 KafkaSource 前拒绝 0/负数。
    long fetchMinBytes = positiveInt(parameters, "kafka.fetch.min.bytes", 1_048_576);
    long fetchMaxWaitMs = positiveInt(parameters, "kafka.fetch.max.wait.ms", 500);
    long maxPartitionFetchBytes =
        positiveInt(parameters, "kafka.max.partition.fetch.bytes", 16_777_216);
    if (fetchMinBytes > maxPartitionFetchBytes) {
      throw new IllegalArgumentException(
          "kafka.fetch.min.bytes ("
              + fetchMinBytes
              + ") must not exceed kafka.max.partition.fetch.bytes ("
              + maxPartitionFetchBytes
              + ")");
    }
    KafkaConfig kafka =
        new KafkaConfig(
            bootstrapServers,
            topic,
            groupId,
            startupMode(parameters.get("kafka.startup.mode", "latest")),
            fetchMinBytes,
            fetchMaxWaitMs,
            maxPartitionFetchBytes,
            positiveInt(parameters, "kafka.max.poll.records", 5_000),
            positiveInt(parameters, "kafka.receive.buffer.bytes", 262_144),
            positiveLong(parameters, "kafka.connections.max.idle.ms", 540_000L),
            positiveLong(
                parameters,
                "kafka.partition.discovery.interval.ms",
                DEFAULT_PARTITION_DISCOVERY_INTERVAL_MS));

    // interval/timeout 必须为正；容忍次数和最小间隔允许显式设为 0。
    CheckpointConfig checkpoint =
        new CheckpointConfig(
            positiveLong(parameters, "checkpoint.interval.ms", TimeUtils.MINUTE_TO_MS),
            positiveLong(parameters, "checkpoint.timeout.ms", 600_000L),
            nonNegativeInt(parameters, "checkpoint.tolerable-failures", 3),
            nonNegativeLong(parameters, "checkpoint.min-pause.ms", 30_000L),
            parameters.has("checkpoint.storage.path")
                ? requireNonBlank(parameters, "checkpoint.storage.path")
                : null);

    int maxStringChars = positiveInt(parameters, "session.max.string.chars", 512);

    // 迟到流可以使用独立 Kafka 集群；未配置时回退到主 Source broker。
    LateSinkMode lateSinkMode = lateSinkMode(parameters.get("late.sink.type", "kafka"));
    String lateBootstrapServers =
        nonBlank(
            parameters.get("late.kafka.bootstrap.servers", bootstrapServers),
            "late.kafka.bootstrap.servers");
    String lateTopic =
        nonBlank(parameters.get("late.kafka.topic", "rum-events-late"), "late.kafka.topic");

    long dedupTtlMs = multiplyExact(
        "dedup.ttl.minutes", positiveLong(parameters, "dedup.ttl.minutes", 420L), TimeUtils.MINUTE_TO_MS);

    return new RumJobConfig(
        parameters,
        nonBlank(parameters.get("job.name", DEFAULT_JOB_NAME), "job.name"),
        positiveInt(parameters, "parallelism", 4),
        checkpoint,
        kafka,
        new WatermarkConfig(
            nonNegativeLong(parameters, "watermark.out-of-orderness.seconds", 120L),
            positiveLong(parameters, "watermark.idle.minutes", 1L)),
        maxStringChars,
        sinkMode(parameters.get("sink.type", "es")),
        lateSinkMode,
        lateBootstrapServers,
        lateTopic,
        new ShutdownConfig(
            positiveLong(parameters, "shutdown.timeout.seconds", 30L),
            trimToNull(parameters.get("shutdown.savepoint.path", null))),
        dedupTtlMs);
  }

  /** 严格解析启动模式，拼写错误不再静默退化为 latest。 */
  private static StartupMode startupMode(String raw) {
    String normalized = normalized(raw);
    if ("latest".equals(normalized)) {
      return StartupMode.LATEST;
    }
    if ("earliest".equals(normalized)) {
      return StartupMode.EARLIEST;
    }
    if ("committed".equals(normalized)) {
      return StartupMode.COMMITTED;
    }
    throw new IllegalArgumentException(
        "kafka.startup.mode must be one of latest, earliest, committed: " + raw);
  }

  /** 主 sink 只接受文档中公开的值，防止配置错误意外切到 stdout。 */
  private static SinkMode sinkMode(String raw) {
    String normalized = normalized(raw);
    if ("es".equals(normalized) || "elasticsearch".equals(normalized)) {
      return SinkMode.ELASTICSEARCH;
    }
    if ("stdout".equals(normalized)) {
      return SinkMode.STDOUT;
    }
    throw new IllegalArgumentException("sink.type must be one of es, elasticsearch, stdout: " + raw);
  }

  private static LateSinkMode lateSinkMode(String raw) {
    String normalized = normalized(raw);
    if ("kafka".equals(normalized)) {
      return LateSinkMode.KAFKA;
    }
    if ("none".equals(normalized)) {
      return LateSinkMode.NONE;
    }
    if ("stdout".equals(normalized)) {
      return LateSinkMode.STDOUT;
    }
    throw new IllegalArgumentException("late.sink.type must be one of kafka, none, stdout: " + raw);
  }

  private static String normalized(@Nullable String value) {
    return value == null ? "" : value.trim().toLowerCase(Locale.ROOT);
  }

  static String requireNonBlank(ParameterTool parameters, String key) {
    return nonBlank(parameters.get(key), key);
  }

  private static String nonBlank(String value, String key) {
    if (value == null || value.trim().isEmpty() || "__NO_VALUE_KEY".equals(value)) {
      throw new IllegalArgumentException("Missing or blank program argument --" + key + " <value>");
    }
    return value.trim();
  }

  @Nullable
  private static String trimToNull(@Nullable String value) {
    if (value == null || value.trim().isEmpty() || "__NO_VALUE_KEY".equals(value)) {
      return null;
    }
    return value.trim();
  }

  private static int positiveInt(ParameterTool parameters, String key, int defaultValue) {
    int value = parameters.getInt(key, defaultValue);
    if (value <= 0) {
      throw new IllegalArgumentException(key + " must be positive: " + value);
    }
    return value;
  }

  private static int nonNegativeInt(ParameterTool parameters, String key, int defaultValue) {
    int value = parameters.getInt(key, defaultValue);
    if (value < 0) {
      throw new IllegalArgumentException(key + " must not be negative: " + value);
    }
    return value;
  }

  private static long positiveLong(ParameterTool parameters, String key, long defaultValue) {
    long value = parameters.getLong(key, defaultValue);
    if (value <= 0L) {
      throw new IllegalArgumentException(key + " must be positive: " + value);
    }
    return value;
  }

  private static long nonNegativeLong(ParameterTool parameters, String key, long defaultValue) {
    long value = parameters.getLong(key, defaultValue);
    if (value < 0L) {
      throw new IllegalArgumentException(key + " must not be negative: " + value);
    }
    return value;
  }

  /** 使用精确乘法转毫秒，避免极端参数溢出后变成负 timer。 */
  private static long multiplyExact(String key, long value, long multiplier) {
    try {
      return Math.multiplyExact(value, multiplier);
    } catch (ArithmeticException e) {
      throw new IllegalArgumentException(key + " is too large: " + value, e);
    }
  }

  public ParameterTool rawParameters() {
    return rawParameters;
  }

  public String jobName() {
    return jobName;
  }

  public int parallelism() {
    return parallelism;
  }

  public CheckpointConfig checkpoint() {
    return checkpoint;
  }

  public KafkaConfig kafka() {
    return kafka;
  }

  public WatermarkConfig watermark() {
    return watermark;
  }

  public int maxStringChars() {
    return maxStringChars;
  }

  public SinkMode sinkMode() {
    return sinkMode;
  }

  public LateSinkMode lateSinkMode() {
    return lateSinkMode;
  }

  public String lateKafkaBootstrapServers() {
    return lateKafkaBootstrapServers;
  }

  public String lateKafkaTopic() {
    return lateKafkaTopic;
  }

  public ShutdownConfig shutdown() {
    return shutdown;
  }

  /** 前置 dedup 的事件身份状态 TTL（ms）。 */
  public long dedupTtlMs() {
    return dedupTtlMs;
  }

  /** 已校验的 checkpoint 调度参数。 */
  public static final class CheckpointConfig {
    private final long intervalMs;
    private final long timeoutMs;
    private final int tolerableFailures;
    private final long minPauseMs;
    @Nullable private final String storagePath;

    private CheckpointConfig(
        long intervalMs,
        long timeoutMs,
        int tolerableFailures,
        long minPauseMs,
        @Nullable String storagePath) {
      this.intervalMs = intervalMs;
      this.timeoutMs = timeoutMs;
      this.tolerableFailures = tolerableFailures;
      this.minPauseMs = minPauseMs;
      this.storagePath = storagePath;
    }

    public long intervalMs() {
      return intervalMs;
    }

    public long timeoutMs() {
      return timeoutMs;
    }

    public int tolerableFailures() {
      return tolerableFailures;
    }

    public long minPauseMs() {
      return minPauseMs;
    }

    /** 可选的 Checkpoint 目录 URI；为 {@code null} 时沿用 Flink 集群配置。 */
    @Nullable
    public String storagePath() {
      return storagePath;
    }
  }

  /** Kafka Source 连接、位点和攒批配置。 */
  public static final class KafkaConfig {
    private final String bootstrapServers;
    private final String topic;
    private final String groupId;
    private final StartupMode startupMode;
    private final long fetchMinBytes;
    private final long fetchMaxWaitMs;
    private final long maxPartitionFetchBytes;
    private final int maxPollRecords;
    private final int receiveBufferBytes;
    private final long connectionsMaxIdleMs;
    private final long partitionDiscoveryIntervalMs;

    private KafkaConfig(
        String bootstrapServers,
        String topic,
        String groupId,
        StartupMode startupMode,
        long fetchMinBytes,
        long fetchMaxWaitMs,
        long maxPartitionFetchBytes,
        int maxPollRecords,
        int receiveBufferBytes,
        long connectionsMaxIdleMs,
        long partitionDiscoveryIntervalMs) {
      this.bootstrapServers = bootstrapServers;
      this.topic = topic;
      this.groupId = groupId;
      this.startupMode = startupMode;
      this.fetchMinBytes = fetchMinBytes;
      this.fetchMaxWaitMs = fetchMaxWaitMs;
      this.maxPartitionFetchBytes = maxPartitionFetchBytes;
      this.maxPollRecords = maxPollRecords;
      this.receiveBufferBytes = receiveBufferBytes;
      this.connectionsMaxIdleMs = connectionsMaxIdleMs;
      this.partitionDiscoveryIntervalMs = partitionDiscoveryIntervalMs;
    }

    public String bootstrapServers() {
      return bootstrapServers;
    }

    public String topic() {
      return topic;
    }

    public String groupId() {
      return groupId;
    }

    public StartupMode startupMode() {
      return startupMode;
    }

    public long fetchMinBytes() {
      return fetchMinBytes;
    }

    public long fetchMaxWaitMs() {
      return fetchMaxWaitMs;
    }

    public long maxPartitionFetchBytes() {
      return maxPartitionFetchBytes;
    }

    public int maxPollRecords() {
      return maxPollRecords;
    }

    public int receiveBufferBytes() {
      return receiveBufferBytes;
    }

    public long connectionsMaxIdleMs() {
      return connectionsMaxIdleMs;
    }

    public long partitionDiscoveryIntervalMs() {
      return partitionDiscoveryIntervalMs;
    }
  }

  /** 事件时间乱序界限与空闲 partition 检测配置。 */
  public static final class WatermarkConfig {
    private final long outOfOrdernessSeconds;
    private final long idleMinutes;

    private WatermarkConfig(long outOfOrdernessSeconds, long idleMinutes) {
      this.outOfOrdernessSeconds = outOfOrdernessSeconds;
      this.idleMinutes = idleMinutes;
    }

    public long outOfOrdernessSeconds() {
      return outOfOrdernessSeconds;
    }

    public long idleMinutes() {
      return idleMinutes;
    }
  }

  /** 附着式客户端的优雅停机超时和可选 savepoint 路径。 */
  public static final class ShutdownConfig {
    private final long timeoutSeconds;
    @Nullable
    private final String savepointPath;

    private ShutdownConfig(long timeoutSeconds, @Nullable String savepointPath) {
      this.timeoutSeconds = timeoutSeconds;
      this.savepointPath = savepointPath;
    }

    public long timeoutSeconds() {
      return timeoutSeconds;
    }

    @Nullable
    public String savepointPath() {
      return savepointPath;
    }
  }
}
