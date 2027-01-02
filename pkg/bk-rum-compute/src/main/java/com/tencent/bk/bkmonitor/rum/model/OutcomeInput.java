// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.model;

import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.Map;
import javax.annotation.Nullable;
import lombok.Data;
import lombok.NoArgsConstructor;

/**
 * 访问结果（Session / View Outcome）分支专用的极简强类型输入事件（全 Flink POJO，零 Kryo）。
 *
 * <p>仅携带分区键、事件时间毫秒、生命周期/错误标记及 17 个公共维度；在 {@code enableObjectReuse()}
 * 下通过 {@link #toCommonLabels()} 按需拷贝为独立 {@link MetricInputEvent} 写入状态，避免引用串数据。
 */
@Data
@NoArgsConstructor
public class OutcomeInput {

  private String entityKey = "";
  private long eventTimeMs;
  private boolean error;
  private boolean start;
  private boolean end;

  // ── 公共维度与页面路径（与 MetricInputEvent.commonLabels 完全一致）──
  @Nullable private Integer bkBizId;
  private String appName = "";
  private String serviceName = "";
  private String serviceVersion = "";
  private String envName = "";
  private String sdkName = "";
  private String sdkVersion = "";
  private String sdkLanguage = "";
  private String deviceType = "";
  private String userAgentName = "";
  private String userAgentVersion = "";
  private String userAgentOsName = "";
  private String networkConnectionType = "";
  private String networkEffectiveType = "";
  private String userExt1 = "";
  private String userExt2 = "";
  private String userExt3 = "";
  private String urlTemplate = "";

  /** 复用已提取的公共维度构造访问结果输入，避免同条事件重复解析 Resource 与 attributes。 */
  public static OutcomeInput fromCommon(
      RumEvent event,
      String entityKey,
      String scopeSpanType,
      String phaseKey,
      boolean acceptRotate,
      String normalizedSpanType,
      MetricInputEvent common) {
    OutcomeInput input = new OutcomeInput();
    input.entityKey = entityKey;
    input.eventTimeMs = event.getEventTime() / TimeUtils.US_TO_MS;

    Span span = event.getSpan();
    Map<String, Object> attrs = span == null ? null : span.getAttributes();
    String phase =
        scopeSpanType.equals(normalizedSpanType)
            ? SpanAttributes.getAttributeStringTrimmed(attrs, phaseKey)
            : null;
    input.error = "error".equals(normalizedSpanType);
    input.start = "start".equals(phase) || (acceptRotate && "rotate".equals(phase));
    input.end = "end".equals(phase);

    input.bkBizId = common.getBkBizId();
    input.appName = common.getAppName();
    input.serviceName = common.getServiceName();
    input.serviceVersion = common.getServiceVersion();
    input.envName = common.getEnvName();
    input.sdkName = common.getSdkName();
    input.sdkVersion = common.getSdkVersion();
    input.sdkLanguage = common.getSdkLanguage();
    input.deviceType = common.getDeviceType();
    input.userAgentName = common.getUserAgentName();
    input.userAgentVersion = common.getUserAgentVersion();
    input.userAgentOsName = common.getUserAgentOsName();
    input.networkConnectionType = common.getNetworkConnectionType();
    input.networkEffectiveType = common.getNetworkEffectiveType();
    input.userExt1 = common.getUserExt1();
    input.userExt2 = common.getUserExt2();
    input.userExt3 = common.getUserExt3();
    input.urlTemplate = common.getUrlTemplate();
    return input;
  }

