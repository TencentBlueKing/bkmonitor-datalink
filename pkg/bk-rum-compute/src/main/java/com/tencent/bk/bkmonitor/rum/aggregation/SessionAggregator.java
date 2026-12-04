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
import com.tencent.bk.bkmonitor.rum.model.SessionEventDocument;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.utils.FieldAggregation;
import com.tencent.bk.bkmonitor.rum.utils.FieldAggregation.FieldRule;
import com.tencent.bk.bkmonitor.rum.utils.SpanAttributeUtils;
import com.tencent.bk.bkmonitor.rum.utils.TimeUtils;
import java.util.List;
import java.util.Map;
import javax.annotation.Nullable;

/**
 * Session 事件的业务聚合逻辑。
 *
 * <p>该类只修改 {@link SessionEventDocument} 中的聚合状态，不感知 Flink keyed state、timer、TTL 或输出
 * 节奏。字段新增和聚合策略调整集中在这里，窗口算子不需要同步修改。
 */
public final class SessionAggregator {
  // 截断约定：展示类字段（sdk/环境/浏览器/URL 等）统一经 bound 按 maxStringChars 截断；
  // sessionId / appName 是路由身份（参与 ES 文档 ID 与 keyed state），不得截断，由
  // SessionAccumulatorTest#preservesCompleteRoutingIdentityWhenDisplayFieldsAreTruncated 守护。
  private static final List<FieldRule<SessionEventDocument>> FIELD_RULES =
      List.of(
          // ── 路由身份（不截断）──
          FieldAggregation.firstNonEmpty(
              (event, resource, attributes) -> event.getSessionId(),
              SessionEventDocument::getSessionId,
              SessionEventDocument::setSessionId),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromSpan(Span::getAppName),
              SessionEventDocument::getAppName,
              SessionEventDocument::setAppName),
          FieldAggregation.firstNonNullBoxed(
              FieldAggregation.fromSpan(Span::getBkBizId),
              SessionEventDocument::getBkBizId,
              SessionEventDocument::setBkBizId),

