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
import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.List;
import java.util.Map;
import javax.annotation.Nullable;

/**
 * Session 事件的业务聚合逻辑。
 *
 * <p>该类只修改 {@link SessionAggregate} 中的聚合状态，不感知 Flink keyed state、timer、TTL 或输出
 * 节奏。字段新增和聚合策略调整集中在这里，窗口算子不需要同步修改。
 */
public final class SessionAggregator {
  // 截断约定：展示类字段（sdk/环境/浏览器/URL 等）统一经 bound 按 maxStringChars 截断；
  // sessionId / appName 是路由身份（参与 ES 文档 ID 与 keyed state），不得截断，由
  // SessionAccumulatorTest#preservesCompleteRoutingIdentityWhenDisplayFieldsAreTruncated 守护。
  private static final List<FieldRule<SessionAggregate>> FIELD_RULES =
      List.of(
          // ── 路由身份（不截断）──
          FieldAggregation.firstNonEmpty(
              (event, resource, attributes) -> event.getSessionId(),
              SessionAggregate::getSessionId,
              SessionAggregate::setSessionId),
          FieldAggregation.firstNonEmpty(
              FieldAggregation.fromSpan(Span::getAppName),
              SessionAggregate::getAppName,
              SessionAggregate::setAppName),
          FieldAggregation.firstNonNullBoxed(
              FieldAggregation.fromSpan(Span::getBkBizId),
              SessionAggregate::getBkBizId,
              SessionAggregate::setBkBizId),

          // ── 服务与部署 ──
          firstBounded(
              FieldAggregation.fromResource(Resource::getServiceName),
              SessionAggregate::getServiceName,
              SessionAggregate::setServiceName),
          firstBounded(
              FieldAggregation.fromResource(Resource::getServiceVersion),
              SessionAggregate::getServiceVersion,
              SessionAggregate::setServiceVersion),
          firstBounded(
              FieldAggregation.fromResource(Resource::getDeploymentEnvironmentName),
              SessionAggregate::getEnvironment,
              SessionAggregate::setEnvironment),

          // ── SDK 与客户端 ──
          firstBounded(
              FieldAggregation.fromResource(Resource::getTelemetrySdkName),
              SessionAggregate::getSdkName,
              SessionAggregate::setSdkName),
          firstBounded(
              FieldAggregation.fromResource(Resource::getTelemetrySdkLanguage),
              SessionAggregate::getSdkLang,
              SessionAggregate::setSdkLang),
          firstBounded(
              FieldAggregation.fromResource(Resource::getTelemetrySdkVersion),
              SessionAggregate::getSdkVersion,
              SessionAggregate::setSdkVersion),
          firstBounded(
              FieldAggregation.fromResource(Resource::getUserAgentName),
              SessionAggregate::getBrowser,
              SessionAggregate::setBrowser),
          firstBounded(
              FieldAggregation.fromResource(Resource::getUserAgentVersion),
              SessionAggregate::getBrowserVersion,
              SessionAggregate::setBrowserVersion),
          firstBounded(
              FieldAggregation.fromResource(Resource::getUserAgentOsName),
              SessionAggregate::getOs,
              SessionAggregate::setOs),
          firstBounded(
              FieldAggregation.fromResource(Resource::getDeviceType),
              SessionAggregate::getDeviceType,
              SessionAggregate::setDeviceType),

          // ── 用户与网络 ──
          firstBounded(
              FieldAggregation.fromAttribute("user.id"),
              SessionAggregate::getUserId,
              SessionAggregate::setUserId),
          firstBounded(
              FieldAggregation.fromAttribute("user.ext1", "user_ext1"),
              SessionAggregate::getUserExt1,
              SessionAggregate::setUserExt1),
          firstBounded(
              FieldAggregation.fromAttribute("user.ext2", "user_ext2"),
              SessionAggregate::getUserExt2,
              SessionAggregate::setUserExt2),
          firstBounded(
              FieldAggregation.fromAttribute("user.ext3", "user_ext3"),
              SessionAggregate::getUserExt3,
              SessionAggregate::setUserExt3),
          firstBounded(
              FieldAggregation.fromAttribute("network.effective_type"),
              SessionAggregate::getNetworkEffectiveType,
              SessionAggregate::setNetworkEffectiveType));

