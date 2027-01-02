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
import java.util.List;
import java.util.Locale;
import java.util.Map;
import java.util.Set;
import javax.annotation.Nullable;
import lombok.Data;
import lombok.NoArgsConstructor;

/**
 * 供 DataStream 指标统计分支使用的扁平化 RUM 事件模型。
 *
 * <p>仅保留指标聚合实际使用的维度与数值列；展示类维度在拍平阶段即按 {@code maxStringChars} 截断，
 * 避免异常超长字符串进入窗口分组 Key 与状态；缺失的展示维度统一归一化为 {@code ""}。
 */
@Data
@NoArgsConstructor
public class MetricInputEvent {

  public static final int DEFAULT_MAX_STRING_CHARS = 512;
  public static final String RESOURCE_TYPE_API = "api";
  public static final String RESOURCE_TYPE_STATIC = "static";
  public static final String CODE_TYPE_SUCCESS = "success";
  public static final String CODE_TYPE_EXCEPTION = "exception";

  private static final int OTEL_ERROR_STATUS_CODE = 2;
  private static final double US_PER_SECOND = 1_000_000.0;
  // 按顺序选取首个非空 URL 判断静态后缀。只有 url.template 可用作目标路径标签。
  private static final String[] RESOURCE_URL_KEYS = {
    "url.template", "url.path", "url.full", "http.url"
  };

  private static final Set<String> STATIC_RESOURCE_EXTENSIONS =
      Set.of(
          "js", "mjs", "css",
          "png", "jpg", "jpeg", "gif", "svg", "webp", "avif", "ico",
          "woff", "woff2", "ttf", "otf", "eot",
          "mp3", "mp4", "webm", "ogg",
          "wasm");

  private static final String EXCEPTION_TYPE = "exception.type";
  // 仅参与分钟 UV 去重，不截断、不输出为标签。匿名访问用 null，由 PvUvAggregate 跳过。
  @Nullable private String userId;
  private String spanType = "";
  // 首个 exception 事件的异常类型，例如 TypeError。
  private String errorType = "";
  // 错误的采集来源，例如 window.error，取自 error.source。
  private String errorSource = "";

  // ---- 公共维度与页面路径 ----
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
  // 三个预留维度分别优先读取 user.ext1～3，缺失或空白时读取对应的 user_ext1～3。
  private String userExt1 = "";
  private String userExt2 = "";
  private String userExt3 = "";
  // 发起访问的页面路径模板，与下方请求目标路径区分。
  private String urlTemplate = "";

  // ---- API 请求 / 静态资源维度 ----
  private String targetUrlTemplate = "";
  // 分类结果为 api 或 static，原始 resource.type 还可用于补齐发起类型。
  private String resourceType = "";
  private String httpRequestMethod = "";
  private String initiatorType = "";
  // 综合 HTTP 状态码和请求完成情况判定 success 或 exception，超时归入 exception。
  private String codeType = "";
  // 原始 HTTP 状态码的字符串形式，缺失时为空。
  private String code = "";

  // ---- 数值样本列（缺失时为 null，避免污染 Histogram 统计）----
  @Nullable private Double durationSeconds;
  // 解压后的响应体大小取 resource.size，实际传输大小取 resource.transfer_size。
  @Nullable private Double responseSizeBytes;
  @Nullable private Double transferSizeBytes;

  /** 从 {@link RumEvent} 只读构造扁平事件（默认截断上限 512 字符）。 */
  public static MetricInputEvent from(RumEvent event) {
    return from(event, DEFAULT_MAX_STRING_CHARS);
  }

  /** 从 {@link RumEvent} 只读构造扁平事件（不修改入参，满足 {@code enableObjectReuse} 约束）。 */
  public static MetricInputEvent from(RumEvent event, int maxStringChars) {
    Span span = event.getSpan();
    Map<String, Object> rawAttrs = span != null ? span.getAttributes() : null;
    return buildFlat(event, span, rawAttrs, resolveSpanType(event, span), maxStringChars, true);
  }

  /** 仅返回具备有效时间及租户的资源事件。 */
  @Nullable
  public static MetricInputEvent fromEligibleResource(@Nullable RumEvent event, int maxStringChars) {
    MetricInputEvent flat = fromEligibleEvent(event, maxStringChars);
    return flat != null && "resource".equals(flat.spanType) ? flat : null;
  }

