// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.aggregation;

import com.tencent.bk.bkmonitor.rum.model.Resource;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.ViewEventDocument;
import com.tencent.bk.bkmonitor.rum.utils.FieldAggregation;
import com.tencent.bk.bkmonitor.rum.utils.FieldAggregation.FieldRule;
import com.tencent.bk.bkmonitor.rum.utils.SpanAttributeUtils;
import com.tencent.bk.bkmonitor.rum.utils.TimeUtils;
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
  private static final String ATTR_VITAL_METRIC = "vital.metric";
  private static final String ATTR_VITAL_VALUE = "vital.value";
  private static final String VIEW_PHASE_END = "end";
  private static final String VITAL_FCP = "fcp";
  private static final String VITAL_TTFB = "ttfb";
  private static final String VITAL_CLS = "cls";
  private static final String VITAL_INP = "inp";
  private static final String VITAL_LCP = "lcp";

  private static final List<FieldRule<ViewEventDocument>> VIEW_FIELD_RULES =
      List.of(
          // ── 路由身份（不截断）──
          FieldAggregation.firstNonEmpty(
              (event, resource, attributes) -> event.getSessionId(),
              ViewEventDocument::getSessionId,
              ViewEventDocument::setSessionId),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromSpan(Span::getAppName),
              ViewEventDocument::getAppName,
              ViewEventDocument::setAppName),
          FieldAggregation.firstNonNullBoxed(
              FieldAggregation.fromSpan(Span::getBkBizId),
              ViewEventDocument::getBkBizId,
              ViewEventDocument::setBkBizId),

          // ── 服务与部署 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getServiceName),
              ViewEventDocument::getServiceName,
              ViewEventDocument::setServiceName),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getServiceVersion),
              ViewEventDocument::getServiceVersion,
              ViewEventDocument::setServiceVersion),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getDeploymentEnvironmentName),
              ViewEventDocument::getEnvironment,
              ViewEventDocument::setEnvironment),

          // ── SDK 与客户端 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkName),
              ViewEventDocument::getSdkName,
              ViewEventDocument::setSdkName),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkLanguage),
              ViewEventDocument::getSdkLang,
              ViewEventDocument::setSdkLang),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkVersion),
              ViewEventDocument::getSdkVersion,
              ViewEventDocument::setSdkVersion),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentName),
              ViewEventDocument::getBrowser,
              ViewEventDocument::setBrowser),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentVersion),
              ViewEventDocument::getBrowserVersion,
              ViewEventDocument::setBrowserVersion),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentOsName),
              ViewEventDocument::getOs,
              ViewEventDocument::setOs),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getDeviceType),
              ViewEventDocument::getDeviceType,
              ViewEventDocument::setDeviceType),

          // ── 用户与网络 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_USER_ID),
              ViewEventDocument::getUserId,
              ViewEventDocument::setUserId),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_NETWORK_EFFECTIVE_TYPE),
              ViewEventDocument::getNetworkType,
              ViewEventDocument::setNetworkType),

          // ── View 元数据 ──
          FieldAggregation.firstNonNullBoxed(
              (event, resource, attributes) -> lngAttr(attributes, ATTR_VIEW_VERSION),
              ViewEventDocument::getVersion,
              ViewEventDocument::setVersion),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_NAME),
              ViewEventDocument::getViewName,
              ViewEventDocument::setViewName),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_URL_TEMPLATE),
              ViewEventDocument::getUrlTemplate,
              ViewEventDocument::setUrlTemplate),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_PREVIOUS_URL_TEMPLATE),
              ViewEventDocument::getPreviousUrlTemplate,
              ViewEventDocument::setPreviousUrlTemplate),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_LOADING_TYPE),
              ViewEventDocument::getViewLoadingType,
              ViewEventDocument::setViewLoadingType),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_LOADING_TIME_SOURCE),
              ViewEventDocument::getViewLoadingTimeSource,
              ViewEventDocument::setViewLoadingTimeSource),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute(ATTR_VIEW_END_REASON),
              ViewEventDocument::getViewEndReason,
              ViewEventDocument::setViewEndReason),

          // ── View 耗时（数值换算）──
          FieldAggregation.firstNonNegativeLong(
              (event, resource, attributes) -> {
                Long value = lngAttr(attributes, ATTR_VIEW_LOADING_TIME);
                return value == null || value < 0L ? null : TimeUtils.millisecondsToMicros(value);
              },
              ViewEventDocument::getViewLoadingTime,
              ViewEventDocument::setViewLoadingTime),
          FieldAggregation.firstNonNegativeLong(
              (event, resource, attributes) -> {
                Long value = lngAttr(attributes, ATTR_VIEW_STARTED_AT);
                if (value == null || value <= 0L) {
                  return null;
                }
                long normalized = TimeUtils.normalizeEpochMicros(value);
                return normalized > 0L ? normalized : null;
              },
              ViewEventDocument::getMinStartTime,
              ViewEventDocument::setMinStartTime));

  private static final EventCounting.Counters<ViewEventDocument> COUNTERS =
      new EventCounting.Counters<>() {
        @Override
        public void incrementAction(ViewEventDocument stats) {
          stats.setActionCount(EventCounting.saturatingIncrement(stats.getActionCount()));
        }

        @Override
        public void incrementResource(ViewEventDocument stats) {
          stats.setResourceCount(EventCounting.saturatingIncrement(stats.getResourceCount()));
        }

        @Override
        public void incrementRequest(ViewEventDocument stats) {
          stats.setRequestCount(EventCounting.saturatingIncrement(stats.getRequestCount()));
        }

        @Override
        public void incrementError(ViewEventDocument stats) {
          stats.setErrorCount(EventCounting.saturatingIncrement(stats.getErrorCount()));
        }

        @Override
        public void incrementRequestError(ViewEventDocument stats) {
          stats.setRequestErrorCount(
              EventCounting.saturatingIncrement(stats.getRequestErrorCount()));
        }

        @Override
        public void incrementLongTask(ViewEventDocument stats) {
          stats.setLongTaskCount(EventCounting.saturatingIncrement(stats.getLongTaskCount()));
        }

        @Override
        public void incrementFrustration(ViewEventDocument stats) {
          stats.setFrustrationCount(
              EventCounting.saturatingIncrement(stats.getFrustrationCount()));
        }
      };

  private static final int DEFAULT_MAX_STRING_CHARS = 512;

  private ViewAggregator() {}

  /** 把一条事件按 View 规则折叠到当前 keyed state（默认字符串长度上限 512）。 */
  public static void add(ViewEventDocument stats, @Nullable RumEvent event) {
    add(stats, event, DEFAULT_MAX_STRING_CHARS);
  }

  /** 把一条事件按 View 规则折叠到当前 keyed state，并按 {@code maxStringChars} 截断展示类字段。 */
  public static void add(
      ViewEventDocument stats, @Nullable RumEvent event, int maxStringChars) {
    if (stats == null || event == null) {
      return;
    }
    Map<String, Object> attributes = attrs(event);
    Resource resource = resourceOf(event);
    FieldAggregation.applyAll(VIEW_FIELD_RULES, stats, event, resource, attributes);
    truncateDisplayFields(stats, maxStringChars);
    updateVitals(stats, attributes);
    EventCounting.count(RumEventClassification.classify(event, attributes), stats, COUNTERS);
    stats.setTraceCount(EventCounting.countLinks(event.getSpan(), stats.getTraceCount()));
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
  public static void merge(ViewEventDocument target, ViewEventDocument source) {
    if (target == null || source == null) {
      return;
    }
    if (target.getViewId() == null) {
      target.setViewId(source.getViewId());
    }
    if (target.getSessionId() == null) {
      target.setSessionId(source.getSessionId());
    }
    if (target.getAppName() == null) {
      target.setAppName(source.getAppName());
    }
    if (target.getBkBizId() == null) {
      target.setBkBizId(source.getBkBizId());
    }
    if (target.getServiceName() == null) {
      target.setServiceName(source.getServiceName());
    }
    if (target.getServiceVersion() == null) {
      target.setServiceVersion(source.getServiceVersion());
    }
    if (target.getEnvironment() == null) {
      target.setEnvironment(source.getEnvironment());
    }
    if (target.getSdkName() == null) {
      target.setSdkName(source.getSdkName());
    }
    if (target.getSdkLang() == null) {
      target.setSdkLang(source.getSdkLang());
    }
    if (target.getSdkVersion() == null) {
      target.setSdkVersion(source.getSdkVersion());
    }
    if (target.getBrowser() == null) {
      target.setBrowser(source.getBrowser());
    }
    if (target.getBrowserVersion() == null) {
      target.setBrowserVersion(source.getBrowserVersion());
    }
    if (target.getOs() == null) {
      target.setOs(source.getOs());
    }
    if (target.getDeviceType() == null) {
      target.setDeviceType(source.getDeviceType());
    }
    if (target.getUserId() == null) {
      target.setUserId(source.getUserId());
    }
    if (target.getNetworkType() == null) {
      target.setNetworkType(source.getNetworkType());
    }
    if (target.getVersion() == null) {
      target.setVersion(source.getVersion());
    }
    if (target.getViewName() == null) {
      target.setViewName(source.getViewName());
    }
    if (target.getUrlTemplate() == null) {
      target.setUrlTemplate(source.getUrlTemplate());
    }
    if (target.getPreviousUrlTemplate() == null) {
      target.setPreviousUrlTemplate(source.getPreviousUrlTemplate());
    }
    if (target.getViewLoadingType() == null) {
      target.setViewLoadingType(source.getViewLoadingType());
    }
    if (target.getViewLoadingTimeSource() == null) {
      target.setViewLoadingTimeSource(source.getViewLoadingTimeSource());
    }
    if (target.getViewEndReason() == null) {
      target.setViewEndReason(source.getViewEndReason());
    }
    if (target.getViewLoadingTime() == null) {
      target.setViewLoadingTime(source.getViewLoadingTime());
    }
    if (source.getMinStartTime() != null
        && source.getMinStartTime() > 0L
        && (target.getMinStartTime() == null
            || target.getMinStartTime() <= 0L
            || source.getMinStartTime() < target.getMinStartTime())) {
      target.setMinStartTime(source.getMinStartTime());
    }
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

    target.setActionCount(saturatingAdd(target.getActionCount(), source.getActionCount()));
    target.setResourceCount(saturatingAdd(target.getResourceCount(), source.getResourceCount()));
    target.setErrorCount(saturatingAdd(target.getErrorCount(), source.getErrorCount()));
    target.setRequestCount(saturatingAdd(target.getRequestCount(), source.getRequestCount()));
    target.setRequestErrorCount(
        saturatingAdd(target.getRequestErrorCount(), source.getRequestErrorCount()));
    target.setLongTaskCount(saturatingAdd(target.getLongTaskCount(), source.getLongTaskCount()));
    target.setFrustrationCount(
        saturatingAdd(target.getFrustrationCount(), source.getFrustrationCount()));
    long traceSum = (long) target.getTraceCount() + source.getTraceCount();
    target.setTraceCount(traceSum >= Integer.MAX_VALUE ? Integer.MAX_VALUE : (int) traceSum);

    target.setLastEventTs(Math.max(target.getLastEventTs(), source.getLastEventTs()));
    target.setMaxEndTime(Math.max(target.getMaxEndTime(), source.getMaxEndTime()));
    target.setNormalCloseSeen(target.isNormalCloseSeen() || source.isNormalCloseSeen());
  }

  private static long saturatingAdd(long left, long right) {
    return left >= Long.MAX_VALUE - right ? Long.MAX_VALUE : left + right;
  }

  private static void truncateDisplayFields(ViewEventDocument stats, int maxChars) {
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
    return SpanAttributeUtils.getAttributeStringTrimmed(attributes, key);
  }

  @Nullable
  private static Long lngAttr(@Nullable Map<String, Object> attributes, String key) {
    return SpanAttributeUtils.getAttributeLong(attributes, key);
  }

  private static void updateVitals(
      ViewEventDocument stats, @Nullable Map<String, Object> attributes) {
    String metric =
        SpanAttributeUtils.normalizeKey(
            SpanAttributeUtils.getAttributeString(attributes, ATTR_VITAL_METRIC));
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
