// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.SessionInput;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.ViewInput;
import java.time.Duration;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.stream.Collectors;
import org.apache.flink.api.java.functions.KeySelector;
import org.apache.flink.configuration.CheckpointingOptions;
import org.apache.flink.configuration.TaskManagerOptions;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.graph.StreamNode;
import org.apache.flink.util.ParameterTool;
import org.junit.jupiter.api.Test;

class RumJobTopologyTest {

  @Test
  void bothProductionBranchesPartitionByBusinessAppAndEntity() throws Exception {
    Map<String, String> values = requiredParameters();
    values.put("sink.type", "stdout");
    values.put("late.sink.type", "none");
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    RumJobTopology.build(env, RumJobConfig.from(ParameterTool.fromMap(values)));
    List<StreamNode> aggregations = env.getStreamGraph().getStreamNodes().stream()
        .filter(
            node ->
                node.getOperatorName().startsWith("session-window(")
                    || node.getOperatorName().startsWith("view-window("))
        .collect(Collectors.toList());
    assertThat(aggregations).hasSize(2);

    for (StreamNode node : aggregations) {
      boolean isSession = node.getOperatorName().startsWith("session-window(");
      // 这两个聚合算子的输入分别由拓扑限定为 SessionInput 和 ViewInput，StreamNode 的查询 API 擦除了该类型。
      @SuppressWarnings("unchecked")
      KeySelector<Object, ?> selector = (KeySelector<Object, ?>) node.getStatePartitioners()[0];
      Span span = new Span();
      span.setBkBizId(1);
      span.setAppName("app-a");
      span.setAttributes(Map.of("view.id", "shared-id"));
      RumEvent event = new RumEvent();
      event.setSpan(span);
      event.setSessionId("shared-id");
      Object originalKey =
          selector.getKey(isSession ? SessionInput.from(event, 512) : ViewInput.from(event, 512));

      span.setBkBizId(2);
      assertThat(
              selector.getKey(
                  isSession ? SessionInput.from(event, 512) : ViewInput.from(event, 512)))
          .isNotEqualTo(originalKey);
      span.setBkBizId(1);
      span.setAppName("app-b");
      assertThat(
              selector.getKey(
                  isSession ? SessionInput.from(event, 512) : ViewInput.from(event, 512)))
          .isNotEqualTo(originalKey);
      span.setAppName("app-a");
      assertThat(
              selector.getKey(
                  isSession ? SessionInput.from(event, 512) : ViewInput.from(event, 512)))
          .isEqualTo(originalKey);
    }
  }

  @Test
  void buildsBothAggregationBranchesWithStableOperatorNames() {
    Map<String, String> values = new HashMap<>();
    values.put("kafka.bootstrap.servers", "localhost:9092");
    values.put("kafka.topic", "rum-events");
    values.put("sink.type", "stdout");
    values.put("late.sink.type", "none");
    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(values));
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();

    RumJobTopology.build(env, config);