  /** 只接收有效租户下的资源、错误和页面开始事件。更新与结束快照不产生访问。 */
  @Nullable
  public static MetricInputEvent fromEligibleEvent(@Nullable RumEvent event, int maxStringChars) {
    if (event == null || event.getEventTime() <= 0L) {
      return null;
    }
    Span span = event.getSpan();
    if (span == null || span.getBkBizId() == null) {
      return null;
    }
    String appName = span.getAppName();
    if (appName == null || appName.trim().isEmpty()) {
      return null;
    }
    Map<String, Object> rawAttrs = span.getAttributes();
    String type = resolveSpanType(event, span);
    if ("view".equals(type)) {
      if (!"start".equals(SpanAttributes.getAttributeStringTrimmed(rawAttrs, "view.phase"))
          || event.viewId().isEmpty()) {
        return null;
      }
    } else if (!"resource".equals(type) && !"error".equals(type)) {
      return null;
    }
    return buildFlat(event, span, rawAttrs, type, maxStringChars, "resource".equals(type));
  }

  /** 只复制 18 个公共维度引用，用于多路侧输出隔离（避免 enableObjectReuse 下共享可变对象）。 */
  public MetricInputEvent copyCommonLabels() {
    MetricInputEvent copy = new MetricInputEvent();
    copy.bkBizId = bkBizId;
    copy.appName = appName;
    copy.serviceName = serviceName;
    copy.serviceVersion = serviceVersion;
    copy.envName = envName;
    copy.sdkName = sdkName;
    copy.sdkVersion = sdkVersion;
    copy.sdkLanguage = sdkLanguage;
    copy.deviceType = deviceType;
    copy.userAgentName = userAgentName;
    copy.userAgentVersion = userAgentVersion;
    copy.userAgentOsName = userAgentOsName;
    copy.networkConnectionType = networkConnectionType;
    copy.networkEffectiveType = networkEffectiveType;
    copy.userExt1 = userExt1;
    copy.userExt2 = userExt2;
    copy.userExt3 = userExt3;
    copy.urlTemplate = urlTemplate;
    return copy;
  }

  /**
   * 基于已提取的公共维度填充资源/错误/页面开始专属字段，避免同条事件在多路分流中重复提取公共维度。
   */
  public static MetricInputEvent enrichEligibleEvent(
      RumEvent event,
      @Nullable Span span,
      @Nullable Map<String, Object> rawAttrs,
      String type,
      int maxStringChars,
      MetricInputEvent target) {
    return populateEventFields(event, span, rawAttrs, type, maxStringChars, "resource".equals(type), target);
  }

  private static MetricInputEvent buildFlat(
      RumEvent event,
      @Nullable Span span,
      @Nullable Map<String, Object> rawAttrs,
      String type,
      int maxStringChars,
      boolean includeResourceFields) {
    MetricInputEvent flat = commonLabels(event, span, rawAttrs, maxStringChars);
    return populateEventFields(event, span, rawAttrs, type, maxStringChars, includeResourceFields, flat);
  }

  private static MetricInputEvent populateEventFields(
      RumEvent event,
      @Nullable Span span,
      @Nullable Map<String, Object> rawAttrs,
      String type,
      int maxStringChars,
      boolean includeResourceFields,
      MetricInputEvent flat) {
    flat.spanType = type;
    if ("view".equals(type)) {
      String userId = SpanAttributes.getAttributeStringTrimmed(rawAttrs, "user.id");
      flat.userId = userId == null || userId.isEmpty() ? null : userId;
    } else if ("error".equals(type)) {
      flat.errorSource =
          boundTrimmed(
              SpanAttributes.getAttributeString(rawAttrs, "error.source"), maxStringChars);
      flat.errorType = exceptionType(span == null ? null : span.getEvents(), maxStringChars);
    }
    if (includeResourceFields) {
      flat.durationSeconds = computeDurationSeconds(event, span);
      flat.populateResourceAttributes(rawAttrs, maxStringChars);
    }
    if ("resource".equals(type)) {
      String rawResourceType =
          SpanAttributes.normalizeKey(
              SpanAttributes.getAttributeStringTrimmed(rawAttrs, "resource.type"));
      flat.resourceType = classifyResourceType(rawResourceType, resolveResourceUrl(rawAttrs));
      flat.codeType = classifyCodeType(flat.code, extractStatusCode(event, span), rawAttrs);
    }
    return flat;
  }

