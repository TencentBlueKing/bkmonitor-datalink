// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.model;

import static org.assertj.core.api.Assertions.assertThat;

import com.tencent.bk.bkmonitor.rum.aggregation.SessionAggregate;
import com.tencent.bk.bkmonitor.rum.aggregation.SessionAggregator;
import com.tencent.bk.bkmonitor.rum.aggregation.ViewAggregator;
import com.tencent.bk.bkmonitor.rum.identity.RumEntityKey;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.Arrays;
import java.util.HashMap;
import java.util.Map;
import org.apache.flink.api.common.serialization.SerializerConfigImpl;
import org.apache.flink.api.common.typeinfo.TypeInformation;
import org.apache.flink.api.common.typeutils.TypeSerializer;
import org.apache.flink.api.java.typeutils.PojoField;
import org.apache.flink.api.java.typeutils.PojoTypeInfo;
import org.apache.flink.api.java.typeutils.runtime.PojoSerializer;
import org.apache.flink.api.java.typeutils.runtime.kryo.KryoSerializer;
import org.junit.jupiter.api.Test;

/** 校验 Shuffle 前强类型 POJO 模型的 Flink 序列化器（零 Kryo）与边界投影语义。 */
class ShuffleInputProjectionTest {

  @Test
  void shuffleInputsUsePurePojoSerializerWithoutKryo() {
    assertPurePojoSerializer(SessionInput.class);
    assertPurePojoSerializer(ViewInput.class);
    assertPurePojoSerializer(OutcomeInput.class);
  }

  @Test
  void sessionInputPreservesZeroMissingInvalidValuesAndRoutingIdentity() {
    // Arrange: 包含 0 值、字符串数字、非法值、links 计数、带空白 sessionId 与超长展示维度
    RumEvent zeroLoadEvent = baseEvent("  sess-001  ", "v1", 10_000L * TimeUtils.US_TO_MS);
    Map<String, Object> attrs1 = new HashMap<>();
    attrs1.put("span_type", "view");
    attrs1.put("view.id", " v1 ");
    attrs1.put("view.loading_time", 0);
    attrs1.put("vital.metric", "LCP");
    attrs1.put("vital.value", "125.6");
    attrs1.put("view.url_template", "/home/very-long-url");
    zeroLoadEvent.getSpan().setAttributes(attrs1);
    zeroLoadEvent.getSpan().setLinks(Arrays.asList(new SpanLink(), null, new SpanLink()));

    RumEvent invalidVitalEvent = baseEvent("  sess-001  ", "v2", 20_000L * TimeUtils.US_TO_MS);
    Map<String, Object> attrs2 = new HashMap<>();
    attrs2.put("span_type", "error");
    attrs2.put("view.id", "v2");
    attrs2.put("view.loading_time", "abc");
    attrs2.put("vital.metric", "cls");
    attrs2.put("vital.value", Double.NaN);
    attrs2.put("session.phase", "end");
    invalidVitalEvent.getSpan().setAttributes(attrs2);

    RumEvent negativeLoadEvent = baseEvent("  sess-001  ", "v2", 30_000L * TimeUtils.US_TO_MS);
    Map<String, Object> attrs3 = new HashMap<>();
    attrs3.put("span_type", "action");
    attrs3.put("view.loading_time", -1);
    attrs3.put("vital.metric", "cls");
    attrs3.put("vital.value", 0.0);
    negativeLoadEvent.getSpan().setAttributes(attrs3);

    // Act
    SessionInput input1 = SessionInput.from(zeroLoadEvent, 8);
    SessionInput input2 = SessionInput.from(invalidVitalEvent, 8);
    SessionInput input3 = SessionInput.from(negativeLoadEvent, 8);

    SessionAggregate aggregate = new SessionAggregate(8);
    SessionAggregator.add(aggregate, input1);
    SessionAggregator.add(aggregate, input2);
    SessionAggregator.add(aggregate, input3);

    // Assert
    assertThat(input1.sessionIdForKey()).isEqualTo("sess-001");
    assertThat(input1.getSessionId()).isEqualTo("  sess-001  ");
    assertThat(input1.getViewId()).isEqualTo("v1");
    assertThat(input1.getLoadingTimeUs()).isEqualTo(0L);
    assertThat(input2.getLoadingTimeUs()).isEqualTo(-1L);
    assertThat(input3.getLoadingTimeUs()).isEqualTo(-1L);

    assertThat(aggregate.getSessionId()).isEqualTo("  sess-001  ");
    assertThat(aggregate.getAppName()).isEqualTo("very-long-app-name");
    assertThat(aggregate.getServiceName()).isEqualTo("service-");
    assertThat(aggregate.getEnterUrlTemplate()).isEqualTo("/home/ve");
    assertThat(aggregate.getLoadTimeSampleCount()).isEqualTo(1);
    assertThat(aggregate.getTotalLoadTimeUs()).isEqualTo(0L);
    assertThat(aggregate.getMaxLcpUs()).isEqualTo(125_600L);
    assertThat(aggregate.getMaxCls()).isEqualTo(0.0);
    assertThat(aggregate.getTraceCount()).isEqualTo(2);
    assertThat(aggregate.getErrorCount()).isEqualTo(1);
    assertThat(aggregate.getActionCount()).isEqualTo(1);
    assertThat(aggregate.isNormalCloseSeen()).isTrue();
  }