    String plan = env.getExecutionPlan();
    assertThat(plan.contains("session-window(15m-idle,4h-max,2h-late)")).isTrue();
    assertThat(plan.contains("view-window(15m-idle,4h-max,2h-late)")).isTrue();
    assertThat(plan.contains("rum-events-source")).isTrue();
    assertThat(plan.contains("session-audit-kafka-sink")).isFalse();
  }

  @Test
  void requiredParameterIsTrimmedAndValidated() {
    ParameterTool present =
        ParameterTool.fromMap(Map.of("kafka.bootstrap.servers", " localhost:9092 "));
    assertThat(
        RumJobConfig.requireNonBlank(present, "kafka.bootstrap.servers"))
        .isEqualTo("localhost:9092");

    ParameterTool blank = ParameterTool.fromMap(Map.of("kafka.bootstrap.servers", "  "));
    assertThatThrownBy(
        () -> RumJobConfig.requireNonBlank(blank, "kafka.bootstrap.servers"))
        .isInstanceOf(IllegalArgumentException.class);
  }

  @Test
  void rejectsInvalidEnumeratedModesBeforeTopologyBuild() {
    Map<String, String> invalidStartup = requiredParameters();
    invalidStartup.put("kafka.startup.mode", "from-middle");
    assertThatThrownBy(
        () -> RumJobConfig.from(ParameterTool.fromMap(invalidStartup)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> invalidLateSink = requiredParameters();
    invalidLateSink.put("late.sink.type", "discard-ish");
    assertThatThrownBy(
        () -> RumJobConfig.from(ParameterTool.fromMap(invalidLateSink)))
        .isInstanceOf(IllegalArgumentException.class);
  }

  @Test
  void rejectsInvalidNumericAndWindowBoundaries() {
    Map<String, String> invalidParallelism = requiredParameters();
    invalidParallelism.put("parallelism", "0");
    assertThatThrownBy(
        () -> RumJobConfig.from(ParameterTool.fromMap(invalidParallelism)))
        .isInstanceOf(IllegalArgumentException.class);
  }

  @Test
  void exposesNormalizedTypedConfiguration() {
    Map<String, String> values = requiredParameters();
    values.put("kafka.startup.mode", " EARLIEST ");
    values.put("sink.type", "elasticsearch");
    values.put("late.sink.type", "stdout");
    values.put("shutdown.savepoint.path", "  file:///savepoints  ");
    values.put("checkpoint.storage.path", "  hdfs://hdfs-default/flink/checkpoints/rum  ");

    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(values));

    assertThat(config.kafka().startupMode()).isEqualTo(RumJobConfig.StartupMode.EARLIEST);
    assertThat(config.sinkMode()).isEqualTo(RumJobConfig.SinkMode.ELASTICSEARCH);
    assertThat(config.lateSinkMode()).isEqualTo(RumJobConfig.LateSinkMode.STDOUT);
    assertThat(config.shutdown().savepointPath()).isEqualTo("file:///savepoints");
    assertThat(config.checkpoint().storagePath())
        .isEqualTo("hdfs://hdfs-default/flink/checkpoints/rum");
    assertThat(config.kafka().partitionDiscoveryIntervalMs()).isEqualTo(300_000L);
  }

  @Test
  void appliesOptionalCheckpointStoragePath() {
    Map<String, String> values = requiredParameters();
    values.put("checkpoint.storage.path", "hdfs://hdfs-default/flink/checkpoints/rum");
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();

    RumPrecomputeJob.configureCheckpointStorage(
        env, RumJobConfig.from(ParameterTool.fromMap(values)).checkpoint());

    assertThat(env.getConfiguration().get(CheckpointingOptions.CHECKPOINT_STORAGE))
        .isEqualTo("filesystem");
    assertThat(env.getConfiguration().get(CheckpointingOptions.CHECKPOINTS_DIRECTORY))
        .isEqualTo("hdfs://hdfs-default/flink/checkpoints/rum");
  }

  @Test
  void enablesUnalignedCheckpointsAndBufferDebloatingWithoutClobberingCheckpointSettings() {
    Map<String, String> values = requiredParameters();
    values.put("checkpoint.aligned-timeout.ms", "45000");
    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(values));
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();

    RumPrecomputeJob.configureBackpressureResilience(env, config.checkpoint());
    env.enableCheckpointing(60_000L);
    env.getCheckpointConfig().setMinPauseBetweenCheckpoints(30_000L);

    assertThat(env.getCheckpointConfig().isUnalignedCheckpointsEnabled()).isTrue();
    assertThat(env.getCheckpointConfig().getAlignedCheckpointTimeout())
        .isEqualTo(Duration.ofMillis(45_000L));
    assertThat(env.getCheckpointConfig().getCheckpointInterval()).isEqualTo(60_000L);
    assertThat(env.getCheckpointConfig().getMinPauseBetweenCheckpoints()).isEqualTo(30_000L);
    assertThat(env.getConfiguration().get(TaskManagerOptions.BUFFER_DEBLOAT_ENABLED)).isTrue();

    Map<String, String> badAlignedTimeout = requiredParameters();
    badAlignedTimeout.put("checkpoint.aligned-timeout.ms", "-1");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(badAlignedTimeout)))
        .isInstanceOf(IllegalArgumentException.class)
        .hasMessageContaining("checkpoint.aligned-timeout.ms");
  }

  @Test
  void leavesEnvironmentParallelismUntouchedWhenOmitted() {
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    env.setParallelism(3);

    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(requiredParameters()));
    RumPrecomputeJob.configureParallelism(env, config.parallelism());

    assertThat(config.parallelism()).isNull();
    assertThat(env.getParallelism()).isEqualTo(3);
  }

  @Test
  void appliesExplicitParallelismWhenProvided() {
    Map<String, String> values = requiredParameters();
    values.put("parallelism", "6");
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();
    env.setParallelism(3);

    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(values));
    RumPrecomputeJob.configureParallelism(env, config.parallelism());

    assertThat(config.parallelism()).isEqualTo(6);
    assertThat(env.getParallelism()).isEqualTo(6);
  }

  @Test
  void rejectsBlankParallelism() {
    Map<String, String> values = requiredParameters();
    values.put("parallelism", "  ");

    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(values)))
        .isInstanceOf(IllegalArgumentException.class)
        .hasMessageContaining("parallelism");
  }

  @Test
  void leavesClusterCheckpointStorageUntouchedWhenPathIsOmitted() {
    Map<String, String> values = requiredParameters();
    StreamExecutionEnvironment env = StreamExecutionEnvironment.getExecutionEnvironment();

    RumPrecomputeJob.configureCheckpointStorage(
        env, RumJobConfig.from(ParameterTool.fromMap(values)).checkpoint());

    assertThat(env.getConfiguration().get(CheckpointingOptions.CHECKPOINTS_DIRECTORY)).isNull();
  }

  @Test
  void rejectsBlankCheckpointStoragePath() {
    Map<String, String> values = requiredParameters();
    values.put("checkpoint.storage.path", "  ");

    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(values)))
        .isInstanceOf(IllegalArgumentException.class)
        .hasMessageContaining("checkpoint.storage.path");
  }

  @Test
  void allowsExplicitPartitionDiscoveryInterval() {
    Map<String, String> values = requiredParameters();
    values.put("kafka.partition.discovery.interval.ms", "60000");

    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(values));

    assertThat(config.kafka().partitionDiscoveryIntervalMs()).isEqualTo(60_000L);
  }

  @Test
  void rejectsNonPositivePartitionDiscoveryInterval() {
    Map<String, String> values = requiredParameters();
    values.put("kafka.partition.discovery.interval.ms", "0");

    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(values)))
        .isInstanceOf(IllegalArgumentException.class);
  }

  @Test
  void leavesKafkaAuthDisabledByDefault() {
    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(requiredParameters()));

    assertThat(config.kafka().auth().isEnabled()).isFalse();
    assertThat(config.kafka().auth().toClientProperties()).isEmpty();
    assertThat(config.lateKafkaAuth().isEnabled()).isFalse();
    assertThat(config.lateKafkaAuth().toClientProperties()).isEmpty();
  }

  @Test
  void buildsPlainSaslConfigAndEscapesCredentialsAndInheritsToLateSink() {
    Map<String, String> values = requiredParameters();
    values.put("kafka.sasl.username", "rum\\user");
    values.put("kafka.sasl.password", "p@ss\"word");

    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(values));

    assertThat(config.kafka().auth().isEnabled()).isTrue();
    assertThat(config.kafka().auth().toClientProperties())
        .containsEntry("security.protocol", "SASL_PLAINTEXT")
        .containsEntry("sasl.mechanism", "PLAIN")
        .containsEntry(
            "sasl.jaas.config",
            "org.apache.kafka.common.security.plain.PlainLoginModule required"
                + " username=\"rum\\\\user\" password=\"p@ss\\\"word\";");
    // 未显式指定 late.kafka.bootstrap.servers 时，迟到审计 Sink 继承主 Kafka 认证。
    assertThat(config.lateKafkaAuth().toClientProperties())
        .isEqualTo(config.kafka().auth().toClientProperties());
  }

  @Test
  void buildsScramSaslConfigAndIsolatesIndependentLateKafkaCluster() {
    Map<String, String> values = requiredParameters();
    values.put("kafka.security.protocol", "sasl_ssl");
    values.put("kafka.sasl.mechanism", "scram-sha-512");
    values.put("kafka.sasl.username", "alice");
    values.put("kafka.sasl.password", "secret");
    values.put("late.kafka.bootstrap.servers", "audit-kafka:9092");

    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(values));

    assertThat(config.kafka().auth().toClientProperties())
        .containsEntry("security.protocol", "SASL_SSL")
        .containsEntry("sasl.mechanism", "SCRAM-SHA-512")
        .containsEntry(
            "sasl.jaas.config",
            "org.apache.kafka.common.security.scram.ScramLoginModule required"
                + " username=\"alice\" password=\"secret\";");
    // 独立迟到集群不继承主集群凭据。
    assertThat(config.lateKafkaAuth().isEnabled()).isFalse();
  }

  @Test
  void supportsExplicitJaasConfigAndLateKafkaSaslOverride() {
    Map<String, String> values = requiredParameters();
    values.put("kafka.security.protocol", "SASL_PLAINTEXT");
    values.put("kafka.sasl.mechanism", "GSSAPI");
    values.put("kafka.sasl.jaas.config", "com.sun.security.auth.module.Krb5LoginModule required;");
    values.put("late.kafka.bootstrap.servers", "audit-kafka:9092");
    values.put("late.kafka.sasl.mechanism", "SCRAM-SHA-256");
    values.put("late.kafka.sasl.username", "audit-user");
    values.put("late.kafka.sasl.password", "audit-pass");

    RumJobConfig config = RumJobConfig.from(ParameterTool.fromMap(values));

    assertThat(config.kafka().auth().toClientProperties())
        .containsEntry("security.protocol", "SASL_PLAINTEXT")
        .containsEntry("sasl.mechanism", "GSSAPI")
        .containsEntry("sasl.jaas.config", "com.sun.security.auth.module.Krb5LoginModule required;");
    assertThat(config.lateKafkaAuth().toClientProperties())
        .containsEntry("security.protocol", "SASL_PLAINTEXT")
        .containsEntry("sasl.mechanism", "SCRAM-SHA-256")
        .containsEntry(
            "sasl.jaas.config",
            "org.apache.kafka.common.security.scram.ScramLoginModule required"
                + " username=\"audit-user\" password=\"audit-pass\";");
  }

  @Test
  void rejectsInvalidKafkaSaslCombinations() {
    Map<String, String> badProtocol = requiredParameters();
    badProtocol.put("kafka.security.protocol", "KERBEROS");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(badProtocol)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> plaintextWithSasl = requiredParameters();
    plaintextWithSasl.put("kafka.security.protocol", "PLAINTEXT");
    plaintextWithSasl.put("kafka.sasl.username", "alice");
    plaintextWithSasl.put("kafka.sasl.password", "secret");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(plaintextWithSasl)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> missingPassword = requiredParameters();
    missingPassword.put("kafka.sasl.username", "alice");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(missingPassword)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> ambiguousJaasAndUser = requiredParameters();
    ambiguousJaasAndUser.put("kafka.sasl.jaas.config", "CustomLoginModule required;");
    ambiguousJaasAndUser.put("kafka.sasl.username", "alice");
    ambiguousJaasAndUser.put("kafka.sasl.password", "secret");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(ambiguousJaasAndUser)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> saslWithoutCredentials = requiredParameters();
    saslWithoutCredentials.put("kafka.security.protocol", "SASL_PLAINTEXT");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(saslWithoutCredentials)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> unsupportedShorthand = requiredParameters();
    unsupportedShorthand.put("kafka.sasl.mechanism", "GSSAPI");
    unsupportedShorthand.put("kafka.sasl.username", "alice");
    unsupportedShorthand.put("kafka.sasl.password", "secret");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(unsupportedShorthand)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> newlineInPassword = requiredParameters();
    newlineInPassword.put("kafka.sasl.username", "alice");
    newlineInPassword.put("kafka.sasl.password", "bad\npass");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(newlineInPassword)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> plaintextWithSsl = requiredParameters();
    plaintextWithSsl.put("kafka.security.protocol", "PLAINTEXT");
    plaintextWithSsl.put("kafka.ssl.truststore.location", "/etc/kafka/truststore.jks");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(plaintextWithSsl)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> saslPlaintextWithSsl = requiredParameters();
    saslPlaintextWithSsl.put("kafka.security.protocol", "SASL_PLAINTEXT");
    saslPlaintextWithSsl.put("kafka.sasl.username", "alice");
    saslPlaintextWithSsl.put("kafka.sasl.password", "secret");
    saslPlaintextWithSsl.put("kafka.ssl.truststore.location", "/etc/kafka/truststore.jks");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(saslPlaintextWithSsl)))
        .isInstanceOf(IllegalArgumentException.class);
  }

  @Test
  void passesKafkaSslAndSaslSslPropertiesToSourceAndAuditSink() {
    Map<String, String> sslOnly = requiredParameters();
    sslOnly.put("kafka.ssl.truststore.location", "/etc/kafka/truststore.jks");
    sslOnly.put("kafka.ssl.truststore.password", "changeit");
    sslOnly.put("kafka.ssl.endpoint.identification.algorithm", "");
    RumJobConfig sslConfig = RumJobConfig.from(ParameterTool.fromMap(sslOnly));
    assertThat(sslConfig.kafka().auth().toClientProperties())
        .containsEntry("security.protocol", "SSL")
        .containsEntry("ssl.truststore.location", "/etc/kafka/truststore.jks")
        .containsEntry("ssl.truststore.password", "changeit")
        .containsEntry("ssl.endpoint.identification.algorithm", "");
    assertThat(sslConfig.lateKafkaAuth().toClientProperties())
        .isEqualTo(sslConfig.kafka().auth().toClientProperties());

    Map<String, String> saslSsl = requiredParameters();
    saslSsl.put("kafka.sasl.username", "alice");
    saslSsl.put("kafka.sasl.password", "secret");
    saslSsl.put("kafka.ssl.truststore.location", "/etc/kafka/ca.pem");
    saslSsl.put("kafka.ssl.truststore.type", "PEM");
    saslSsl.put("late.kafka.bootstrap.servers", "audit-kafka:9093");
    saslSsl.put("late.kafka.ssl.truststore.location", "/etc/audit/ca.pem");
    RumJobConfig saslSslConfig = RumJobConfig.from(ParameterTool.fromMap(saslSsl));
    assertThat(saslSslConfig.kafka().auth().toClientProperties())
        .containsEntry("security.protocol", "SASL_SSL")
        .containsEntry("sasl.mechanism", "PLAIN")
        .containsEntry("ssl.truststore.location", "/etc/kafka/ca.pem")
        .containsEntry("ssl.truststore.type", "PEM");
    assertThat(saslSslConfig.lateKafkaAuth().toClientProperties())
        .containsEntry("security.protocol", "SSL")
        .containsEntry("ssl.truststore.location", "/etc/audit/ca.pem")
        .doesNotContainKey("sasl.mechanism");
  }

  @Test
  void buildsSqlMetricsBranchAndRoutesToVmOrStdoutBySinkMode() {
    Map<String, String> stdoutValues = requiredParameters();
    stdoutValues.put("sink.type", "stdout");
    stdoutValues.put("late.sink.type", "none");
    StreamExecutionEnvironment stdoutEnv = StreamExecutionEnvironment.getExecutionEnvironment();
    RumJobTopology.build(stdoutEnv, RumJobConfig.from(ParameterTool.fromMap(stdoutValues)));

    String stdoutPlan = stdoutEnv.getExecutionPlan();
    assertThat(stdoutPlan).contains("metrics-1m-window-api-requests");
    assertThat(stdoutPlan).contains("metrics-1m-window-static-assets");
    assertThat(stdoutPlan).contains("metrics-collect-web-vitals-and-load-phases");
    assertThat(stdoutPlan).contains("metrics-1m-window-web-vitals");
    assertThat(stdoutPlan).contains("metrics-1m-window-page-load-phases");
    assertThat(stdoutPlan).doesNotContain("metrics-remote-write-sink");
    assertThat(stdoutPlan).doesNotContain("metrics-watermark");

    Map<String, String> esValues = requiredParameters();
    esValues.put("sink.type", "es");
    esValues.put("late.sink.type", "none");
    esValues.put("metrics.watermark.out-of-orderness.seconds", "30");
    RumJobConfig esConfig = RumJobConfig.from(ParameterTool.fromMap(esValues));
    assertThat(esConfig.watermark().outOfOrdernessSeconds()).isEqualTo(30L);
    assertThat(esConfig.watermark().metricsOutOfOrdernessSeconds()).isEqualTo(30L);

    StreamExecutionEnvironment esEnv = StreamExecutionEnvironment.getExecutionEnvironment();
    RumJobTopology.build(esEnv, esConfig);
    String esPlan = esEnv.getExecutionPlan();
    assertThat(esPlan).contains("metrics-watermark");
    assertThat(esPlan).contains("metrics-1m-window-api-requests");
    assertThat(esPlan).contains("metrics-1m-window-static-assets");
    assertThat(esPlan).contains("metrics-remote-write-sink");

    Map<String, String> badMetricsWatermark = requiredParameters();
    badMetricsWatermark.put("metrics.watermark.out-of-orderness.seconds", "-1");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(badMetricsWatermark)))
        .isInstanceOf(IllegalArgumentException.class)
        .hasMessageContaining("metrics.watermark.out-of-orderness.seconds");
  }

  @Test
  void validatesVictoriaMetricsConfiguration() {
    RumJobConfig defaults = RumJobConfig.from(ParameterTool.fromMap(requiredParameters()));
    assertThat(defaults.victoriaMetrics().url())
        .isEqualTo("http://localhost:4318/prometheus/write");
    assertThat(defaults.victoriaMetrics().token()).isNull();
    assertThat(defaults.victoriaMetrics().batchMaxBytes()).isEqualTo(1_048_576);
    assertThat(defaults.victoriaMetrics().timeoutMs()).isEqualTo(15_000L);
    assertThat(defaults.victoriaMetrics().retryDelayMs()).isEqualTo(500L);
    assertThat(defaults.victoriaMetrics().maxRetryDelayMs()).isEqualTo(10_000L);

    Map<String, String> badRetryRange = requiredParameters();
    badRetryRange.put("sink.vm.retry-delay-ms", "5000");
    badRetryRange.put("sink.vm.max-retry-delay-ms", "1000");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(badRetryRange)))
        .isInstanceOf(IllegalArgumentException.class)
        .hasMessageContaining("sink.vm.max-retry-delay-ms");

    Map<String, String> badMaxBytes = requiredParameters();
    badMaxBytes.put("sink.vm.batch.max-bytes", "0");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(badMaxBytes)))
        .isInstanceOf(IllegalArgumentException.class)
        .hasMessageContaining("sink.vm.batch.max-bytes");

    Map<String, String> withTokenAndBearer = requiredParameters();
    withTokenAndBearer.put("sink.vm.token", "bk-token-1");
    withTokenAndBearer.put("sink.vm.bearer-token", "bearer-1");
    RumJobConfig parsed = RumJobConfig.from(ParameterTool.fromMap(withTokenAndBearer));
    assertThat(parsed.victoriaMetrics().token()).isEqualTo("bk-token-1");
    assertThat(parsed.victoriaMetrics().bearerToken()).isEqualTo("bearer-1");

    Map<String, String> badUrl = requiredParameters();
    badUrl.put("sink.vm.url", "ftp://vm.local/import");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(badUrl)))
        .isInstanceOf(IllegalArgumentException.class)
        .hasMessageContaining("sink.vm.url");

    Map<String, String> conflictingAuth = requiredParameters();
    conflictingAuth.put("sink.vm.username", "u");
    conflictingAuth.put("sink.vm.password", "p");
    conflictingAuth.put("sink.vm.bearer-token", "t");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(conflictingAuth)))
        .isInstanceOf(IllegalArgumentException.class);

    Map<String, String> partialAuth = requiredParameters();
    partialAuth.put("sink.vm.username", "u");
    assertThatThrownBy(() -> RumJobConfig.from(ParameterTool.fromMap(partialAuth)))
        .isInstanceOf(IllegalArgumentException.class);
  }

  private static Map<String, String> requiredParameters() {
    Map<String, String> values = new HashMap<>();
    values.put("kafka.bootstrap.servers", "localhost:9092");
    values.put("kafka.topic", "rum-events");
    return values;
  }
}
