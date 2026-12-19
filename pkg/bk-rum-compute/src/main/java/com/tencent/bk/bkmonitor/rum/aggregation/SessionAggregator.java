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
import com.tencent.bk.bkmonitor.rum.model.SessionInput;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.List;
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
    add(document, SessionInput.from(event, document.getMaxStringChars()));
  }

  /** 把一条已投影的强类型事件按 Session 规则折叠到当前 keyed state。 */
  public static void add(SessionAggregate document, @Nullable SessionInput input) {
    if (input == null) {
      return;
    }

    // ── 路由身份（不截断）──
    if (isEmpty(document.getSessionId()) && hasNonBlankText(input.getSessionId())) {
      document.setSessionId(input.getSessionId());
    }
    if (isEmpty(document.getAppName()) && hasNonBlankText(input.getAppName())) {
      document.setAppName(input.getAppName());
    }
    if (document.getBkBizId() == null && input.getBkBizId() != null) {
      document.setBkBizId(input.getBkBizId());
    }

    // ── 展示维度（首次非空保留；SessionInput 已 trim 并截断，此处仅做长度上限保护，不再二次 trim）──
    if (isEmpty(document.getServiceName()) && hasNonBlankText(input.getServiceName())) {
      document.setServiceName(truncate(document, input.getServiceName()));
    }
    if (isEmpty(document.getServiceVersion()) && hasNonBlankText(input.getServiceVersion())) {
      document.setServiceVersion(truncate(document, input.getServiceVersion()));
    }
    if (isEmpty(document.getEnvironment()) && hasNonBlankText(input.getEnvironment())) {
      document.setEnvironment(truncate(document, input.getEnvironment()));
    }
    if (isEmpty(document.getSdkName()) && hasNonBlankText(input.getSdkName())) {
      document.setSdkName(truncate(document, input.getSdkName()));
    }
    if (isEmpty(document.getSdkLang()) && hasNonBlankText(input.getSdkLang())) {
      document.setSdkLang(truncate(document, input.getSdkLang()));
    }
    if (isEmpty(document.getSdkVersion()) && hasNonBlankText(input.getSdkVersion())) {
      document.setSdkVersion(truncate(document, input.getSdkVersion()));
    }
    if (isEmpty(document.getBrowser()) && hasNonBlankText(input.getBrowser())) {
      document.setBrowser(truncate(document, input.getBrowser()));
    }
    if (isEmpty(document.getBrowserVersion()) && hasNonBlankText(input.getBrowserVersion())) {
      document.setBrowserVersion(truncate(document, input.getBrowserVersion()));
    }
    if (isEmpty(document.getOs()) && hasNonBlankText(input.getOs())) {
      document.setOs(truncate(document, input.getOs()));
    }
    if (isEmpty(document.getDeviceType()) && hasNonBlankText(input.getDeviceType())) {
      document.setDeviceType(truncate(document, input.getDeviceType()));
    }
    if (isEmpty(document.getUserId()) && hasNonBlankText(input.getUserId())) {
      document.setUserId(truncate(document, input.getUserId()));
    }
    if (isEmpty(document.getUserExt1()) && hasNonBlankText(input.getUserExt1())) {
      document.setUserExt1(truncate(document, input.getUserExt1()));
    }
    if (isEmpty(document.getUserExt2()) && hasNonBlankText(input.getUserExt2())) {
      document.setUserExt2(truncate(document, input.getUserExt2()));
    }
    if (isEmpty(document.getUserExt3()) && hasNonBlankText(input.getUserExt3())) {
      document.setUserExt3(truncate(document, input.getUserExt3()));
    }
    if (isEmpty(document.getNetworkEffectiveType())
        && hasNonBlankText(input.getNetworkEffectiveType())) {
      document.setNetworkEffectiveType(truncate(document, input.getNetworkEffectiveType()));
    }

    // ---- 时间范围 ----
    long eventTime = input.getEventTime();
    long endTime = input.getEndTime() > 0L ? input.getEndTime() : eventTime;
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
    String viewUrlTemplate = input.getViewUrlTemplate();
    if (hasNonBlankText(viewUrlTemplate)) {
      String boundedUrl = truncate(document, viewUrlTemplate);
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
    updateExperienceMetrics(document, input);
    EventCounting.count(document, input.getClassification(), input.getLinkCount());
    if (input.isSessionEnd()) {
      document.setNormalCloseSeen(true);
    }
  }

  private static void updateExperienceMetrics(SessionAggregate document, SessionInput input) {
    long loadingTimeUs = input.getLoadingTimeUs();
    if (loadingTimeUs >= 0L && document.getLoadTimeSampleCount() < Integer.MAX_VALUE) {
      document.setTotalLoadTimeUs(saturatingAdd(document.getTotalLoadTimeUs(), loadingTimeUs));
      document.setLoadTimeSampleCount(document.getLoadTimeSampleCount() + 1);
    }
    if (input.getLcpUs() >= 0L) {
      document.setMaxLcpUs(Math.max(document.getMaxLcpUs(), input.getLcpUs()));
    }
    if (input.getInpUs() >= 0L) {
      document.setMaxInpUs(Math.max(document.getMaxInpUs(), input.getInpUs()));
    }
    if (input.getCls() >= 0D) {
      document.setMaxCls(Math.max(document.getMaxCls(), input.getCls()));
    }
  }

  private static boolean isEmpty(@Nullable String value) {
    return value == null || value.isEmpty();
  }

  private static boolean hasNonBlankText(@Nullable String value) {
    return value != null && !value.trim().isEmpty();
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
  private static String truncate(SessionAggregate document, @Nullable String value) {
    if (value == null || value.length() <= document.getMaxStringChars()) {
      return value;
    }
    return value.substring(0, document.getMaxStringChars());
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
