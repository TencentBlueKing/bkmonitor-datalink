// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.aggregation;

import com.tencent.bk.bkmonitor.rum.aggregation.FieldAggregation.FieldRule;
import com.tencent.bk.bkmonitor.rum.model.Resource;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.ViewDocument;
import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.List;
import java.util.Map;
import javax.annotation.Nullable;

/**
 * View 事件的业务聚合逻辑。
 *
 * <p>该类只修改 View 聚合状态，不感知 keyed state、timer、TTL 或输出节奏。新增 View 字段时，优先在
 * {@link #VIEW_FIELD_RULES} 中声明其来源和聚合策略。
 */
public final class ViewAggregator {
  private static final String ATTR_USER_ID = "user.id";
  private static final String ATTR_NETWORK_EFFECTIVE_TYPE = "network.effective_type";
  private static final String ATTR_VIEW_VERSION = "view.version";
  private static final String ATTR_VIEW_NAME = "view.name";
  private static final String ATTR_VIEW_URL_TEMPLATE = "view.url_template";
  private static final String ATTR_VIEW_PREVIOUS_URL_TEMPLATE = "view.previous_url_template";
  private static final String ATTR_VIEW_LOADING_TYPE = "view.loading_type";
  private static final String ATTR_VIEW_LOADING_TIME_SOURCE = "view.loading_time_source";
  private static final String ATTR_VIEW_END_REASON = "view.end_reason";
  private static final String ATTR_VIEW_LOADING_TIME = "view.loading_time";
  private static final String ATTR_VIEW_STARTED_AT = "view.started_at";
  private static final String ATTR_VIEW_PHASE = "view.phase";
  private static final String VIEW_PHASE_START = "start";
  private static final String ATTR_VITAL_METRIC = "vital.metric";
  private static final String ATTR_VITAL_VALUE = "vital.value";
  private static final String VIEW_PHASE_END = "end";
  private static final String VITAL_FCP = "fcp";
  private static final String VITAL_TTFB = "ttfb";
  private static final String VITAL_CLS = "cls";
  private static final String VITAL_INP = "inp";
  private static final String VITAL_LCP = "lcp";

  private static final List<FieldRule<ViewDocument>> VIEW_FIELD_RULES =
      List.of(
          // ── 路由身份（不截断）──
          FieldAggregation.firstNonEmpty(
              (event, resource, attributes) -> event.getSessionId(),
              ViewDocument::getSessionId,
              ViewDocument::setSessionId),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromSpan(Span::getAppName),
              ViewDocument::getAppName,
              ViewDocument::setAppName),
          FieldAggregation.firstNonNullBoxed(
              FieldAggregation.fromSpan(Span::getBkBizId),
              ViewDocument::getBkBizId,
              ViewDocument::setBkBizId),

