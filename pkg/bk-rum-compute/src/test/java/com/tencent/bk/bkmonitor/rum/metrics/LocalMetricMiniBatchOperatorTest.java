// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance
// with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License
// is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See
// the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import static org.assertj.core.api.Assertions.assertThat;

import com.tencent.bk.bkmonitor.rum.RumJobConfig;
import com.tencent.bk.bkmonitor.rum.metrics.LocalMetricMiniBatchOperator.LocalBatchEntry;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.ApiAggregate;
import com.tencent.bk.bkmonitor.rum.metrics.MetricWindowFunctions.WindowAccumulator;
import com.tencent.bk.bkmonitor.rum.model.MetricInputEvent;
import java.util.ArrayList;
import java.util.List;
import org.apache.flink.api.common.typeinfo.TypeInformation;
import org.apache.flink.api.java.typeutils.GenericTypeInfo;
import org.apache.flink.api.java.typeutils.PojoTypeInfo;
import org.apache.flink.streaming.api.environment.StreamExecutionEnvironment;
import org.apache.flink.streaming.api.watermark.Watermark;
import org.apache.flink.streaming.runtime.streamrecord.StreamRecord;
import org.apache.flink.streaming.util.OneInputStreamOperatorTestHarness;
import org.apache.flink.util.ParameterTool;
import org.junit.jupiter.api.Test;

class LocalMetricMiniBatchOperatorTest {

  @Test
  void batchEntryAndAccumulatorArePurePojosWithoutKryo() {
    assertPojoWithoutKryo(LocalBatchEntry.class);
    assertPojoWithoutKryo(WindowAccumulator.class);
  }

  @Test
  void preAggregatesSameMinuteKeyAndFlushesBeforeClosingWatermark() throws Exception {
    LocalMetricMiniBatchOperator<MetricInputEvent> operator =
        new LocalMetricMiniBatchOperator<>(
            MetricWindowFunctions::apiKey, new ApiAggregate(), 100, 100, 10_000L);
    try (OneInputStreamOperatorTestHarness<MetricInputEvent, LocalBatchEntry> harness =
        new OneInputStreamOperatorTestHarness<>(operator)) {
      harness.open();

      // 同一分钟、同一 Key 的 3 条事件在堆内合并；下一分钟 1 条事件保持独立分桶。
      harness.processElement(apiEvent("/orders", 0.1), 10_000L);
      harness.processElement(apiEvent("/orders", 0.2), 20_000L);
      harness.processElement(apiEvent("/orders", 0.3), 50_000L);
      harness.processElement(apiEvent("/orders", 0.5), 70_000L);
      assertThat(harness.extractOutputValues()).isEmpty();

      // 水位线推进到 59_999：必须先刷出 [0, 60_000) 批次，再转发 Watermark，且不提前刷出下一分钟。
      harness.processWatermark(59_999L);

      List<Object> rawOut = new ArrayList<>(harness.getOutput());
      assertThat(rawOut).hasSize(2);
      assertThat(rawOut.get(0)).isInstanceOf(StreamRecord.class);
      assertThat(rawOut.get(1)).isEqualTo(new Watermark(59_999L));

      @SuppressWarnings("unchecked")
      StreamRecord<LocalBatchEntry> firstMinute = (StreamRecord<LocalBatchEntry>) rawOut.get(0);
      assertThat(firstMinute.getTimestamp()).isEqualTo(59_999L);
      assertThat(firstMinute.getValue().accumulator.count).isEqualTo(3L);
      assertThat(firstMinute.getValue().accumulator.histCounts[0]).isEqualTo(3L);
      assertThat(firstMinute.getValue().accumulator.histSums[0]).isCloseTo(0.6, org.assertj.core.data.Offset.offset(1e-9));

      // 迟到事件（属于已关闭的 [0, 60_000) 分钟）应直接丢弃。
      harness.processElement(apiEvent("/orders", 9.9), 30_000L);

      // 推进处理时间触发定时刷出剩余的 [60_000, 120_000) 批次。
      harness.setProcessingTime(10_000L);
      List<LocalBatchEntry> values = harness.extractOutputValues();
      assertThat(values).hasSize(2);
      assertThat(values.get(1).accumulator.count).isEqualTo(1L);
      assertThat(values.get(1).accumulator.histSums[0]).isEqualTo(0.5);
    }
  }

