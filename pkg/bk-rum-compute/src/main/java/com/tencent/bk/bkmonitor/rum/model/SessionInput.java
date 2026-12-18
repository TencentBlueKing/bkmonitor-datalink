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
import java.util.List;
import java.util.Map;
import javax.annotation.Nullable;
import lombok.Data;
import lombok.NoArgsConstructor;

/**
 * Session 窗口分支专用的扁平强类型输入事件（全 Flink POJO，无动态 Map/List，避免 Kryo 序列化）。
 *
 * <p>在 {@code keyBy} Shuffle 前从只读 {@link RumEvent} 一次性提取 Session 聚合所需的全部字段、
 * 事件分类位图与关联链接数；展示类字段已在提取阶段按 {@code maxStringChars} 截断，路由身份
 * （{@code sessionId} / {@code appName} / {@code bkBizId}）保持完整。
 */
@Data
@NoArgsConstructor
public class SessionInput {

  // ── 路由身份（不截断）──
  @Nullable private String sessionId;
  @Nullable private String trimmedSessionId;
  @Nullable private String appName;
  @Nullable private Integer bkBizId;
  private String viewId = "";

  // ── 事件时间（微秒）──
  private long eventTime;
  private long endTime;

  // ── 展示维度（已按 maxStringChars 截断，缺失为 null）──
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
  @Nullable private String userId;
  @Nullable private String userExt1;
  @Nullable private String userExt2;
  @Nullable private String userExt3;
  @Nullable private String networkEffectiveType;
  @Nullable private String viewUrlTemplate;

  // ── 体验指标（-1 表示缺失或非法，>= 0 表示有效，避免装箱与 0 值混淆）──
  private long loadingTimeUs = -1L;
  private long lcpUs = -1L;
  private long inpUs = -1L;
  private double cls = -1D;

  // ── 分类、链接数与生命周期 ──
  private int classification;
  private int linkCount;
  private boolean sessionEnd;

  /** 与 {@link RumEvent#sessionIdForKey()} 保持完全一致的会话分区键片段。 */
  public String sessionIdForKey() {
    if (trimmedSessionId != null) {
      return trimmedSessionId;
    }
    return sessionId == null ? "" : sessionId;
  }

