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

    MetricInputEvent labels = MetricInputEvent.commonLabels(event, maxChars);
    input.bkBizId = labels.getBkBizId();
    input.appName = labels.getAppName();
    input.serviceName = labels.getServiceName();
    input.serviceVersion = labels.getServiceVersion();
    input.envName = labels.getEnvName();
    input.sdkName = labels.getSdkName();
    input.sdkVersion = labels.getSdkVersion();
    input.sdkLanguage = labels.getSdkLanguage();
    input.deviceType = labels.getDeviceType();
    input.userAgentName = labels.getUserAgentName();
    input.userAgentVersion = labels.getUserAgentVersion();
    input.userAgentOsName = labels.getUserAgentOsName();
    input.networkConnectionType = labels.getNetworkConnectionType();
    input.networkEffectiveType = labels.getNetworkEffectiveType();
    input.userExt1 = labels.getUserExt1();
    input.userExt2 = labels.getUserExt2();
    input.userExt3 = labels.getUserExt3();
    input.urlTemplate = labels.getUrlTemplate();
    return input;
  }

  /** 构造独立的 {@link MetricInputEvent} 公共维度副本，供状态持久化与下游 SQL 发射使用。 */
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
