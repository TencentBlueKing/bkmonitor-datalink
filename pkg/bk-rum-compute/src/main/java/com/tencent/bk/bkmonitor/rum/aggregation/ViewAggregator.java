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
import com.tencent.bk.bkmonitor.rum.model.ViewInput;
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
    add(stats, ViewInput.from(event, maxStringChars), maxStringChars);
  }

  /** 把一条已投影的强类型事件按 View 规则折叠到当前 keyed state，并按 {@code maxStringChars} 截断展示类字段。 */
  public static void add(
      ViewDocument stats, @Nullable ViewInput input, int maxStringChars) {
    if (stats == null || input == null) {
      return;
    }

    // ── 路由身份（不截断）──
    if (isEmpty(stats.getSessionId()) && hasNonBlankText(input.getSessionId())) {
      stats.setSessionId(input.getSessionId());
    }
    if (isEmpty(stats.getAppName()) && hasNonBlankText(input.getAppName())) {
      stats.setAppName(input.getAppName());
    }
    if (stats.getBkBizId() == null && input.getBkBizId() != null) {
      stats.setBkBizId(input.getBkBizId());
    }

    // ── 展示维度（首次非空保留，按 maxStringChars 截断）──
    if (isEmpty(stats.getServiceName()) && hasNonBlankText(input.getServiceName())) {
      stats.setServiceName(truncate(input.getServiceName(), maxStringChars));
    }
    if (isEmpty(stats.getServiceVersion()) && hasNonBlankText(input.getServiceVersion())) {
      stats.setServiceVersion(truncate(input.getServiceVersion(), maxStringChars));
    }
    if (isEmpty(stats.getEnvironment()) && hasNonBlankText(input.getEnvironment())) {
      stats.setEnvironment(truncate(input.getEnvironment(), maxStringChars));
    }
    if (isEmpty(stats.getSdkName()) && hasNonBlankText(input.getSdkName())) {
      stats.setSdkName(truncate(input.getSdkName(), maxStringChars));
    }
    if (isEmpty(stats.getSdkLang()) && hasNonBlankText(input.getSdkLang())) {
      stats.setSdkLang(truncate(input.getSdkLang(), maxStringChars));
    }
    if (isEmpty(stats.getSdkVersion()) && hasNonBlankText(input.getSdkVersion())) {
      stats.setSdkVersion(truncate(input.getSdkVersion(), maxStringChars));
    }
    if (isEmpty(stats.getBrowser()) && hasNonBlankText(input.getBrowser())) {
      stats.setBrowser(truncate(input.getBrowser(), maxStringChars));
    }
    if (isEmpty(stats.getBrowserVersion()) && hasNonBlankText(input.getBrowserVersion())) {
      stats.setBrowserVersion(truncate(input.getBrowserVersion(), maxStringChars));
    }
    if (isEmpty(stats.getOs()) && hasNonBlankText(input.getOs())) {
      stats.setOs(truncate(input.getOs(), maxStringChars));
    }
    if (isEmpty(stats.getDeviceType()) && hasNonBlankText(input.getDeviceType())) {
      stats.setDeviceType(truncate(input.getDeviceType(), maxStringChars));
    }
    if (isEmpty(stats.getUserId()) && hasNonBlankText(input.getUserId())) {
      stats.setUserId(truncate(input.getUserId(), maxStringChars));
    }
    if (isEmpty(stats.getUserExt1()) && hasNonBlankText(input.getUserExt1())) {
      stats.setUserExt1(truncate(input.getUserExt1(), maxStringChars));
    }
    if (isEmpty(stats.getUserExt2()) && hasNonBlankText(input.getUserExt2())) {
      stats.setUserExt2(truncate(input.getUserExt2(), maxStringChars));
    }
    if (isEmpty(stats.getUserExt3()) && hasNonBlankText(input.getUserExt3())) {
      stats.setUserExt3(truncate(input.getUserExt3(), maxStringChars));
    }
    if (isEmpty(stats.getNetworkType()) && hasNonBlankText(input.getNetworkType())) {
      stats.setNetworkType(truncate(input.getNetworkType(), maxStringChars));
    }
    if (stats.getVersion() == null && input.getViewVersion() != null) {
      stats.setVersion(input.getViewVersion());
    }
    if (isEmpty(stats.getViewName()) && hasNonBlankText(input.getViewName())) {
      stats.setViewName(truncate(input.getViewName(), maxStringChars));
    }
    if (isEmpty(stats.getUrlTemplate()) && hasNonBlankText(input.getUrlTemplate())) {
      stats.setUrlTemplate(truncate(input.getUrlTemplate(), maxStringChars));
    }
    if (isEmpty(stats.getPreviousUrlTemplate()) && hasNonBlankText(input.getPreviousUrlTemplate())) {
      stats.setPreviousUrlTemplate(truncate(input.getPreviousUrlTemplate(), maxStringChars));
    }
    if (isEmpty(stats.getViewLoadingType()) && hasNonBlankText(input.getViewLoadingType())) {
      stats.setViewLoadingType(truncate(input.getViewLoadingType(), maxStringChars));
    }
    if (isEmpty(stats.getViewLoadingTimeSource())
        && hasNonBlankText(input.getViewLoadingTimeSource())) {
      stats.setViewLoadingTimeSource(truncate(input.getViewLoadingTimeSource(), maxStringChars));
    }
    if (isEmpty(stats.getViewEndReason()) && hasNonBlankText(input.getViewEndReason())) {
      stats.setViewEndReason(truncate(input.getViewEndReason(), maxStringChars));
    }
    if (stats.getViewLoadingTime() == null && input.getViewLoadingTimeUs() >= 0L) {
      stats.setViewLoadingTime(input.getViewLoadingTimeUs());
    }
    if (stats.getMinStartTime() == null && input.getViewStartTimeUs() > 0L) {
      stats.setMinStartTime(input.getViewStartTimeUs());
    }

    updateVitals(stats, input);
    EventCounting.count(stats, input.getClassification(), input.getLinkCount());
    long eventTime = input.getEventTime();
    long endTime = input.getEndTime() > 0L ? input.getEndTime() : eventTime;
    stats.setLastEventTs(Math.max(stats.getLastEventTs(), eventTime));
    stats.setMaxEndTime(Math.max(stats.getMaxEndTime(), endTime));
    if (stats.getIndexDate() == null && eventTime > 0L) {
      Long minStart = stats.getMinStartTime();
      long indexTime = (minStart != null && minStart > 0L) ? minStart : eventTime;
      stats.setIndexDate(TimeUtils.toUtcDate(indexTime));
    }
    if (input.isViewEnd()) {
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

  private static boolean isEmpty(@Nullable String value) {
    return value == null || value.isEmpty();
  }

  private static boolean hasNonBlankText(@Nullable String value) {
    return value != null && !value.trim().isEmpty();
  }

  @Nullable
  private static String truncate(@Nullable String value, int maxChars) {
    if (value == null || maxChars <= 0 || value.length() <= maxChars) {
      return value;
    }
    return value.substring(0, maxChars);
  }

  @Nullable
  private static String strAttr(@Nullable Map<String, Object> attributes, String key) {
    return SpanAttributes.getAttributeStringTrimmed(attributes, key);
  }

  @Nullable
  private static Long lngAttr(@Nullable Map<String, Object> attributes, String key) {
    return SpanAttributes.getAttributeLong(attributes, key);
  }

  private static void updateVitals(ViewDocument stats, ViewInput input) {
    switch (input.getVitalKind()) {
      case ViewInput.VITAL_FCP:
        if (stats.getFcp() == null && input.getVitalMicros() >= 0L) {
          stats.setFcp(input.getVitalMicros());
        }
        break;
      case ViewInput.VITAL_TTFB:
        if (stats.getTtfb() == null && input.getVitalMicros() >= 0L) {
          stats.setTtfb(input.getVitalMicros());
        }
        break;
      case ViewInput.VITAL_CLS:
        if (input.getVitalCls() >= 0D) {
          stats.setCls(Math.max(stats.getCls(), input.getVitalCls()));
        }
        break;
      case ViewInput.VITAL_INP:
        if (input.getVitalMicros() >= 0L) {
          stats.setInp(Math.max(stats.getInp(), input.getVitalMicros()));
        }
        break;
      case ViewInput.VITAL_LCP:
        if (input.getVitalMicros() >= 0L) {
          stats.setLcp(Math.max(stats.getLcp(), input.getVitalMicros()));
        }
        break;
      default:
        break;
    }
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