  /** 只取首条 exception，兼容清洗后的属性映射和 SDK 的 OTLP KeyValue 列表。 */
  private static String exceptionType(@Nullable List<Object> events, int maxChars) {
    if (events == null) {
      return "";
    }
    for (Object item : events) {
      if (!(item instanceof Map)) {
        continue;
      }
      Map<?, ?> event = (Map<?, ?>) item;
      if (!"exception".equals(event.get("name"))) {
        continue;
      }
      Object attrs = event.get("attributes");
      Object type =
          attrs instanceof List
              ? otlpExceptionType((List<?>) attrs)
              : attrs instanceof Map ? ((Map<?, ?>) attrs).get(EXCEPTION_TYPE) : null;
      return type instanceof String ? boundTrimmed((String) type, maxChars) : "";
    }
    return "";
  }

  @Nullable
  private static Object otlpExceptionType(List<?> attributes) {
    for (Object item : attributes) {
      if (!(item instanceof Map)) {
        continue;
      }
      Map<?, ?> attribute = (Map<?, ?>) item;
      if (EXCEPTION_TYPE.equals(attribute.get("key"))) {
        Object value = attribute.get("value");
        return value instanceof Map ? ((Map<?, ?>) value).get("stringValue") : null;
      }
    }
    return null;
  }

  /** 仅复制公共维度和页面路径，供按实体聚合的指标保存分组。 */
  public static MetricInputEvent commonLabels(RumEvent event, int maxChars) {
    return commonLabels(event, event.getSpan(), event.getSpan().getAttributes(), maxChars);
  }

  private static MetricInputEvent commonLabels(
      RumEvent event,
      @Nullable Span span,
      @Nullable Map<String, Object> rawAttrs,
      int maxStringChars) {
    MetricInputEvent flat = new MetricInputEvent();
    Resource resource =
        event.getResource() != null
            ? event.getResource()
            : (span != null ? span.getResource() : null);

    if (span != null) {
      flat.bkBizId = span.getBkBizId();
      // app_name 为业务路由维度，不截断。
      flat.appName = nonNullTrimmed(span.getAppName());
    }
    flat.populateResource(resource, maxStringChars);
    flat.populateAttributes(rawAttrs, maxStringChars);
    return flat;
  }

  private void populateResource(@Nullable Resource resource, int maxChars) {
    if (resource == null) {
      return;
    }
    this.serviceName = boundTrimmed(resource.getServiceName(), maxChars);
    this.serviceVersion = boundTrimmed(resource.getServiceVersion(), maxChars);
    this.envName = boundTrimmed(resource.getDeploymentEnvironmentName(), maxChars);
    this.sdkName = boundTrimmed(resource.getTelemetrySdkName(), maxChars);
    this.sdkVersion = boundTrimmed(resource.getTelemetrySdkVersion(), maxChars);
    this.sdkLanguage = boundTrimmed(resource.getTelemetrySdkLanguage(), maxChars);
    this.deviceType = boundTrimmed(resource.getDeviceType(), maxChars);
    this.userAgentName = boundTrimmed(resource.getUserAgentName(), maxChars);
    this.userAgentVersion = boundTrimmed(resource.getUserAgentVersion(), maxChars);
    this.userAgentOsName = boundTrimmed(resource.getUserAgentOsName(), maxChars);
  }

  private void populateAttributes(@Nullable Map<String, Object> rawAttrs, int maxChars) {
    if (rawAttrs == null || rawAttrs.isEmpty()) {
      return;
    }
    this.networkConnectionType =
        firstAttrBounded(rawAttrs, "network.connection.type", "network.connection_type", maxChars);
    this.networkEffectiveType =
        firstAttrBounded(rawAttrs, "network.effective_type", "network.effective.type", maxChars);
    this.userExt1 = firstAttrBounded(rawAttrs, "user.ext1", "user_ext1", maxChars);
    this.userExt2 = firstAttrBounded(rawAttrs, "user.ext2", "user_ext2", maxChars);
    this.userExt3 = firstAttrBounded(rawAttrs, "user.ext3", "user_ext3", maxChars);
    this.urlTemplate = firstAttrBounded(rawAttrs, "view.url_template", "url_template", maxChars);

  }

