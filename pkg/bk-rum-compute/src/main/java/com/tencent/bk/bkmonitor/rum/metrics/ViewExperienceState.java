// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance
// with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License
// is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See
// the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import static com.tencent.bk.bkmonitor.rum.model.MetricInputEvent.parseNonNegativeDouble;

import com.tencent.bk.bkmonitor.rum.model.MetricInputEvent;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.Map;
import javax.annotation.Nullable;

/** 每个 View 只保存固定数量的候选值，不保留原始 Span 或事件列表。 */
public class ViewExperienceState {
  // VITALS、WEB_KEYS 和 vitals 按位置对应。调整顺序时同步修改 MetricsPipeline 中从 1 开始的 SQL 下标。
  private static final String[] VITALS = {"lcp", "inp", "cls", "fcp", "ttfb"};
  private static final String[] WEB_KEYS = {
    "web_vitals.lcp", "web_vitals.inp", "web_vitals.cls", "web_vitals.fcp", "web_vitals.ttfb"
  };

  // 顺序对应 addPhases 中的阶段编号，也是输出 load_phase 标签的依据。
  private static final String[] PHASES = {
    "prepare",
    "dns",
    "tcp",
    "tls",
    "first_byte",
    "download",
    "dom_parse",
    "resource_load",
    "page_stable"
  };

  // 优先使用首次收到的 start 快照维度。此前暂用归属分钟最早的事件维度。
  @Nullable public MetricInputEvent labels;
  public String loadingType = "";
  // 页面开始分钟的右边界（毫秒），0 表示尚未确定。延迟输出不会改变该时间戳。
  public long minuteEnd;
  // 是否已收到 start 快照。仅收到更新或性能事件时也可能已有开始时间。
  public boolean startSeen;
  // 按截断前的 loading_type 判断是否首次导航，决定是否输出加载阶段。
  public boolean initialLoad;
  // 每项保留当前 View 的最大有效值。CLS 无量纲，其余为秒，null 表示尚无样本。
  public Double[] vitals = new Double[VITALS.length];
  // 首次得到有效阶段耗时才分配数组。每阶段保留首个有效值（秒），0 是有效耗时。
  @Nullable public Double[] phases;

  /** 获取与阶段耗时数组对应的维度名。 */
  public static String phaseName(int index) {
    return PHASES[index];
  }

  /** 优先用开始快照固定分组。若先收到 vital，允许乱序到达的开始快照校正归属分钟。 */
  public void add(RumEvent event, int maxChars) {
    Map<String, Object> attrs = event.getSpan().getAttributes();
    boolean start = !startSeen && "start".equals(attrs.get("view.phase"));
    Double started = parseNonNegativeDouble(attrs.get("view.started_at"));
    long ms =
        started != null
                && started > 0
                && started <= TimeUtils.MAX_VALID_EPOCH_US / TimeUtils.US_TO_MS
            ? started.longValue()
            : event.getEventTime() / TimeUtils.US_TO_MS;
    long end = (ms / TimeUtils.MINUTE_TO_MS + 1) * TimeUtils.MINUTE_TO_MS;
    if (!startSeen && (start || minuteEnd == 0 || end < minuteEnd)) {
      minuteEnd = end;
      labels = MetricInputEvent.commonLabels(event, maxChars);
      startSeen = start;
    }
    String loading = SpanAttributes.getAttributeStringTrimmed(attrs, "view.loading_type");
    if (loading != null && !loading.isEmpty() && (start || loadingType.isEmpty())) {
      initialLoad = "initial_load".equals(loading);
      loadingType = MetricInputEvent.truncate(loading, maxChars);
    }
    String metric =
        SpanAttributes.normalizeKey(
            SpanAttributes.getAttributeString(attrs, "vital.metric"));
    for (int i = 0; i < VITALS.length; i++) {
      String name = VITALS[i];
      if (name.equals(metric)) {
        update(i, attrs.get("vital.value"));
      }
      if (attrs.containsKey(WEB_KEYS[i])) {
        update(i, attrs.get(WEB_KEYS[i]));
      }
    }
    // 更新快照可能早于 start 到达。加载类型尚未知时先保留候选，最终只输出首次导航。
    if ((initialLoad || loadingType.isEmpty()) && attrs.containsKey("view.phase")) {
      addPhases(attrs);
    }
  }

  private void update(int index, @Nullable Object raw) {
    Double value = parseNonNegativeDouble(raw);
    if (value == null) {
      return;
    }
    double sample = "cls".equals(VITALS[index]) ? value : value / 1000.0;
    if (vitals[index] == null || sample > vitals[index]) {
      vitals[index] = sample;
    }
  }

  private void addPhases(Map<String, Object> attrs) {
    Double navigation = parseNonNegativeDouble(attrs.get("timing.start_time"));
    Double dns = parseNonNegativeDouble(attrs.get("timing.domain_lookup_start"));
    Double connect = parseNonNegativeDouble(attrs.get("timing.connect_start"));
    Double secure = parseNonNegativeDouble(attrs.get("timing.secure_connection_start"));
    Double connected = parseNonNegativeDouble(attrs.get("timing.connect_end"));
    Double response = parseNonNegativeDouble(attrs.get("timing.response_start"));
    Double downloaded = parseNonNegativeDouble(attrs.get("timing.response_end"));
    Double interactive = parseNonNegativeDouble(attrs.get("timing.dom_interactive"));
    Double loaded = parseNonNegativeDouble(attrs.get("timing.load_event_end"));
    phase(0, navigation, dns);
    phase(1, dns, parseNonNegativeDouble(attrs.get("timing.domain_lookup_end")));
    // Resource Timing 用 0 表示无 TLS，缺字段时不能推断连接类型。
    if (connect != null && connected != null && connected >= connect) {
      if (connected.equals(connect) || (secure != null && secure == 0)) {
        phase(2, connect, connected);
        phase(3, connected, connected);
      } else if (secure != null && connect <= secure && secure <= connected) {
        phase(2, connect, secure);
        phase(3, secure, connected);
      }
    }
    phase(4, parseNonNegativeDouble(attrs.get("timing.request_start")), response);
    phase(5, response, downloaded);
    phase(6, downloaded, interactive);
    if (loaded != null && loaded > 0) {
      phase(7, interactive, loaded);
    }
    // loading_time 和 load_event_end 共用初始 View 起点，page_stable 只统计 load 结束后的稳定耗时。
    if ("auto".equals(attrs.get("view.loading_time_source")) && loaded != null && loaded > 0) {
      Double loadingTime = parseNonNegativeDouble(attrs.get("view.loading_time"));
      if (loadingTime != null && loadingTime > 0) {
        phase(8, loaded, Math.max(loaded, loadingTime));
      }
    }
  }

  private void phase(int index, @Nullable Double start, @Nullable Double end) {
    if (start == null || end == null || end < start) {
      return;
    }
    if (phases == null) {
      phases = new Double[PHASES.length];
    }
    if (phases[index] == null) {
      phases[index] = (end - start) / 1000.0;
    }
  }
}