          // ── 服务与部署 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getServiceName),
              ViewDocument::getServiceName,
              ViewDocument::setServiceName),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getServiceVersion),
              ViewDocument::getServiceVersion,
              ViewDocument::setServiceVersion),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getDeploymentEnvironmentName),
              ViewDocument::getEnvironment,
              ViewDocument::setEnvironment),

          // ── SDK 与客户端 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkName),
              ViewDocument::getSdkName,
              ViewDocument::setSdkName),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkLanguage),
              ViewDocument::getSdkLang,
              ViewDocument::setSdkLang),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkVersion),
              ViewDocument::getSdkVersion,
              ViewDocument::setSdkVersion),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentName),
              ViewDocument::getBrowser,
              ViewDocument::setBrowser),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentVersion),
              ViewDocument::getBrowserVersion,
              ViewDocument::setBrowserVersion),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentOsName),
              ViewDocument::getOs,
              ViewDocument::setOs),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getDeviceType),
              ViewDocument::getDeviceType,
              ViewDocument::setDeviceType),

          // ── 用户与网络 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_USER_ID),
              ViewDocument::getUserId,
              ViewDocument::setUserId),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute("user.ext1", "user_ext1"),
              ViewDocument::getUserExt1,
              ViewDocument::setUserExt1),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute("user.ext2", "user_ext2"),
              ViewDocument::getUserExt2,
              ViewDocument::setUserExt2),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute("user.ext3", "user_ext3"),
              ViewDocument::getUserExt3,
              ViewDocument::setUserExt3),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_NETWORK_EFFECTIVE_TYPE),
              ViewDocument::getNetworkType,
              ViewDocument::setNetworkType),

          // ── View 元数据 ──
          FieldAggregation.firstNonNullBoxed(
              (event, resource, attributes) -> lngAttr(attributes, ATTR_VIEW_VERSION),
              ViewDocument::getVersion,
              ViewDocument::setVersion),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_NAME),
              ViewDocument::getViewName,
              ViewDocument::setViewName),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_URL_TEMPLATE),
              ViewDocument::getUrlTemplate,
              ViewDocument::setUrlTemplate),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_PREVIOUS_URL_TEMPLATE),
              ViewDocument::getPreviousUrlTemplate,
              ViewDocument::setPreviousUrlTemplate),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_LOADING_TYPE),
              ViewDocument::getViewLoadingType,
              ViewDocument::setViewLoadingType),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_LOADING_TIME_SOURCE),
              ViewDocument::getViewLoadingTimeSource,
              ViewDocument::setViewLoadingTimeSource),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_END_REASON),
              ViewDocument::getViewEndReason,
              ViewDocument::setViewEndReason),

          // ── View 耗时（数值换算）──
          FieldAggregation.firstNonNegativeLong(
              (event, resource, attributes) -> {
                Double value = parseDouble(attributes, ATTR_VIEW_LOADING_TIME);
                return value == null || !Double.isFinite(value) || value < 0D
                    ? null
                    : TimeUtils.millisecondsToMicros(value);
              },
              ViewDocument::getViewLoadingTime,
              ViewDocument::setViewLoadingTime),
          new ViewStartTimeRule());

  /** 单个窗口沿用首次有效的开始时间，窗口合并时取两者中更早的有效时间。 */
  private static final class ViewStartTimeRule implements FieldRule<ViewDocument> {
    @Override
    public void apply(
        ViewDocument target,
        RumEvent event,
        @Nullable Resource resource,
        @Nullable Map<String, Object> attributes) {
      if (target.getMinStartTime() != null) {
        return;
      }
      Long value = lngAttr(attributes, ATTR_VIEW_STARTED_AT);
      long normalized;
      if (value != null && value > 0L) {
        normalized = TimeUtils.normalizeEpochMicros(value);
      } else if (VIEW_PHASE_START.equals(strAttr(attributes, ATTR_VIEW_PHASE))) {
        // SDK 0.1.11 omits view.started_at; the start snapshot's OTLP time is the View start.
        normalized = event.getEventTime();
      } else {
        return;
      }
      if (normalized > 0L) {
        target.setMinStartTime(normalized);
      }
    }

    @Override
    public void merge(ViewDocument target, ViewDocument source) {
      Long current = target.getMinStartTime();
      Long candidate = source.getMinStartTime();
      if (candidate != null && candidate > 0L
          && (current == null || current <= 0L || candidate < current)) {
        target.setMinStartTime(candidate);
      }
    }
  }

  private static final int DEFAULT_MAX_STRING_CHARS = 512;

  private ViewAggregator() {}

  /** 把一条事件按 View 规则折叠到当前 keyed state（默认字符串长度上限 512）。 */
  public static void add(ViewDocument stats, @Nullable RumEvent event) {
    add(stats, event, DEFAULT_MAX_STRING_CHARS);
  }

  /** 把一条事件按 View 规则折叠到当前 keyed state，并按 {@code maxStringChars} 截断展示类字段。 */
  public static void add(
      ViewDocument stats, @Nullable RumEvent event, int maxStringChars) {
    if (stats == null || event == null) {
      return;
    }
    Map<String, Object> attributes = attrs(event);
    Resource resource = resourceOf(event);
    FieldAggregation.applyAll(VIEW_FIELD_RULES, stats, event, resource, attributes);
    truncateDisplayFields(stats, maxStringChars);
    updateVitals(stats, attributes);
    EventCounting.count(stats, RumEventClassification.classify(event, attributes), event.getSpan());
    long eventTime = event.getEventTime();
    long endTime = event.getEndTime() > 0L ? event.getEndTime() : eventTime;
    stats.setLastEventTs(Math.max(stats.getLastEventTs(), eventTime));
    stats.setMaxEndTime(Math.max(stats.getMaxEndTime(), endTime));
    if (stats.getIndexDate() == null && eventTime > 0L) {
      Long minStart = stats.getMinStartTime();
      long indexTime = (minStart != null && minStart > 0L) ? minStart : eventTime;
      stats.setIndexDate(TimeUtils.toUtcDate(indexTime));
    }
    if (VIEW_PHASE_END.equals(strAttr(attributes, ATTR_VIEW_PHASE))) {
      stats.setNormalCloseSeen(true);
    }
  }

  /** 将另一个窗口分片的 View 累加状态合并到目标状态中（用于 Flink Session Window merge）。 */
  public static void merge(ViewDocument target, ViewDocument source) {
    if (target == null || source == null) {
      return;
    }
    if (target.getViewId() == null) {
      target.setViewId(source.getViewId());
    }
    FieldAggregation.mergeAll(VIEW_FIELD_RULES, target, source);
    if (target.getIndexDate() == null) {
      target.setIndexDate(source.getIndexDate());
    }
    if (target.getFcp() == null) {
      target.setFcp(source.getFcp());
    }
    if (target.getTtfb() == null) {
      target.setTtfb(source.getTtfb());
    }
    target.setCls(Math.max(target.getCls(), source.getCls()));
    target.setInp(Math.max(target.getInp(), source.getInp()));
    target.setLcp(Math.max(target.getLcp(), source.getLcp()));

    EventCounting.merge(target, source);

    target.setLastEventTs(Math.max(target.getLastEventTs(), source.getLastEventTs()));
    target.setMaxEndTime(Math.max(target.getMaxEndTime(), source.getMaxEndTime()));
    target.setNormalCloseSeen(target.isNormalCloseSeen() || source.isNormalCloseSeen());
  }

  private static void truncateDisplayFields(ViewDocument stats, int maxChars) {
    if (maxChars <= 0) {
      return;
    }
    stats.setServiceName(truncate(stats.getServiceName(), maxChars));
    stats.setServiceVersion(truncate(stats.getServiceVersion(), maxChars));
    stats.setEnvironment(truncate(stats.getEnvironment(), maxChars));
    stats.setSdkName(truncate(stats.getSdkName(), maxChars));
    stats.setSdkLang(truncate(stats.getSdkLang(), maxChars));
    stats.setSdkVersion(truncate(stats.getSdkVersion(), maxChars));
    stats.setBrowser(truncate(stats.getBrowser(), maxChars));
    stats.setBrowserVersion(truncate(stats.getBrowserVersion(), maxChars));
    stats.setOs(truncate(stats.getOs(), maxChars));
    stats.setDeviceType(truncate(stats.getDeviceType(), maxChars));
    stats.setUserId(truncate(stats.getUserId(), maxChars));
    stats.setUserExt1(truncate(stats.getUserExt1(), maxChars));
    stats.setUserExt2(truncate(stats.getUserExt2(), maxChars));
    stats.setUserExt3(truncate(stats.getUserExt3(), maxChars));
    stats.setNetworkType(truncate(stats.getNetworkType(), maxChars));
    stats.setViewName(truncate(stats.getViewName(), maxChars));
    stats.setUrlTemplate(truncate(stats.getUrlTemplate(), maxChars));
    stats.setPreviousUrlTemplate(truncate(stats.getPreviousUrlTemplate(), maxChars));
    stats.setViewLoadingType(truncate(stats.getViewLoadingType(), maxChars));
    stats.setViewLoadingTimeSource(truncate(stats.getViewLoadingTimeSource(), maxChars));
    stats.setViewEndReason(truncate(stats.getViewEndReason(), maxChars));
  }

  @Nullable
  private static String truncate(@Nullable String value, int maxChars) {
    if (value == null || value.length() <= maxChars) {
      return value;
    }
    return value.substring(0, maxChars);
  }

  @Nullable
  private static Map<String, Object> attrs(@Nullable RumEvent event) {
    return event == null || event.getSpan() == null ? null : event.getSpan().getAttributes();
  }

  @Nullable
  private static Resource resourceOf(@Nullable RumEvent event) {
    if (event == null) {
      return null;
    }
    if (event.getResource() != null) {
      return event.getResource();
    }
    Span span = event.getSpan();
    return span == null ? null : span.getResource();
  }

  @Nullable
  private static String strAttr(@Nullable Map<String, Object> attributes, String key) {
    return SpanAttributes.getAttributeStringTrimmed(attributes, key);
  }

  @Nullable
  private static Long lngAttr(@Nullable Map<String, Object> attributes, String key) {
    return SpanAttributes.getAttributeLong(attributes, key);
  }

  private static void updateVitals(
      ViewDocument stats, @Nullable Map<String, Object> attributes) {
    String metric =
        SpanAttributes.normalizeKey(
            SpanAttributes.getAttributeString(attributes, ATTR_VITAL_METRIC));
    if (!isSupportedVital(metric)) {
      return;
    }

    Double value = parseDouble(attributes, ATTR_VITAL_VALUE);
    if (value == null || !Double.isFinite(value) || value < 0D) {
      return;
    }

    long valueMicros = TimeUtils.millisecondsToMicros(value);
    switch (metric) {
      case VITAL_FCP:
        if (stats.getFcp() == null) {
          stats.setFcp(valueMicros);
        }
        break;
      case VITAL_TTFB:
        if (stats.getTtfb() == null) {
          stats.setTtfb(valueMicros);
        }
        break;
      case VITAL_CLS:
        stats.setCls(Math.max(stats.getCls(), value));
        break;
      case VITAL_INP:
        stats.setInp(Math.max(stats.getInp(), valueMicros));
        break;
      case VITAL_LCP:
        stats.setLcp(Math.max(stats.getLcp(), valueMicros));
        break;
      default:
        break;
    }
  }

  private static boolean isSupportedVital(String metric) {
    return VITAL_FCP.equals(metric)
        || VITAL_TTFB.equals(metric)
        || VITAL_CLS.equals(metric)
        || VITAL_INP.equals(metric)
        || VITAL_LCP.equals(metric);
  }

  @Nullable
  private static Double parseDouble(@Nullable Map<String, Object> attributes, String key) {
    Object value = attributes == null ? null : attributes.get(key);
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

}