          // ── 服务与部署 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getServiceName),
              SessionEventDocument::getServiceName,
              bounded(SessionEventDocument::setServiceName)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getServiceVersion),
              SessionEventDocument::getServiceVersion,
              bounded(SessionEventDocument::setServiceVersion)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getDeploymentEnvironmentName),
              SessionEventDocument::getEnvironment,
              bounded(SessionEventDocument::setEnvironment)),

          // ── SDK 与客户端 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkName),
              SessionEventDocument::getSdkName,
              bounded(SessionEventDocument::setSdkName)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkLanguage),
              SessionEventDocument::getSdkLang,
              bounded(SessionEventDocument::setSdkLang)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getTelemetrySdkVersion),
              SessionEventDocument::getSdkVersion,
              bounded(SessionEventDocument::setSdkVersion)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentName),
              SessionEventDocument::getBrowser,
              bounded(SessionEventDocument::setBrowser)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentVersion),
              SessionEventDocument::getBrowserVersion,
              bounded(SessionEventDocument::setBrowserVersion)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getUserAgentOsName),
              SessionEventDocument::getOs,
              bounded(SessionEventDocument::setOs)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromResource(Resource::getDeviceType),
              SessionEventDocument::getDeviceType,
              bounded(SessionEventDocument::setDeviceType)),

          // ── 用户与网络 ──
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute("user.id"),
              SessionEventDocument::getUserId,
              bounded(SessionEventDocument::setUserId)),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromAttribute("network.effective_type"),
              SessionEventDocument::getNetworkEffectiveType,
              bounded(SessionEventDocument::setNetworkEffectiveType)));

  /** 把展示类字段的写入包一层 bound 截断；配合规则区分组注释使用。 */
  private static FieldAggregation.Setter<SessionEventDocument, String> bounded(
      FieldAggregation.Setter<SessionEventDocument, String> setter) {
    return (document, value) -> setter.set(document, bound(document, value));
  }

  private static final EventCounting.Counters<SessionEventDocument> COUNTERS =
      new EventCounting.Counters<>() {
        @Override
        public void incrementAction(SessionEventDocument document) {
          document.setActionCount(EventCounting.saturatingIncrement(document.getActionCount()));
        }

        @Override
        public void incrementResource(SessionEventDocument document) {
          document.setResourceCount(EventCounting.saturatingIncrement(document.getResourceCount()));
        }

        @Override
        public void incrementRequest(SessionEventDocument document) {
          document.setRequestCount(EventCounting.saturatingIncrement(document.getRequestCount()));
        }

        @Override
        public void incrementError(SessionEventDocument document) {
          document.setErrorCount(EventCounting.saturatingIncrement(document.getErrorCount()));
        }

        @Override
        public void incrementRequestError(SessionEventDocument document) {
          document.setRequestErrorCount(
              EventCounting.saturatingIncrement(document.getRequestErrorCount()));
        }

        @Override
        public void incrementLongTask(SessionEventDocument document) {
          document.setLongTaskCount(EventCounting.saturatingIncrement(document.getLongTaskCount()));
        }

        @Override
        public void incrementFrustration(SessionEventDocument document) {
          document.setFrustrationCount(
              EventCounting.saturatingIncrement(document.getFrustrationCount()));
        }
      };

  private SessionAggregator() {}

  /** 把一条事件按 Session 规则折叠到当前 keyed state。 */
  public static void add(SessionEventDocument document, @Nullable RumEvent event) {
    if (event == null) {
      return;
    }

    Span span = event.getSpan();
    Map<String, Object> attributes = attributesOf(event);
    Resource resource = resourceOf(event);

    FieldAggregation.applyAll(FIELD_RULES, document, event, resource, attributes);

    // ---- 时间范围 ----
    long eventTime = event.getEventTime();
    long endTime = event.getEndTime() > 0L ? event.getEndTime() : eventTime;
    boolean validEventTime = eventTime > 0L;
    // 该事件是否成为新的最早事件（minStartTime == 0 表示尚未初始化）。
    boolean earliestSoFar =
        validEventTime
            && (document.getMinStartTime() == 0L || eventTime < document.getMinStartTime());
    boolean latestSoFar = validEventTime && eventTime >= document.getLastEventTs();
    if (earliestSoFar) {
      document.setMinStartTime(eventTime);
    }
    if (endTime > document.getMaxEndTime()) {
      document.setMaxEndTime(endTime);
    }
    if (latestSoFar) {
      document.setLastEventTs(eventTime);
    }
    if (document.getIndexDate() == null && validEventTime) {
      document.setIndexDate(TimeUtils.toUtcDate(eventTime));
    }

    // ---- trace 与 URL ----
    document.setTraceCount(EventCounting.countLinks(span, document.getTraceCount()));

    String viewUrlTemplate = text(attributes, "view.url_template");
    if (viewUrlTemplate != null) {
      String boundedUrl = bound(document, viewUrlTemplate);
      if (document.getEnterUrlTemplate() == null
          || (validEventTime
              && (document.getEnterUrlTs() == 0L || eventTime < document.getEnterUrlTs()))) {
        document.setEnterUrlTemplate(boundedUrl);
        if (validEventTime) {
          document.setEnterUrlTs(eventTime);
        }
      }
      if (document.getExitUrlTemplate() == null
          || (validEventTime && eventTime >= document.getExitUrlTs())) {
        document.setExitUrlTemplate(boundedUrl);
        if (validEventTime) {
          document.setExitUrlTs(eventTime);
        }
      }
    }

    // ---- 体验指标与分类计数 ----
    updateExperienceMetrics(document, attributes);
    EventCounting.count(RumEventClassification.classify(event, attributes), document, COUNTERS);
    if ("end".equals(text(attributes, "session.phase"))) {
      document.setNormalCloseSeen(true);
    }
  }

  private static void updateExperienceMetrics(
      SessionEventDocument document, @Nullable Map<String, Object> attributes) {
    Long loadingTimeMs = SpanAttributeUtils.getAttributeLong(attributes, "view.loading_time");
    if (loadingTimeMs != null && loadingTimeMs >= 0L) {
      long loadingTimeUs = millisecondsToMicros(loadingTimeMs);
      document.setTotalLoadTimeUs(saturatingAdd(document.getTotalLoadTimeUs(), loadingTimeUs));
      document.setLoadTimeSampleCount(
          EventCounting.saturatingIncrement(document.getLoadTimeSampleCount()));
    }

    String metric =
        SpanAttributeUtils.normalizeKey(
            SpanAttributeUtils.getAttributeStringTrimmed(attributes, "vital.metric"));
    Double value = doubleAttribute(attributes, "vital.value");
    if (value == null || !Double.isFinite(value) || value < 0D) {
      return;
    }
    // lcp / inp 由毫秒换算为微秒；cls 是无量纲布局偏移分数，保持原值。
    if ("lcp".equals(metric)) {
      document.setMaxLcpUs(Math.max(document.getMaxLcpUs(), millisecondsToMicros(value)));
    } else if ("inp".equals(metric)) {
      document.setMaxInpUs(Math.max(document.getMaxInpUs(), millisecondsToMicros(value)));
    } else if ("cls".equals(metric)) {
      document.setMaxCls(Math.max(document.getMaxCls(), value));
    }
  }

  @Nullable
  private static Double doubleAttribute(
      @Nullable Map<String, Object> attributes, String name) {
    Object value = attributes == null ? null : attributes.get(name);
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

  private static long millisecondsToMicros(long value) {
    return value > Long.MAX_VALUE / TimeUtils.MS_TO_US
        ? Long.MAX_VALUE
        : value * TimeUtils.MS_TO_US;
  }

  private static long millisecondsToMicros(double value) {
    double micros = value * TimeUtils.MS_TO_US;
    return micros >= Long.MAX_VALUE ? Long.MAX_VALUE : Math.round(micros);
  }

  private static long saturatingAdd(long left, long right) {
    return left >= Long.MAX_VALUE - right ? Long.MAX_VALUE : left + right;
  }

  /** 把 view.id 映射到 16384 个固定桶，Session 算子用独立 keyed state 保存桶位图。 */
  public static int viewBucket(String viewId) {
    int hash = viewId.hashCode();
    hash ^= hash >>> 16;
    hash *= 0x7feb352d;
    hash ^= hash >>> 15;
    return hash & 0x3fff;
  }

  @Nullable
  private static Resource resourceOf(RumEvent event) {
    if (event.getResource() != null) {
      return event.getResource();
    }
    Span span = event.getSpan();
    return span == null ? null : span.getResource();
  }

  @Nullable
  private static Map<String, Object> attributesOf(RumEvent event) {
    Span span = event.getSpan();
    return span == null ? null : span.getAttributes();
  }

  /** 取第一个非 blank 的属性值；当前仅单 key 调用，保留 varargs 以备别名回退场景。 */
  @Nullable
  private static String text(@Nullable Map<String, Object> attributes, String... names) {
    if (attributes == null) {
      return null;
    }
    for (String name : names) {
      Object value = attributes.get(name);
      if (value == null) {
        continue;
      }
      String result = nonBlank(String.valueOf(value));
      if (result != null) {
        return result;
      }
    }
    return null;
  }

  @Nullable
  private static String bound(SessionEventDocument document, @Nullable String value) {
    String normalized = nonBlank(value);
    if (normalized == null || normalized.length() <= document.getMaxStringChars()) {
      return normalized;
    }
    return normalized.substring(0, document.getMaxStringChars());
  }

  /** 将另一个窗口分片的 Session 累加状态合并到目标状态中（用于 Flink Session Window merge）。 */
  public static void merge(SessionEventDocument target, SessionEventDocument source) {
    if (target == null || source == null) {
      return;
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
    if (target.getNetworkEffectiveType() == null) {
      target.setNetworkEffectiveType(source.getNetworkEffectiveType());
    }
    if (target.getIndexDate() == null) {
      target.setIndexDate(source.getIndexDate());
    }

    if (source.getMinStartTime() > 0L
        && (target.getMinStartTime() == 0L || source.getMinStartTime() < target.getMinStartTime())) {
      target.setMinStartTime(source.getMinStartTime());
    }
    target.setMaxEndTime(Math.max(target.getMaxEndTime(), source.getMaxEndTime()));
    target.setLastEventTs(Math.max(target.getLastEventTs(), source.getLastEventTs()));

    if (source.getEnterUrlTemplate() != null
        && (target.getEnterUrlTemplate() == null
            || (source.getEnterUrlTs() > 0L
                && (target.getEnterUrlTs() == 0L
                    || source.getEnterUrlTs() < target.getEnterUrlTs())))) {
      target.setEnterUrlTemplate(source.getEnterUrlTemplate());
      target.setEnterUrlTs(source.getEnterUrlTs());
    }
    if (source.getExitUrlTemplate() != null
        && (target.getExitUrlTemplate() == null
            || source.getExitUrlTs() >= target.getExitUrlTs())) {
      target.setExitUrlTemplate(source.getExitUrlTemplate());
      target.setExitUrlTs(source.getExitUrlTs());
    }

    target.setTraceCount(saturatingAddInt(target.getTraceCount(), source.getTraceCount()));
    target.setRequestCount(saturatingAddInt(target.getRequestCount(), source.getRequestCount()));
    target.setRequestErrorCount(
        saturatingAddInt(target.getRequestErrorCount(), source.getRequestErrorCount()));
    target.setActionCount(saturatingAdd(target.getActionCount(), source.getActionCount()));
    target.setErrorCount(saturatingAdd(target.getErrorCount(), source.getErrorCount()));
    target.setResourceCount(saturatingAdd(target.getResourceCount(), source.getResourceCount()));
    target.setLongTaskCount(saturatingAdd(target.getLongTaskCount(), source.getLongTaskCount()));
    target.setFrustrationCount(
        saturatingAdd(target.getFrustrationCount(), source.getFrustrationCount()));

    target.setTotalLoadTimeUs(
        saturatingAdd(target.getTotalLoadTimeUs(), source.getTotalLoadTimeUs()));
    target.setLoadTimeSampleCount(
        saturatingAdd(target.getLoadTimeSampleCount(), source.getLoadTimeSampleCount()));
    target.setMaxLcpUs(Math.max(target.getMaxLcpUs(), source.getMaxLcpUs()));
    target.setMaxCls(Math.max(target.getMaxCls(), source.getMaxCls()));
    target.setMaxInpUs(Math.max(target.getMaxInpUs(), source.getMaxInpUs()));
    target.setNormalCloseSeen(target.isNormalCloseSeen() || source.isNormalCloseSeen());
  }

  private static int saturatingAddInt(int left, int right) {
    long sum = (long) left + right;
    return sum >= Integer.MAX_VALUE ? Integer.MAX_VALUE : (int) sum;
  }

  @Nullable
  private static String nonBlank(@Nullable String value) {
    if (value == null || value.trim().isEmpty()) {
      return null;
    }
    return value.trim();
  }
}
