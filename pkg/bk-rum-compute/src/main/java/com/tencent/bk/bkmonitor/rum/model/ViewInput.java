// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.model;

import com.tencent.bk.bkmonitor.rum.aggregation.RumEventClassification;
import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.Map;
import javax.annotation.Nullable;
import lombok.Data;
import lombok.NoArgsConstructor;

/**
 * View 窗口分支专用的扁平强类型输入事件（全 Flink POJO，无动态 Map/List，避免 Kryo 序列化）。
 *
 * <p>在 {@code keyBy} Shuffle 前从只读 {@link RumEvent} 一次性提取 View 聚合所需的全部字段、
 * Web Vitals 样本、事件分类位图与关联链接数；展示类字段已在提取阶段按 {@code maxStringChars}
 * 截断，路由身份（{@code sessionId} / {@code appName} / {@code bkBizId} / {@code viewId}）保持完整。
 */
@Data
@NoArgsConstructor
public class ViewInput {

  public static final byte VITAL_NONE = 0;
  public static final byte VITAL_FCP = 1;
  public static final byte VITAL_TTFB = 2;
  public static final byte VITAL_CLS = 3;
  public static final byte VITAL_INP = 4;
  public static final byte VITAL_LCP = 5;

  // ── 路由身份（不截断）──
  @Nullable private String sessionId;
  @Nullable private String appName;
  @Nullable private Integer bkBizId;
  private String viewId = "";

  // ── 事件时间（微秒）──
  private long eventTime;
  private long endTime;

  // ── Resource 展示维度（保留原非空字符串语义并按 maxStringChars 截断）──
  @Nullable private String serviceName;
  @Nullable private String serviceVersion;
  @Nullable private String environment;
  @Nullable private String sdkName;
  @Nullable private String sdkLang;
  @Nullable private String sdkVersion;
  @Nullable private String browser;
  @Nullable private String browserVersion;
  @Nullable private String os;
  @Nullable private String deviceType;

  // ── Attribute 展示维度（已 trim 并按 maxStringChars 截断）──
  @Nullable private String userId;
  @Nullable private String userExt1;
  @Nullable private String userExt2;
  @Nullable private String userExt3;
  @Nullable private String networkType;
  @Nullable private String viewName;
  @Nullable private String urlTemplate;
  @Nullable private String previousUrlTemplate;
  @Nullable private String viewLoadingType;
  @Nullable private String viewLoadingTimeSource;
  @Nullable private String viewEndReason;

  // ── View 数值与开始时间 ──
  @Nullable private Long viewVersion;
  /** View 加载耗时（微秒）；{@code -1L} 表示缺失或非法。 */
  private long viewLoadingTimeUs = -1L;
  /** View 候选开始时间（微秒）；{@code 0L} 表示本事件不提供开始时间。 */
  private long viewStartTimeUs;

  // ── Web Vitals 单样本编码（无装箱）──
  private byte vitalKind = VITAL_NONE;
  private long vitalMicros = -1L;
  private double vitalCls = -1D;

  // ── 分类、链接数与生命周期 ──
  private int classification;
  private int linkCount;
  private boolean viewEnd;