  /** 从只读 {@link RumEvent} 投影出 Session 窗口输入，不修改入参，满足 {@code enableObjectReuse} 约束。 */
  public static SessionInput from(RumEvent event, int maxStringChars) {
    SessionInput input = new SessionInput();
    Span span = event.getSpan();
    Map<String, Object> attrs = span == null ? null : span.getAttributes();
    Resource resource =
        event.getResource() != null
            ? event.getResource()
            : (span == null ? null : span.getResource());

    input.sessionId = event.getSessionId();
    input.trimmedSessionId = event.getTrimmedSessionId();
    if (span != null) {
      input.appName = span.getAppName();
      input.bkBizId = span.getBkBizId();
    }
    input.viewId = event.viewId();
    input.eventTime = event.getEventTime();
    input.endTime = event.getEndTime();

    if (resource != null) {
      input.serviceName = boundTrimmed(resource.getServiceName(), maxStringChars);
      input.serviceVersion = boundTrimmed(resource.getServiceVersion(), maxStringChars);
      input.environment = boundTrimmed(resource.getDeploymentEnvironmentName(), maxStringChars);
      input.sdkName = boundTrimmed(resource.getTelemetrySdkName(), maxStringChars);
      input.sdkLang = boundTrimmed(resource.getTelemetrySdkLanguage(), maxStringChars);
      input.sdkVersion = boundTrimmed(resource.getTelemetrySdkVersion(), maxStringChars);
      input.browser = boundTrimmed(resource.getUserAgentName(), maxStringChars);
      input.browserVersion = boundTrimmed(resource.getUserAgentVersion(), maxStringChars);
      input.os = boundTrimmed(resource.getUserAgentOsName(), maxStringChars);
      input.deviceType = boundTrimmed(resource.getDeviceType(), maxStringChars);
    }

    if (attrs != null && !attrs.isEmpty()) {
      input.userId = boundTrimmed(attrText(attrs, "user.id"), maxStringChars);
      input.userExt1 = boundTrimmed(firstAttrText(attrs, "user.ext1", "user_ext1"), maxStringChars);
      input.userExt2 = boundTrimmed(firstAttrText(attrs, "user.ext2", "user_ext2"), maxStringChars);
      input.userExt3 = boundTrimmed(firstAttrText(attrs, "user.ext3", "user_ext3"), maxStringChars);
      input.networkEffectiveType =
          boundTrimmed(attrText(attrs, "network.effective_type"), maxStringChars);
      input.viewUrlTemplate = boundTrimmed(attrText(attrs, "view.url_template"), maxStringChars);

      Double loadingTimeMs = parseDouble(attrs, "view.loading_time");
      if (loadingTimeMs != null && Double.isFinite(loadingTimeMs) && loadingTimeMs >= 0D) {
        input.loadingTimeUs = millisecondsToMicros(loadingTimeMs);
      }

      String metric =
          SpanAttributes.normalizeKey(
              SpanAttributes.getAttributeStringTrimmed(attrs, "vital.metric"));
      if ("lcp".equals(metric) || "inp".equals(metric) || "cls".equals(metric)) {
        Double value = parseDouble(attrs, "vital.value");
        if (value != null && Double.isFinite(value) && value >= 0D) {
          if ("lcp".equals(metric)) {
            input.lcpUs = millisecondsToMicros(value);
          } else if ("inp".equals(metric)) {
            input.inpUs = millisecondsToMicros(value);
          } else {
            input.cls = value;
          }
        }
      }

      input.sessionEnd = "end".equals(attrText(attrs, "session.phase"));
    }

    input.classification = RumEventClassification.classify(event, attrs);
    input.linkCount = countLinks(span);
    return input;
  }

  static int countLinks(@Nullable Span span) {
    if (span == null) {
      return 0;
    }
    List<SpanLink> links = span.getLinks();
    if (links == null) {
      return 0;
    }
    int count = 0;
    for (SpanLink link : links) {
      if (link != null) {
        count++;
      }
    }
    return count;
  }

  @Nullable
  static String attrText(@Nullable Map<String, Object> attrs, String key) {
    if (attrs == null) {
      return null;
    }
    Object value = attrs.get(key);
    if (value == null) {
      return null;
    }
    String trimmed = String.valueOf(value).trim();
    return trimmed.isEmpty() ? null : trimmed;
  }

  @Nullable
  static String firstAttrText(
      @Nullable Map<String, Object> attrs, String primaryKey, String fallbackKey) {
    String primary = attrText(attrs, primaryKey);
    return primary != null ? primary : attrText(attrs, fallbackKey);
  }

  @Nullable
  static Double parseDouble(@Nullable Map<String, Object> attrs, String key) {
    Object value = attrs == null ? null : attrs.get(key);
    if (value instanceof Number) {
      return ((Number) value).doubleValue();
    }
    if (value == null) {
      return null;
    }
    try {
      return Double.parseDouble(value.toString().trim());
    } catch (NumberFormatException ignored) {
      return null;
    }
  }

  @Nullable
  private static String boundTrimmed(@Nullable String value, int maxChars) {
    if (value == null) {
      return null;
    }
    String trimmed = value.trim();
    if (trimmed.isEmpty()) {
      return null;
    }
    if (maxChars <= 0 || trimmed.length() <= maxChars) {
      return trimmed;
    }
    return trimmed.substring(0, maxChars);
  }

  private static long millisecondsToMicros(double value) {
    double micros = value * TimeUtils.MS_TO_US;
    return micros >= Long.MAX_VALUE ? Long.MAX_VALUE : Math.round(micros);
  }
}