  private void populateResourceAttributes(@Nullable Map<String, Object> rawAttrs, int maxChars) {
    if (rawAttrs == null || rawAttrs.isEmpty()) {
      return;
    }
    this.targetUrlTemplate = firstAttrBounded(rawAttrs, "url.template", null, maxChars);
    this.httpRequestMethod = firstAttrBounded(rawAttrs, "http.request.method", null, maxChars);
    this.initiatorType =
        firstAttrBounded(rawAttrs, "resource.initiator_type", "resource.type", maxChars);
    this.code = firstAttrBounded(rawAttrs, "http.response.status_code", null, maxChars);
    this.responseSizeBytes = parseNonNegativeDouble(rawAttrs.get("resource.size"));
    this.transferSizeBytes = parseNonNegativeDouble(rawAttrs.get("resource.transfer_size"));
  }

  @Nullable
  private static Integer extractStatusCode(RumEvent event, @Nullable Span span) {
    if (event.getStatus() != null && event.getStatus().getCode() != null) {
      return event.getStatus().getCode();
    }
    if (span != null && span.getStatus() != null) {
      return span.getStatus().getCode();
    }
    return null;
  }

  /**
   * 按 {@code (span.end_time - span.start_time) / 1_000_000} 计算耗时（秒）；若 span 起止时间缺失，
   * 回退到归一化后的 {@code (event.endTime - event.eventTime) / 1_000_000}。
   */
  @Nullable
  static Double computeDurationSeconds(RumEvent event, @Nullable Span span) {
    if (span != null
        && span.getStartTime() != null
        && span.getEndTime() != null
        && span.getStartTime() > 0L
        && span.getEndTime() >= span.getStartTime()) {
      return (span.getEndTime() - span.getStartTime()) / US_PER_SECOND;
    }
    if (event.getEventTime() > 0L && event.getEndTime() >= event.getEventTime()) {
      return (event.getEndTime() - event.getEventTime()) / US_PER_SECOND;
    }
    return null;
  }

  /**
   * 仅针对 resource Span 归类资源类型：fetch / xhr 且 URL 路径未命中静态后缀时归入 {@code api}（含 {@code
   * .json}、无后缀或 URL 缺失），其余归入 {@code static}。
   */
  static String classifyResourceType(String normalizedResourceType, @Nullable String url) {
    boolean isFetchOrXhr =
        "fetch".equals(normalizedResourceType) || "xhr".equals(normalizedResourceType);
    return isFetchOrXhr && !hasStaticResourceExtension(url)
        ? RESOURCE_TYPE_API
        : RESOURCE_TYPE_STATIC;
  }

  /** 取路径最后一段的扩展名，忽略大小写、查询参数和片段。 */
  static boolean hasStaticResourceExtension(@Nullable String url) {
    if (url == null) {
      return false;
    }
    String trimmed = url.trim();
    if (trimmed.isEmpty()) {
      return false;
    }
    String path = stripQueryAndFragment(trimmed);
    int schemeIdx = path.indexOf("://");
    if (schemeIdx >= 0) {
      int pathStart = path.indexOf('/', schemeIdx + 3);
      if (pathStart < 0) {
        return false;
      }
      path = path.substring(pathStart);
    }
    int lastSlash = path.lastIndexOf('/');
    String lastSegment = lastSlash >= 0 ? path.substring(lastSlash + 1) : path;
    int lastDot = lastSegment.lastIndexOf('.');
    if (lastDot < 0 || lastDot == lastSegment.length() - 1) {
      return false;
    }
    String ext = lastSegment.substring(lastDot + 1).toLowerCase(Locale.ROOT);
    return STATIC_RESOURCE_EXTENSIONS.contains(ext);
  }