  /** 从只读 {@link RumEvent} 投影出 View 窗口输入，不修改入参，满足 {@code enableObjectReuse} 约束。 */
  public static ViewInput from(RumEvent event, int maxStringChars) {
    ViewInput input = new ViewInput();
    Span span = event.getSpan();
    Map<String, Object> attrs = span == null ? null : span.getAttributes();
    Resource resource =
        event.getResource() != null
            ? event.getResource()
            : (span == null ? null : span.getResource());

    input.sessionId = event.getSessionId();
    if (span != null) {
      input.appName = span.getAppName();
      input.bkBizId = span.getBkBizId();
    }
    input.viewId = event.viewId();
    input.eventTime = event.getEventTime();
    input.endTime = event.getEndTime();

    if (resource != null) {
      input.serviceName = boundNonBlankUntrimmed(resource.getServiceName(), maxStringChars);
      input.serviceVersion = boundNonBlankUntrimmed(resource.getServiceVersion(), maxStringChars);
      input.environment =
          boundNonBlankUntrimmed(resource.getDeploymentEnvironmentName(), maxStringChars);
      input.sdkName = boundNonBlankUntrimmed(resource.getTelemetrySdkName(), maxStringChars);
      input.sdkLang = boundNonBlankUntrimmed(resource.getTelemetrySdkLanguage(), maxStringChars);
      input.sdkVersion = boundNonBlankUntrimmed(resource.getTelemetrySdkVersion(), maxStringChars);
      input.browser = boundNonBlankUntrimmed(resource.getUserAgentName(), maxStringChars);
      input.browserVersion = boundNonBlankUntrimmed(resource.getUserAgentVersion(), maxStringChars);
      input.os = boundNonBlankUntrimmed(resource.getUserAgentOsName(), maxStringChars);
      input.deviceType = boundNonBlankUntrimmed(resource.getDeviceType(), maxStringChars);
    }

    if (attrs != null && !attrs.isEmpty()) {
      input.userId = truncate(SessionInput.attrText(attrs, "user.id"), maxStringChars);
      input.userExt1 =
          truncate(SessionInput.firstAttrText(attrs, "user.ext1", "user_ext1"), maxStringChars);
      input.userExt2 =
          truncate(SessionInput.firstAttrText(attrs, "user.ext2", "user_ext2"), maxStringChars);
      input.userExt3 =
          truncate(SessionInput.firstAttrText(attrs, "user.ext3", "user_ext3"), maxStringChars);
      input.networkType =
          truncate(SessionInput.attrText(attrs, "network.effective_type"), maxStringChars);
      input.viewName = truncate(SessionInput.attrText(attrs, "view.name"), maxStringChars);
      input.urlTemplate =
          truncate(SessionInput.attrText(attrs, "view.url_template"), maxStringChars);
      input.previousUrlTemplate =
          truncate(SessionInput.attrText(attrs, "view.previous_url_template"), maxStringChars);
      input.viewLoadingType =
          truncate(SessionInput.attrText(attrs, "view.loading_type"), maxStringChars);
      input.viewLoadingTimeSource =
          truncate(SessionInput.attrText(attrs, "view.loading_time_source"), maxStringChars);
      input.viewEndReason =
          truncate(SessionInput.attrText(attrs, "view.end_reason"), maxStringChars);

      input.viewVersion = SpanAttributes.getAttributeLong(attrs, "view.version");

      Double loadingTimeMs = SessionInput.parseDouble(attrs, "view.loading_time");
      if (loadingTimeMs != null && Double.isFinite(loadingTimeMs) && loadingTimeMs >= 0D) {
        input.viewLoadingTimeUs = TimeUtils.millisecondsToMicros(loadingTimeMs);
      }

      String viewPhase = SpanAttributes.getAttributeStringTrimmed(attrs, "view.phase");
      Long startedAt = SpanAttributes.getAttributeLong(attrs, "view.started_at");
      if (startedAt != null && startedAt > 0L) {
        long normalized = TimeUtils.normalizeEpochMicros(startedAt);
        if (normalized > 0L) {
          input.viewStartTimeUs = normalized;
        }
      } else if ("start".equals(viewPhase) && event.getEventTime() > 0L) {
        input.viewStartTimeUs = event.getEventTime();
      }
      input.viewEnd = "end".equals(viewPhase);

      populateVital(input, attrs);
    }

    input.classification = RumEventClassification.classify(event, attrs);
    input.linkCount = SessionInput.countLinks(span);
    return input;
  }

  private static void populateVital(ViewInput input, Map<String, Object> attrs) {
    String metric =
        SpanAttributes.normalizeKey(SpanAttributes.getAttributeString(attrs, "vital.metric"));
    byte kind = resolveVitalKind(metric);
    if (kind == VITAL_NONE) {
      return;
    }
    Double value = SessionInput.parseDouble(attrs, "vital.value");
    if (value == null || !Double.isFinite(value) || value < 0D) {
      return;
    }
    input.vitalKind = kind;
    if (kind == VITAL_CLS) {
      input.vitalCls = value;
    } else {
      input.vitalMicros = TimeUtils.millisecondsToMicros(value);
    }
  }

  private static byte resolveVitalKind(String metric) {
    switch (metric) {
      case "fcp":
        return VITAL_FCP;
      case "ttfb":
        return VITAL_TTFB;
      case "cls":
        return VITAL_CLS;
      case "inp":
        return VITAL_INP;
      case "lcp":
        return VITAL_LCP;
      default:
        return VITAL_NONE;
    }
  }

  /** 与 ViewAggregator 原有语义一致：仅空白串视为缺失，非空时保留原值并按上限截断。 */
  @Nullable
  private static String boundNonBlankUntrimmed(@Nullable String value, int maxChars) {
    if (value == null || value.trim().isEmpty()) {
      return null;
    }
    return truncate(value, maxChars);
  }

  @Nullable
  private static String truncate(@Nullable String value, int maxChars) {
    if (value == null || maxChars <= 0 || value.length() <= maxChars) {
      return value;
    }
    return value.substring(0, maxChars);
  }
}