  @Test
  void flushesImmediatelyOnBundleSizeKeyCapAndCheckpointBarrier() throws Exception {
    LocalMetricMiniBatchOperator<MetricInputEvent> operator =
        new LocalMetricMiniBatchOperator<>(
            MetricWindowFunctions::apiKey, new ApiAggregate(), 3, 2, 60_000L);
    try (OneInputStreamOperatorTestHarness<MetricInputEvent, LocalBatchEntry> harness =
        new OneInputStreamOperatorTestHarness<>(operator)) {
      harness.open();

      // 1. 达到 maxBundleKeys = 2 立即刷出。
      harness.processElement(apiEvent("/a", 0.1), 1_000L);
      assertThat(harness.extractOutputValues()).isEmpty();
      harness.processElement(apiEvent("/b", 0.2), 2_000L);
      assertThat(harness.extractOutputValues()).hasSize(2);

      // 2. 同 Key 累计到 maxBundleSize = 3 立即刷出为 1 条合并记录。
      harness.processElement(apiEvent("/c", 0.1), 3_000L);
      harness.processElement(apiEvent("/c", 0.1), 4_000L);
      assertThat(harness.extractOutputValues()).hasSize(2);
      harness.processElement(apiEvent("/c", 0.1), 5_000L);
      List<LocalBatchEntry> afterSizeFlush = harness.extractOutputValues();
      assertThat(afterSizeFlush).hasSize(3);
      assertThat(afterSizeFlush.get(2).accumulator.count).isEqualTo(3L);

      // 3. Checkpoint barrier 前强制全量刷出，保证无丢数。
      harness.processElement(apiEvent("/d", 0.4), 6_000L);
      assertThat(harness.extractOutputValues()).hasSize(3);
      harness.prepareSnapshotPreBarrier(1L);
      assertThat(harness.extractOutputValues()).hasSize(4);
      assertThat(harness.extractOutputValues().get(3).accumulator.count).isEqualTo(1L);
    }
  }

  @Test
  void configToggleControlsWhetherLocalBatchOperatorsAreAttached() {
    RumJobConfig defaultConfig =
        RumJobConfig.from(
            ParameterTool.fromArgs(
                new String[] {
                  "--kafka.bootstrap.servers", "localhost:9092", "--kafka.topic", "rum-events"
                }));
    assertThat(defaultConfig.metricsLocalBatchEnabled()).isTrue();

    RumJobConfig disabledConfig =
        RumJobConfig.from(
            ParameterTool.fromArgs(
                new String[] {
                  "--kafka.bootstrap.servers",
                  "localhost:9092",
                  "--kafka.topic",
                  "rum-events",
                  "--metrics.local-batch.enabled",
                  "false"
                }));
    assertThat(disabledConfig.metricsLocalBatchEnabled()).isFalse();

    StreamExecutionEnvironment enabledEnv = StreamExecutionEnvironment.getExecutionEnvironment();
    MetricsPipeline.build(
        enabledEnv,
        enabledEnv.fromData(List.of(), TypeInformation.of(com.tencent.bk.bkmonitor.rum.model.RumEvent.class)),
        512,
        java.time.Duration.ofMinutes(15),
        java.time.Duration.ofHours(4),
        java.time.Duration.ofHours(2),
        true);
    assertThat(enabledEnv.getStreamGraph().getStreamNodes())
        .extracting(node -> node.getOperatorName())
        .contains(
            "metrics-local-batch-api-requests",
            "metrics-local-batch-static-assets",
            "metrics-local-batch-js-errors");

    StreamExecutionEnvironment disabledEnv = StreamExecutionEnvironment.getExecutionEnvironment();
    MetricsPipeline.build(
        disabledEnv,
        disabledEnv.fromData(List.of(), TypeInformation.of(com.tencent.bk.bkmonitor.rum.model.RumEvent.class)),
        512,
        java.time.Duration.ofMinutes(15),
        java.time.Duration.ofHours(4),
        java.time.Duration.ofHours(2),
        false);
    assertThat(disabledEnv.getStreamGraph().getStreamNodes())
        .extracting(node -> node.getOperatorName())
        .doesNotContain(
            "metrics-local-batch-api-requests",
            "metrics-local-batch-static-assets",
            "metrics-local-batch-js-errors")
        .contains(
            "metrics-1m-window-api-requests",
            "metrics-1m-window-static-assets",
            "metrics-1m-window-js-errors");
  }

  private static MetricInputEvent apiEvent(String targetUrl, double durationSeconds) {
    MetricInputEvent event = new MetricInputEvent();
    event.setBkBizId(100);
    event.setAppName("app-a");
    event.setSpanType("resource");
    event.setResourceType(MetricInputEvent.RESOURCE_TYPE_API);
    event.setTargetUrlTemplate(targetUrl);
    event.setHttpRequestMethod("GET");
    event.setCodeType(MetricInputEvent.CODE_TYPE_SUCCESS);
    event.setCode("200");
    event.setDurationSeconds(durationSeconds);
    return event;
  }

  private static void assertPojoWithoutKryo(Class<?> type) {
    TypeInformation<?> info = TypeInformation.of(type);
    assertThat(info).isInstanceOf(PojoTypeInfo.class);
    PojoTypeInfo<?> pojo = (PojoTypeInfo<?>) info;
    for (int i = 0; i < pojo.getArity(); i++) {
      assertThat(pojo.getPojoFieldAt(i).getTypeInformation())
          .as("Field %s.%s must not fall back to Kryo", type.getSimpleName(), pojo.getPojoFieldAt(i).getField().getName())
          .isNotInstanceOf(GenericTypeInfo.class);
    }
  }
}
