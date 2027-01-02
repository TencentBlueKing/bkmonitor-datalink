// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum;

import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.net.URI;
import java.time.Duration;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Locale;
import java.util.Map;
import java.util.TreeMap;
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
  private static final String DEFAULT_VM_URL = "http://localhost:4318/prometheus/write";
  private static final int DEFAULT_VM_BATCH_MAX_BYTES = 1_048_576;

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

  /** 身份缺失的审计事件可独立选择 Kafka、丢弃或调试输出。 */
  public enum LateSinkMode {
    KAFKA,
    NONE,
    STDOUT
  }

  /** 仅供 ES sink 等基础设施适配器读取自身的扩展参数，不应在拓扑中直接使用。 */
  private final ParameterTool rawParameters;
  private final String jobName;
  @Nullable private final Integer parallelism;
  private final CheckpointConfig checkpoint;
  private final KafkaConfig kafka;
  private final WatermarkConfig watermark;
  private final WindowConfig window;
  private final int maxStringChars;
  private final boolean metricsLocalBatchEnabled;
  private final SinkMode sinkMode;
  private final LateSinkMode lateSinkMode;
  private final String lateKafkaBootstrapServers;
  private final String lateKafkaTopic;
  private final KafkaAuthConfig lateKafkaAuth;
  private final VictoriaMetricsConfig victoriaMetrics;
  private final ShutdownConfig shutdown;

  private RumJobConfig(
      ParameterTool rawParameters,
      String jobName,
      @Nullable Integer parallelism,
      CheckpointConfig checkpoint,
      KafkaConfig kafka,
      WatermarkConfig watermark,
      WindowConfig window,
      int maxStringChars,
      boolean metricsLocalBatchEnabled,
      SinkMode sinkMode,
      LateSinkMode lateSinkMode,
      String lateKafkaBootstrapServers,
      String lateKafkaTopic,
      KafkaAuthConfig lateKafkaAuth,
      VictoriaMetricsConfig victoriaMetrics,
      ShutdownConfig shutdown) {
    this.rawParameters = rawParameters;
    this.jobName = jobName;
    this.parallelism = parallelism;
    this.checkpoint = checkpoint;
    this.kafka = kafka;
    this.watermark = watermark;
    this.window = window;
    this.maxStringChars = maxStringChars;
    this.metricsLocalBatchEnabled = metricsLocalBatchEnabled;
    this.sinkMode = sinkMode;
    this.lateSinkMode = lateSinkMode;
    this.lateKafkaBootstrapServers = lateKafkaBootstrapServers;
    this.lateKafkaTopic = lateKafkaTopic;
    this.lateKafkaAuth = lateKafkaAuth;
    this.victoriaMetrics = victoriaMetrics;
    this.shutdown = shutdown;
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
    KafkaAuthConfig kafkaAuth = parseKafkaAuth(parameters, "kafka.");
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
                DEFAULT_PARTITION_DISCOVERY_INTERVAL_MS),
            kafkaAuth);

    // interval/timeout 必须为正；容忍次数、最小间隔和对齐超时允许显式设为 0。
    CheckpointConfig checkpoint =
        new CheckpointConfig(
            positiveLong(parameters, "checkpoint.interval.ms", TimeUtils.MINUTE_TO_MS),
            positiveLong(parameters, "checkpoint.timeout.ms", 600_000L),
            nonNegativeInt(parameters, "checkpoint.tolerable-failures", 3),
            nonNegativeLong(parameters, "checkpoint.min-pause.ms", 30_000L),
            nonNegativeLong(parameters, "checkpoint.aligned-timeout.ms", 30_000L),
            parameters.has("checkpoint.storage.path")
                ? requireNonBlank(parameters, "checkpoint.storage.path")
                : null);

    int maxStringChars = positiveInt(parameters, "session.max.string.chars", 512);
    boolean metricsLocalBatchEnabled = parameters.getBoolean("metrics.local-batch.enabled", true);

    // 迟到流可以使用独立 Kafka 集群；未配置时回退到主 Source broker 与其认证配置。
    LateSinkMode lateSinkMode = lateSinkMode(parameters.get("late.sink.type", "kafka"));
    boolean hasExplicitLateBootstrap = parameters.has("late.kafka.bootstrap.servers");
    String lateBootstrapServers =
        nonBlank(
            parameters.get("late.kafka.bootstrap.servers", bootstrapServers),
            "late.kafka.bootstrap.servers");
    String lateTopic =
        nonBlank(parameters.get("late.kafka.topic", "rum-events-late"), "late.kafka.topic");
    KafkaAuthConfig lateKafkaAuth =
        hasAnyKafkaAuthParameter(parameters, "late.kafka.")
            ? parseKafkaAuth(parameters, "late.kafka.")
            : (hasExplicitLateBootstrap ? KafkaAuthConfig.none() : kafkaAuth);

    return new RumJobConfig(
        parameters,
        nonBlank(parameters.get("job.name", DEFAULT_JOB_NAME), "job.name"),
        parameters.has("parallelism") ? requirePositiveInt(parameters, "parallelism") : null,
        checkpoint,
        kafka,
        new WatermarkConfig(
            nonNegativeLong(parameters, "watermark.out-of-orderness.seconds", 30L),
            positiveLong(parameters, "watermark.idle.minutes", 1L),
            parameters.has("metrics.watermark.out-of-orderness.seconds")
                ? requireNonNegativeLong(parameters, "metrics.watermark.out-of-orderness.seconds")
                : null),
        new WindowConfig(
            positiveLong(parameters, "session.max-duration.hours", 4L),
            nonNegativeLong(parameters, "session.allowed-lateness.hours", 2L)),
        maxStringChars,
        metricsLocalBatchEnabled,
        sinkMode(parameters.get("sink.type", "es")),
        lateSinkMode,
        lateBootstrapServers,
        lateTopic,
        lateKafkaAuth,
        parseVictoriaMetricsConfig(parameters),
        new ShutdownConfig(
            positiveLong(parameters, "shutdown.timeout.seconds", 30L),
            trimToNull(parameters.get("shutdown.savepoint.path", null))));
  }

  private static VictoriaMetricsConfig parseVictoriaMetricsConfig(ParameterTool parameters) {
    String url = nonBlank(parameters.get("sink.vm.url", DEFAULT_VM_URL), "sink.vm.url");
    validateHttpUri("sink.vm.url", url);
    String resultTableId = trimToNull(parameters.get("sink.vm.result-table-id", null));
    String token = trimToNull(parameters.get("sink.vm.token", null));
    String username = trimToNull(parameters.get("sink.vm.username", null));
    String password = trimToNull(parameters.get("sink.vm.password", null));
    String bearerToken = trimToNull(parameters.get("sink.vm.bearer-token", null));
    if (bearerToken != null && (username != null || password != null)) {
      throw new IllegalArgumentException(
          "sink.vm.bearer-token cannot be combined with sink.vm.username/sink.vm.password");
    }
    if ((username == null) != (password == null)) {
      throw new IllegalArgumentException(
          "sink.vm.username and sink.vm.password must be provided together");
    }
    long retryDelayMs = positiveLong(parameters, "sink.vm.retry-delay-ms", 500L);
    long maxRetryDelayMs = positiveLong(parameters, "sink.vm.max-retry-delay-ms", 10_000L);
    if (retryDelayMs > maxRetryDelayMs) {
      throw new IllegalArgumentException(
          "sink.vm.retry-delay-ms ("
              + retryDelayMs
              + ") must not exceed sink.vm.max-retry-delay-ms ("
              + maxRetryDelayMs
              + ")");
    }
    return new VictoriaMetricsConfig(
        url,
        resultTableId,
        token,
        username,
        password,
        bearerToken,
        positiveInt(parameters, "sink.vm.batch.max-size", 2000),
        positiveInt(parameters, "sink.vm.batch.max-bytes", DEFAULT_VM_BATCH_MAX_BYTES),
        positiveLong(parameters, "sink.vm.batch.flush-interval-ms", 2000L),
        positiveLong(parameters, "sink.vm.timeout-ms", 15_000L),
        nonNegativeInt(parameters, "sink.vm.max-retries", 3),
        retryDelayMs,
        maxRetryDelayMs,
        positiveInt(parameters, "sink.vm.max-tag-length", 512),
        parameters.getBoolean("sink.vm.timestamp-check.enabled", true));
  }

  private static void validateHttpUri(String key, String raw) {
    URI uri;
    try {
      uri = URI.create(raw);
    } catch (IllegalArgumentException e) {
      throw new IllegalArgumentException(key + " is not a valid URI: " + raw, e);
    }
    String scheme = uri.getScheme() == null ? "" : uri.getScheme().toLowerCase(Locale.ROOT);
    if ((!"http".equals(scheme) && !"https".equals(scheme))
        || uri.getHost() == null
        || uri.getHost().isEmpty()) {
      throw new IllegalArgumentException(
          key + " must be a valid http(s) URL with host: " + raw);
    }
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

  private static final String SSL_ENDPOINT_ID_ALGO = "ssl.endpoint.identification.algorithm";

  private static boolean hasAnyKafkaAuthParameter(ParameterTool parameters, String prefix) {
    if (parameters.has(prefix + "security.protocol")
        || parameters.has(prefix + "sasl.mechanism")
        || parameters.has(prefix + "sasl.username")
        || parameters.has(prefix + "sasl.password")
        || parameters.has(prefix + "sasl.jaas.config")) {
      return true;
    }
    String sslPrefix = prefix + "ssl.";
    for (String key : parameters.toMap().keySet()) {
      if (key.startsWith(sslPrefix)) {
        return true;
      }
    }
    return false;
  }

  /**
   * 解析 Kafka 安全协议、SASL 认证与 SSL 证书参数。
   *
   * <p>支持：
   *
   * <ul>
   *   <li>简化 SASL：{@code <prefix>sasl.username} + {@code <prefix>sasl.password}，配合 {@code
   *       <prefix>sasl.mechanism}（默认 {@code PLAIN}，也支持 {@code SCRAM-SHA-256} / {@code
   *       SCRAM-SHA-512}）自动拼装 {@code sasl.jaas.config}；
   *   <li>完整 SASL：直接提供 {@code <prefix>sasl.jaas.config} 与 {@code <prefix>sasl.mechanism}（适用于
   *       Kerberos / 自定义 LoginModule）；
   *   <li>SSL 透传：所有 {@code <prefix>ssl.*} 参数自动剥离前缀后透传给 Kafka 客户端（支持 {@code
   *       ssl.endpoint.identification.algorithm=""} 显式置空关闭主机名校验）。
   * </ul>
   */
  private static KafkaAuthConfig parseKafkaAuth(ParameterTool parameters, String prefix) {
    String rawProtocol = trimToNull(parameters.get(prefix + "security.protocol", null));
    String rawMechanism = trimToNull(parameters.get(prefix + "sasl.mechanism", null));
    String username = trimToNull(parameters.get(prefix + "sasl.username", null));
    String password = trimToNull(parameters.get(prefix + "sasl.password", null));
    String jaasConfig = trimToNull(parameters.get(prefix + "sasl.jaas.config", null));
    Map<String, String> sslProps = extractSslProperties(parameters, prefix);

    boolean hasSaslParams =
        rawMechanism != null || username != null || password != null || jaasConfig != null;
    boolean hasSslParams = !sslProps.isEmpty();
    if (rawProtocol == null && !hasSaslParams && !hasSslParams) {
      return KafkaAuthConfig.none();
    }

    String securityProtocol;
    if (rawProtocol != null) {
      securityProtocol = rawProtocol.toUpperCase(Locale.ROOT);
    } else if (hasSaslParams && hasSslParams) {
      securityProtocol = "SASL_SSL";
    } else if (hasSaslParams) {
      securityProtocol = "SASL_PLAINTEXT";
    } else {
      securityProtocol = "SSL";
    }
    if (!"PLAINTEXT".equals(securityProtocol)
        && !"SSL".equals(securityProtocol)
        && !"SASL_PLAINTEXT".equals(securityProtocol)
        && !"SASL_SSL".equals(securityProtocol)) {
      throw new IllegalArgumentException(
          prefix
              + "security.protocol must be one of PLAINTEXT, SSL, SASL_PLAINTEXT, SASL_SSL: "
              + rawProtocol);
    }

    boolean isSslProtocol = "SSL".equals(securityProtocol) || "SASL_SSL".equals(securityProtocol);
    if (hasSslParams && !isSslProtocol) {
      throw new IllegalArgumentException(
          prefix
              + "ssl.* parameters require "
              + prefix
              + "security.protocol to be SSL or SASL_SSL, got: "
              + securityProtocol);
    }

    boolean isSaslProtocol =
        "SASL_PLAINTEXT".equals(securityProtocol) || "SASL_SSL".equals(securityProtocol);
    if (!isSaslProtocol) {
      if (hasSaslParams) {
        throw new IllegalArgumentException(
            prefix
                + "sasl.* parameters require "
                + prefix
                + "security.protocol to be SASL_PLAINTEXT or SASL_SSL, got: "
                + securityProtocol);
      }
      return new KafkaAuthConfig(securityProtocol, null, null, sslProps);
    }

    if (jaasConfig != null && (username != null || password != null)) {
      throw new IllegalArgumentException(
          prefix
              + "sasl.jaas.config cannot be combined with "
              + prefix
              + "sasl.username/"
              + prefix
              + "sasl.password");
    }
    if ((username == null) != (password == null)) {
      throw new IllegalArgumentException(
          prefix + "sasl.username and " + prefix + "sasl.password must be provided together");
    }

    String mechanism =
        rawMechanism == null ? "PLAIN" : rawMechanism.toUpperCase(Locale.ROOT);
    String resolvedJaasConfig = jaasConfig;
    if (resolvedJaasConfig == null) {
      if (username == null) {
        throw new IllegalArgumentException(
            prefix
                + "security.protocol="
                + securityProtocol
                + " requires either "
                + prefix
                + "sasl.jaas.config or "
                + prefix
                + "sasl.username and "
                + prefix
                + "sasl.password");
      }
      resolvedJaasConfig = buildJaasConfig(prefix, mechanism, username, password);
    }
    return new KafkaAuthConfig(securityProtocol, mechanism, resolvedJaasConfig, sslProps);
  }

  private static Map<String, String> extractSslProperties(
      ParameterTool parameters, String prefix) {
    String sslPrefix = prefix + "ssl.";
    Map<String, String> sslProps = new TreeMap<>();
    for (Map.Entry<String, String> entry : parameters.toMap().entrySet()) {
      String fullKey = entry.getKey();
      if (!fullKey.startsWith(sslPrefix) || fullKey.length() <= sslPrefix.length()) {
        continue;
      }
      String clientKey = fullKey.substring(prefix.length());
      String rawValue = entry.getValue();
      if (SSL_ENDPOINT_ID_ALGO.equals(clientKey)) {
        sslProps.put(clientKey, rawValue == null ? "" : rawValue.trim());
        continue;
      }
      String trimmed = trimToNull(rawValue);
      if (trimmed != null) {
        sslProps.put(clientKey, trimmed);
      }
    }
    return sslProps.isEmpty() ? Collections.emptyMap() : Collections.unmodifiableMap(sslProps);
  }

  private static String buildJaasConfig(
      String prefix, String mechanism, String username, String password) {
    String loginModule;
    if ("PLAIN".equals(mechanism)) {
      loginModule = "org.apache.kafka.common.security.plain.PlainLoginModule";
    } else if ("SCRAM-SHA-256".equals(mechanism) || "SCRAM-SHA-512".equals(mechanism)) {
      loginModule = "org.apache.kafka.common.security.scram.ScramLoginModule";
    } else {
      throw new IllegalArgumentException(
          prefix
              + "sasl.mechanism="
              + mechanism
              + " does not support username/password shorthand; provide "
              + prefix
              + "sasl.jaas.config directly");
    }
    return loginModule
        + " required username=\""
        + escapeJaasValue(prefix + "sasl.username", username)
        + "\" password=\""
        + escapeJaasValue(prefix + "sasl.password", password)
        + "\";";
  }

  private static String escapeJaasValue(String key, String value) {
    if (value.indexOf('\n') >= 0 || value.indexOf('\r') >= 0) {
      throw new IllegalArgumentException(key + " must not contain line breaks");
    }
    return value.replace("\\", "\\\\").replace("\"", "\\\"");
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

  private static int requirePositiveInt(ParameterTool parameters, String key) {
    String raw = requireNonBlank(parameters, key);
    int value;
    try {
      value = Integer.parseInt(raw);
    } catch (NumberFormatException e) {
      throw new IllegalArgumentException(key + " must be a positive integer: " + raw, e);
    }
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

  private static long requireNonNegativeLong(ParameterTool parameters, String key) {
    String raw = requireNonBlank(parameters, key);
    long value;
    try {
      value = Long.parseLong(raw);
    } catch (NumberFormatException e) {
      throw new IllegalArgumentException(key + " must be a non-negative integer: " + raw, e);
    }
    if (value < 0L) {
      throw new IllegalArgumentException(key + " must not be negative: " + value);
    }
    return value;
  }

  public ParameterTool rawParameters() {
    return rawParameters;
  }

  public String jobName() {
    return jobName;
  }

  /** 可选的显式并行度；为 {@code null} 时不覆盖 Flink 提交参数或集群默认并行度。 */
  @Nullable
  public Integer parallelism() {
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

  public WindowConfig window() {
    return window;
  }

  public int maxStringChars() {
    return maxStringChars;
  }

  /** 是否在 API/静态资源/错误 1 分钟指标窗口前启用 Local MiniBatch 预聚合（默认 {@code true}）。 */
  public boolean metricsLocalBatchEnabled() {
    return metricsLocalBatchEnabled;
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

  public KafkaAuthConfig lateKafkaAuth() {
    return lateKafkaAuth;
  }

  public VictoriaMetricsConfig victoriaMetrics() {
    return victoriaMetrics;
  }

  public ShutdownConfig shutdown() {
    return shutdown;
  }

  /** 已校验的 checkpoint 调度参数。 */
  public static final class CheckpointConfig {
    private final long intervalMs;
    private final long timeoutMs;
    private final int tolerableFailures;
    private final long minPauseMs;
    private final long alignedTimeoutMs;
    @Nullable private final String storagePath;

    private CheckpointConfig(
        long intervalMs,
        long timeoutMs,
        int tolerableFailures,
        long minPauseMs,
        long alignedTimeoutMs,
        @Nullable String storagePath) {
      this.intervalMs = intervalMs;
      this.timeoutMs = timeoutMs;
      this.tolerableFailures = tolerableFailures;
      this.minPauseMs = minPauseMs;
      this.alignedTimeoutMs = alignedTimeoutMs;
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

    public long alignedTimeoutMs() {
      return alignedTimeoutMs;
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
    private final KafkaAuthConfig auth;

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
        long partitionDiscoveryIntervalMs,
        KafkaAuthConfig auth) {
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
      this.auth = auth;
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

    public KafkaAuthConfig auth() {
      return auth;
    }
  }

  /** Kafka 安全协议、SASL 认证与 SSL 参数；未启用时 {@link #toClientProperties()} 返回空 Map。 */
  public static final class KafkaAuthConfig {
    private static final KafkaAuthConfig NONE =
        new KafkaAuthConfig(null, null, null, Collections.emptyMap());

    @Nullable private final String securityProtocol;
    @Nullable private final String saslMechanism;
    @Nullable private final String saslJaasConfig;
    private final Map<String, String> sslProperties;

    private KafkaAuthConfig(
        @Nullable String securityProtocol,
        @Nullable String saslMechanism,
        @Nullable String saslJaasConfig,
        Map<String, String> sslProperties) {
      this.securityProtocol = securityProtocol;
      this.saslMechanism = saslMechanism;
      this.saslJaasConfig = saslJaasConfig;
      this.sslProperties = sslProperties;
    }

    public static KafkaAuthConfig none() {
      return NONE;
    }

    @Nullable
    public String securityProtocol() {
      return securityProtocol;
    }

    @Nullable
    public String saslMechanism() {
      return saslMechanism;
    }

    @Nullable
    public String saslJaasConfig() {
      return saslJaasConfig;
    }

    public Map<String, String> sslProperties() {
      return sslProperties;
    }

    public boolean isEnabled() {
      return securityProtocol != null;
    }

    public Map<String, String> toClientProperties() {
      if (!isEnabled()) {
        return Collections.emptyMap();
      }
      Map<String, String> props = new LinkedHashMap<>();
      props.put("security.protocol", securityProtocol);
      if (saslMechanism != null) {
        props.put("sasl.mechanism", saslMechanism);
      }
      if (saslJaasConfig != null) {
        props.put("sasl.jaas.config", saslJaasConfig);
      }
      if (!sslProperties.isEmpty()) {
        props.putAll(sslProperties);
      }
      return Collections.unmodifiableMap(props);
    }
  }

  /**
   * 同一会话 ID 上的事件时间切分。最长时长到达后另开窗口；关闭后的宽限期内，事件时间仍落在原窗口里的迟到事件继续累加到同一份结果。
   */
  public static final class WindowConfig {
    private final long maxDurationHours;
    private final long allowedLatenessHours;
    private final long maxDurationMs;
    private final long allowedLatenessMs;

    private WindowConfig(long maxDurationHours, long allowedLatenessHours) {
      this.maxDurationHours = maxDurationHours;
      this.allowedLatenessHours = allowedLatenessHours;
      this.maxDurationMs = hoursToMillis(maxDurationHours);
      this.allowedLatenessMs = hoursToMillis(allowedLatenessHours);
    }

    public long maxDurationHours() {
      return maxDurationHours;
    }

    public long allowedLatenessHours() {
      return allowedLatenessHours;
    }

    public Duration maxDuration() {
      return Duration.ofMillis(maxDurationMs);
    }

    public Duration allowedLateness() {
      return Duration.ofMillis(allowedLatenessMs);
    }

    private static long hoursToMillis(long hours) {
      try {
        return Math.multiplyExact(hours, TimeUtils.HOUR_TO_MS);
      } catch (ArithmeticException e) {
        throw new IllegalArgumentException("duration in hours is too large: " + hours, e);
      }
    }
  }

  /** 事件时间乱序界限与空闲 partition 检测配置。 */
  public static final class WatermarkConfig {
    private final long outOfOrdernessSeconds;
    private final long idleMinutes;
    @Nullable private final Long metricsOutOfOrdernessSeconds;

    private WatermarkConfig(
        long outOfOrdernessSeconds,
        long idleMinutes,
        @Nullable Long metricsOutOfOrdernessSeconds) {
      this.outOfOrdernessSeconds = outOfOrdernessSeconds;
      this.idleMinutes = idleMinutes;
      this.metricsOutOfOrdernessSeconds = metricsOutOfOrdernessSeconds;
    }

    public long outOfOrdernessSeconds() {
      return outOfOrdernessSeconds;
    }

    public long idleMinutes() {
      return idleMinutes;
    }

    /** 指标 1 分钟滚动窗口独立的乱序容忍秒数；为 {@code null} 时复用全局 {@link #outOfOrdernessSeconds()}。 */
    @Nullable
    public Long metricsOutOfOrdernessSeconds() {
      return metricsOutOfOrdernessSeconds;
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

  /** 指标分支写入 Prometheus Remote Write 1.0（Protobuf + Snappy）的配置。 */
  public static final class VictoriaMetricsConfig {
    private final String url;
    @Nullable private final String resultTableId;
    @Nullable private final String token;
    @Nullable private final String username;
    @Nullable private final String password;
    @Nullable private final String bearerToken;
    private final int batchMaxSize;
    private final int batchMaxBytes;
    private final long batchFlushIntervalMs;
    private final long timeoutMs;
    private final int maxRetries;
    private final long retryDelayMs;
    private final long maxRetryDelayMs;
    private final int maxTagLength;
    private final boolean timestampCheckEnabled;

    private VictoriaMetricsConfig(
        String url,
        @Nullable String resultTableId,
        @Nullable String token,
        @Nullable String username,
        @Nullable String password,
        @Nullable String bearerToken,
        int batchMaxSize,
        int batchMaxBytes,
        long batchFlushIntervalMs,
        long timeoutMs,
        int maxRetries,
        long retryDelayMs,
        long maxRetryDelayMs,
        int maxTagLength,
        boolean timestampCheckEnabled) {
      this.url = url;
      this.resultTableId = resultTableId;
      this.token = token;
      this.username = username;
      this.password = password;
      this.bearerToken = bearerToken;
      this.batchMaxSize = batchMaxSize;
      this.batchMaxBytes = batchMaxBytes;
      this.batchFlushIntervalMs = batchFlushIntervalMs;
      this.timeoutMs = timeoutMs;
      this.maxRetries = maxRetries;
      this.retryDelayMs = retryDelayMs;
      this.maxRetryDelayMs = maxRetryDelayMs;
      this.maxTagLength = maxTagLength;
      this.timestampCheckEnabled = timestampCheckEnabled;
    }

    public String url() {
      return url;
    }

    @Nullable
    public String resultTableId() {
      return resultTableId;
    }

    /** 可选的自定义鉴权 token；配置后通过 {@code X-BK-TOKEN} 请求头发送。 */
    @Nullable
    public String token() {
      return token;
    }

    @Nullable
    public String username() {
      return username;
    }

    @Nullable
    public String password() {
      return password;
    }

    @Nullable
    public String bearerToken() {
      return bearerToken;
    }

    public int batchMaxSize() {
      return batchMaxSize;
    }

    public int batchMaxBytes() {
      return batchMaxBytes;
    }

    public long batchFlushIntervalMs() {
      return batchFlushIntervalMs;
    }

    public long timeoutMs() {
      return timeoutMs;
    }

    public int maxRetries() {
      return maxRetries;
    }

    public long retryDelayMs() {
      return retryDelayMs;
    }

    public long maxRetryDelayMs() {
      return maxRetryDelayMs;
    }

    public int maxTagLength() {
      return maxTagLength;
    }

    public boolean timestampCheckEnabled() {
      return timestampCheckEnabled;
    }
  }
}