  @Test
  void viewInputPreservesStartTimeFallbackVitalsAndLinks() {
    // Arrange
    RumEvent startEvent = baseEvent("sess-1", "view-1", 15_000L * TimeUtils.US_TO_MS);
    Map<String, Object> attrs1 = new HashMap<>();
    attrs1.put("span_type", "view");
    attrs1.put("view.id", "view-1");
    attrs1.put("view.phase", "start");
    attrs1.put("view.loading_time", "0");
    attrs1.put("vital.metric", "fcp");
    attrs1.put("vital.value", 0);
    startEvent.getSpan().setAttributes(attrs1);
    startEvent.getSpan().setLinks(Arrays.asList(new SpanLink()));

    RumEvent endEvent = baseEvent("sess-1", "view-1", 25_000L * TimeUtils.US_TO_MS);
    Map<String, Object> attrs2 = new HashMap<>();
    attrs2.put("span_type", "view");
    attrs2.put("view.id", "view-1");
    attrs2.put("view.phase", "end");
    attrs2.put("vital.metric", "cls");
    attrs2.put("vital.value", "0.18");
    endEvent.getSpan().setAttributes(attrs2);

    // Act
    ViewInput input1 = ViewInput.from(startEvent, 8);
    ViewInput input2 = ViewInput.from(endEvent, 8);
    ViewDocument doc = new ViewDocument();
    ViewAggregator.add(doc, input1, 8);
    ViewAggregator.add(doc, input2, 8);

    // Assert
    assertThat(input1.getViewStartTimeUs()).isEqualTo(15_000L * TimeUtils.US_TO_MS);
    assertThat(input1.getViewLoadingTimeUs()).isEqualTo(0L);
    assertThat(input1.getVitalKind()).isEqualTo(ViewInput.VITAL_FCP);
    assertThat(input2.getVitalKind()).isEqualTo(ViewInput.VITAL_CLS);

    assertThat(doc.getMinStartTime()).isEqualTo(15_000L * TimeUtils.US_TO_MS);
    assertThat(doc.getViewLoadingTime()).isEqualTo(0L);
    assertThat(doc.getFcp()).isEqualTo(0L);
    assertThat(doc.getCls()).isEqualTo(0.18);
    assertThat(doc.getTraceCount()).isEqualTo(1);
    assertThat(doc.isNormalCloseSeen()).isTrue();
    assertThat(doc.getAppName()).isEqualTo("very-long-app-name");
    assertThat(doc.getServiceName()).isEqualTo("service-");
  }

  @Test
  void outcomeInputMatchesCommonLabelsAndCopiesIndependently() {
    // Arrange
    RumEvent event = baseEvent("sess-1", "view-1", 12_345L * TimeUtils.US_TO_MS);
    Map<String, Object> attrs = new HashMap<>();
    attrs.put("span_type", "session");
    attrs.put("session.phase", "rotate");
    attrs.put("view.url_template", "/checkout");
    attrs.put("user_ext1", "vip");
    event.getSpan().setAttributes(attrs);

    String key = RumEntityKey.of(event.getSpan(), event.sessionIdForKey());

    // Act
    OutcomeInput input = OutcomeInput.from(event, key, "session", "session.phase", true, 512);
    MetricInputEvent expected = MetricInputEvent.commonLabels(event, 512);
    MetricInputEvent copy1 = input.toCommonLabels();
    MetricInputEvent copy2 = input.toCommonLabels();

    // Assert
    assertThat(input.getEntityKey()).isEqualTo(key);
    assertThat(input.getEventTimeMs()).isEqualTo(12_345L);
    assertThat(input.isStart()).isTrue();
    assertThat(input.isEnd()).isFalse();
    assertThat(input.isError()).isFalse();
    assertThat(copy1).isEqualTo(expected);
    assertThat(copy1).isNotSameAs(copy2);
  }

  private static void assertPurePojoSerializer(Class<?> clazz) {
    SerializerConfigImpl config = new SerializerConfigImpl();
    TypeInformation<?> typeInfo = TypeInformation.of(clazz);
    assertThat(typeInfo).isInstanceOf(PojoTypeInfo.class);
    TypeSerializer<?> serializer = typeInfo.createSerializer(config);
    assertThat(serializer).isInstanceOf(PojoSerializer.class);
    PojoTypeInfo<?> pojoTypeInfo = (PojoTypeInfo<?>) typeInfo;
    for (int i = 0; i < pojoTypeInfo.getArity(); i++) {
      PojoField field = pojoTypeInfo.getPojoFieldAt(i);
      TypeSerializer<?> fieldSerializer = field.getTypeInformation().createSerializer(config);
      assertThat(fieldSerializer)
          .as(
              "field %s.%s must not fall back to Kryo",
              clazz.getSimpleName(), field.getField().getName())
          .isNotInstanceOf(KryoSerializer.class);
    }
  }

  private static RumEvent baseEvent(String sessionId, String viewId, long eventTimeUs) {
    Resource resource = new Resource();
    resource.setServiceName("service-long-name");
    resource.setDeploymentEnvironmentName("production");

    Span span = new Span();
    span.setBkBizId(100);
    span.setAppName("very-long-app-name");
    span.setResource(resource);

    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setResource(resource);
    event.setSessionId(sessionId);
    event.setViewId(viewId);
    event.setEventTime(eventTimeUs);
    event.setEndTime(eventTimeUs + 1_000L);
    return event;
  }
}