  private static FieldRule<SessionAggregate> firstBounded(
      FieldAggregation.FieldSource<String> source,
      FieldAggregation.Getter<SessionAggregate, String> getter,
      FieldAggregation.Setter<SessionAggregate, String> setter) {
    return FieldAggregation.firstNonEmpty(
        source, getter, setter, (document, value) -> setter.set(document, bound(document, value)));
  }

  private SessionAggregator() {}

  /** 把一条事件按 Session 规则折叠到当前 keyed state。 */
  public static void add(SessionAggregate document, @Nullable RumEvent event) {
    if (event == null) {
      return;
    }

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

    // ---- URL ----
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
    EventCounting.count(document, RumEventClassification.classify(event, attributes), event.getSpan());
    if ("end".equals(text(attributes, "session.phase"))) {
      document.setNormalCloseSeen(true);
    }
  }

  private static void updateExperienceMetrics(
      SessionAggregate document, @Nullable Map<String, Object> attributes) {
    Double loadingTimeMs = doubleAttribute(attributes, "view.loading_time");
    if (loadingTimeMs != null && Double.isFinite(loadingTimeMs) && loadingTimeMs >= 0D
        && document.getLoadTimeSampleCount() < Integer.MAX_VALUE) {
      long loadingTimeUs = millisecondsToMicros(loadingTimeMs);
      document.setTotalLoadTimeUs(saturatingAdd(document.getTotalLoadTimeUs(), loadingTimeUs));
      document.setLoadTimeSampleCount(document.getLoadTimeSampleCount() + 1);
    }

    String metric =
        SpanAttributes.normalizeKey(
            SpanAttributes.getAttributeStringTrimmed(attributes, "vital.metric"));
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
  private static String bound(SessionAggregate document, @Nullable String value) {
    String normalized = nonBlank(value);
    if (normalized == null || normalized.length() <= document.getMaxStringChars()) {
      return normalized;
    }
    return normalized.substring(0, document.getMaxStringChars());
  }

  /** 将另一个窗口分片的 Session 累加状态合并到目标状态中（用于 Flink Session Window merge）。 */
  public static void merge(SessionAggregate target, SessionAggregate source) {
    if (target == null || source == null) {
      return;
    }
    FieldAggregation.mergeAll(FIELD_RULES, target, source);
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

    EventCounting.merge(target, source);

    mergeLoadTime(target, source);
    target.setMaxLcpUs(Math.max(target.getMaxLcpUs(), source.getMaxLcpUs()));
    target.setMaxCls(Math.max(target.getMaxCls(), source.getMaxCls()));
    target.setMaxInpUs(Math.max(target.getMaxInpUs(), source.getMaxInpUs()));
    target.setNormalCloseSeen(target.isNormalCloseSeen() || source.isNormalCloseSeen());
  }

  private static void mergeLoadTime(SessionAggregate target, SessionAggregate source) {
    int samples = source.getLoadTimeSampleCount();
    int remaining = Integer.MAX_VALUE - target.getLoadTimeSampleCount();
    long total = source.getTotalLoadTimeUs();
    if (samples > remaining) {
      // 只并入剩余容量对应的时长，避免样本数饱和后均值继续增大。先除后乘避免溢出。
      total = total / samples * remaining + total % samples * remaining / samples;
      samples = remaining;
    }
    target.setLoadTimeSampleCount(target.getLoadTimeSampleCount() + samples);
    target.setTotalLoadTimeUs(saturatingAdd(target.getTotalLoadTimeUs(), total));
  }

  @Nullable
  private static String nonBlank(@Nullable String value) {
    if (value == null || value.trim().isEmpty()) {
      return null;
    }
    return value.trim();
  }
}