  /**
   * 从只读 {@link RumEvent} 投影为访问结果输入。
   *
   * @param event 原始事件（只读）
   * @param entityKey 已编码的实体分区键（Session 或 View）
   * @param scopeSpanType 当前分支对应的实体类型（{@code "view"} 或 {@code "session"}）
   * @param phaseKey 生命周期属性键（{@code "view.phase"} 或 {@code "session.phase"}）
   * @param acceptRotate 是否将 {@code "rotate"} 视为新会话起点（仅 Session 分支为 {@code true}）
   * @param maxChars 展示维度最大字符数
   */
  public static OutcomeInput from(
      RumEvent event,
      String entityKey,
      String scopeSpanType,
      String phaseKey,
      boolean acceptRotate,
      int maxChars) {
    OutcomeInput input = new OutcomeInput();
    input.entityKey = entityKey;
    input.eventTimeMs = event.getEventTime() / TimeUtils.US_TO_MS;

    Span span = event.getSpan();
    Map<String, Object> attrs = span == null ? null : span.getAttributes();
    String type = event.normalizedSpanType();
    String phase =
        scopeSpanType.equals(type)
            ? SpanAttributes.getAttributeStringTrimmed(attrs, phaseKey)
            : null;
    input.error = "error".equals(type);
    input.start = "start".equals(phase) || (acceptRotate && "rotate".equals(phase));
    input.end = "end".equals(phase);

    Resource resource =
        event.getResource() != null
            ? event.getResource()
            : (span != null ? span.getResource() : null);
    if (span != null) {
      input.bkBizId = span.getBkBizId();
      input.appName = span.getAppName() == null ? "" : span.getAppName().trim();
    }
    if (resource != null) {
      input.serviceName = MetricInputEvent.boundTrimmed(resource.getServiceName(), maxChars);
      input.serviceVersion = MetricInputEvent.boundTrimmed(resource.getServiceVersion(), maxChars);
      input.envName =
          MetricInputEvent.boundTrimmed(resource.getDeploymentEnvironmentName(), maxChars);
      input.sdkName = MetricInputEvent.boundTrimmed(resource.getTelemetrySdkName(), maxChars);
      input.sdkVersion = MetricInputEvent.boundTrimmed(resource.getTelemetrySdkVersion(), maxChars);
      input.sdkLanguage =
          MetricInputEvent.boundTrimmed(resource.getTelemetrySdkLanguage(), maxChars);
      input.deviceType = MetricInputEvent.boundTrimmed(resource.getDeviceType(), maxChars);
      input.userAgentName = MetricInputEvent.boundTrimmed(resource.getUserAgentName(), maxChars);
      input.userAgentVersion =
          MetricInputEvent.boundTrimmed(resource.getUserAgentVersion(), maxChars);
      input.userAgentOsName =
          MetricInputEvent.boundTrimmed(resource.getUserAgentOsName(), maxChars);
    }
    if (attrs != null && !attrs.isEmpty()) {
      input.networkConnectionType =
          MetricInputEvent.boundTrimmed(
              firstNonEmpty(attrs, "network.connection.type", "network.connection_type"), maxChars);
      input.networkEffectiveType =
          MetricInputEvent.boundTrimmed(
              firstNonEmpty(attrs, "network.effective_type", "network.effective.type"), maxChars);
      input.userExt1 =
          MetricInputEvent.boundTrimmed(firstNonEmpty(attrs, "user.ext1", "user_ext1"), maxChars);
      input.userExt2 =
          MetricInputEvent.boundTrimmed(firstNonEmpty(attrs, "user.ext2", "user_ext2"), maxChars);
      input.userExt3 =
          MetricInputEvent.boundTrimmed(firstNonEmpty(attrs, "user.ext3", "user_ext3"), maxChars);
      input.urlTemplate =
          MetricInputEvent.boundTrimmed(
              firstNonEmpty(attrs, "view.url_template", "url_template"), maxChars);
    }
    return input;
  }

  @Nullable
  private static String firstNonEmpty(Map<String, Object> attrs, String primary, String fallback) {
    String value = SpanAttributes.getAttributeStringTrimmed(attrs, primary);
    if (value != null && !value.isEmpty()) {
      return value;
    }
    return SpanAttributes.getAttributeStringTrimmed(attrs, fallback);
  }

  /** 构造独立的 {@link MetricInputEvent} 公共维度副本，供状态持久化与下游窗口聚合使用。 */
  public MetricInputEvent toCommonLabels() {
    MetricInputEvent labels = new MetricInputEvent();
    labels.setBkBizId(bkBizId);
    labels.setAppName(appName);
    labels.setServiceName(serviceName);
    labels.setServiceVersion(serviceVersion);
    labels.setEnvName(envName);
    labels.setSdkName(sdkName);
    labels.setSdkVersion(sdkVersion);
    labels.setSdkLanguage(sdkLanguage);
    labels.setDeviceType(deviceType);
    labels.setUserAgentName(userAgentName);
    labels.setUserAgentVersion(userAgentVersion);
    labels.setUserAgentOsName(userAgentOsName);
    labels.setNetworkConnectionType(networkConnectionType);
    labels.setNetworkEffectiveType(networkEffectiveType);
    labels.setUserExt1(userExt1);
    labels.setUserExt2(userExt2);
    labels.setUserExt3(userExt3);
    labels.setUrlTemplate(urlTemplate);
    return labels;
  }
}