  /**
   * 仅针对 resource Span 判定返回码类型：HTTP 100–399 且请求正常完成为 {@code success}，其余为 {@code exception}。
   */
  static String classifyCodeType(
      @Nullable String rawCode,
      @Nullable Integer spanStatusCode,
      @Nullable Map<String, Object> attrs) {
    if (spanStatusCode != null && spanStatusCode == OTEL_ERROR_STATUS_CODE) {
      return CODE_TYPE_EXCEPTION;
    }
    String outcome =
        SpanAttributes.normalizeKey(
            SpanAttributes.getAttributeStringTrimmed(attrs, "outcome.type"));
    if ("error".equals(outcome) || "timeout".equals(outcome)) {
      return CODE_TYPE_EXCEPTION;
    }
    Integer httpStatus = parseHttpStatusCode(rawCode);
    return httpStatus != null && httpStatus >= 100 && httpStatus <= 399
        ? CODE_TYPE_SUCCESS
        : CODE_TYPE_EXCEPTION;
  }

  /** 判断事件是否为 resource Span。 */
  public static boolean isResourceSpan(@Nullable RumEvent event) {
    if (event == null) {
      return false;
    }
    Span span = event.getSpan();
    return "resource".equals(resolveSpanType(event, span));
  }

  public static String resolveSpanType(RumEvent event, @Nullable Span span) {
    String normalizedType = event.normalizedSpanType();
    // browser.resource_error 是错误事件，不能因名称包含 resource 再计一次加载。
    if (!normalizedType.isEmpty()) {
      return normalizedType;
    }
    String spanName = SpanAttributes.normalizeKey(span == null ? null : span.getSpanName());
    return spanName.contains("resource") ? "resource" : "";
  }

  private static String stripQueryAndFragment(String url) {
    int cut = url.length();
    int queryIdx = url.indexOf('?');
    if (queryIdx >= 0 && queryIdx < cut) {
      cut = queryIdx;
    }
    int hashIdx = url.indexOf('#');
    if (hashIdx >= 0 && hashIdx < cut) {
      cut = hashIdx;
    }
    return url.substring(0, cut);
  }

  @Nullable
  private static Integer parseHttpStatusCode(@Nullable String rawCode) {
    if (rawCode == null || rawCode.isEmpty()) {
      return null;
    }
    try {
      return Integer.parseInt(rawCode.trim());
    } catch (NumberFormatException e) {
      return null;
    }
  }

  /** 解析非负有限数值，缺失或无效时返回 null。 */
  @Nullable
  public static Double parseNonNegativeDouble(@Nullable Object raw) {
    if (raw == null) {
      return null;
    }
    double val;
    if (raw instanceof Number) {
      val = ((Number) raw).doubleValue();
    } else {
      try {
        val = Double.parseDouble(raw.toString().trim());
      } catch (NumberFormatException e) {
        return null;
      }
    }
    return Double.isFinite(val) && val >= 0.0 ? val : null;
  }

  @Nullable
  private static String resolveResourceUrl(@Nullable Map<String, Object> attrs) {
    if (attrs == null || attrs.isEmpty()) {
      return null;
    }
    for (String key : RESOURCE_URL_KEYS) {
      String value = SpanAttributes.getAttributeStringTrimmed(attrs, key);
      if (value != null && !value.isEmpty()) {
        return value;
      }
    }
    return null;
  }

  private static String firstAttrBounded(
      Map<String, Object> attrs, String primaryKey, @Nullable String fallbackKey, int maxChars) {
    String value = SpanAttributes.getAttributeStringTrimmed(attrs, primaryKey);
    if (value != null && !value.isEmpty()) {
      return truncate(value, maxChars);
    }
    if (fallbackKey == null) {
      return "";
    }
    String fallback = SpanAttributes.getAttributeStringTrimmed(attrs, fallbackKey);
    return fallback == null || fallback.isEmpty() ? "" : truncate(fallback, maxChars);
  }

  static String boundTrimmed(@Nullable String value, int maxChars) {
    String trimmed = nonNullTrimmed(value);
    return trimmed.isEmpty() ? "" : truncate(trimmed, maxChars);
  }

  /** 按 UTF-16 长度截断并保留完整代理对，非正上限表示不限长。 */
  public static String truncate(String value, int maxChars) {
    if (maxChars <= 0 || value.length() <= maxChars) {
      return value;
    }
    int end = maxChars;
    if (Character.isHighSurrogate(value.charAt(end - 1))) {
      end--;
    }
    return value.substring(0, end);
  }

  private static String nonNullTrimmed(@Nullable String value) {
    return value == null ? "" : value.trim();
  }
}
