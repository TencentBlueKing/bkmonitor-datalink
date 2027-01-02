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
package com.tencent.bk.bkmonitor.rum.model;

import static com.tencent.bk.bkmonitor.rum.model.MetricInputEvent.parseNonNegativeDouble;

import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.Arrays;
import java.util.Map;
import javax.annotation.Nullable;

/**
 * 页面体验分支的轻量 POJO 输入模型，在 {@code keyBy} 前完成属性与阶段耗时提取，避免原始 {@link RumEvent}（含 {@code Map<String, Object>}）跨网络触发 Kryo 序列化。
 */
public class ViewExperienceInput {

  public static final int VITAL_COUNT = 5;
  public static final int PHASE_COUNT = 9;

  private static final String[] VITALS = {"lcp", "inp", "cls", "fcp", "ttfb"};
  private static final String[] WEB_KEYS = {
    "web_vitals.lcp", "web_vitals.inp", "web_vitals.cls", "web_vitals.fcp", "web_vitals.ttfb"
  };

  public String entityKey = "";
  public long eventTimeMs;
  public boolean start;
  public boolean end;
  public boolean initialLoad;
  public String loadingType = "";
  @Nullable public MetricInputEvent labels;
  /** 长度为 5，{@code Double.NaN} 表示本事件无对应 vital；整条事件无 vital 时为 {@code null}。 */
  @Nullable public double[] vitals;
  /** 长度为 9，{@code Double.NaN} 表示本事件无对应阶段耗时；非 view 事件或无有效阶段时为 {@code null}。 */
  @Nullable public double[] phases;

  public ViewExperienceInput() {}

  public String getEntityKey() {
    return entityKey;
  }

  /** 从原始 {@link RumEvent} 提取页面体验所需字段。 */
  public static ViewExperienceInput from(RumEvent event, String entityKey, int maxChars) {
    return fromCommon(event, entityKey, maxChars, MetricInputEvent.commonLabels(event, maxChars));
  }

  /** 复用已提取的公共维度提取页面体验字段，避免重复解析 18 个公共维度。 */
  public static ViewExperienceInput fromCommon(
      RumEvent event, String entityKey, int maxChars, MetricInputEvent commonLabels) {
    ViewExperienceInput input = new ViewExperienceInput();
    input.entityKey = entityKey;
    input.eventTimeMs = event.getEventTime() / TimeUtils.US_TO_MS;
    input.labels = commonLabels;

    Map<String, Object> attrs = event.getSpan().getAttributes();
    if (attrs == null || attrs.isEmpty()) {
      return input;
    }

    Object phase = attrs.get("view.phase");
    boolean hasViewPhase = phase != null;
    input.start = "start".equals(phase);
    input.end = "end".equals(phase);

    String loading = SpanAttributes.getAttributeStringTrimmed(attrs, "view.loading_type");
    if (loading != null && !loading.isEmpty()) {
      input.initialLoad = "initial_load".equals(loading);
      input.loadingType = MetricInputEvent.truncate(loading, maxChars);
    }

    extractVitals(attrs, input);
    if (hasViewPhase && (input.initialLoad || input.loadingType.isEmpty())) {
      extractPhases(attrs, input);
    }
    return input;
  }

  private static void extractVitals(Map<String, Object> attrs, ViewExperienceInput input) {
    String metric =
        SpanAttributes.normalizeKey(SpanAttributes.getAttributeString(attrs, "vital.metric"));
    Object vitalValue = metric.isEmpty() ? null : attrs.get("vital.value");
    double[] extracted = null;

    for (int i = 0; i < VITAL_COUNT; i++) {
      if (!metric.isEmpty() && VITALS[i].equals(metric)) {
        extracted = updateVital(extracted, i, vitalValue);
      }
      Object webRaw = attrs.get(WEB_KEYS[i]);
      if (webRaw != null) {
        extracted = updateVital(extracted, i, webRaw);
      }
    }
    input.vitals = extracted;
  }

  @Nullable
  private static double[] updateVital(@Nullable double[] extracted, int index, @Nullable Object raw) {
    Double value = parseNonNegativeDouble(raw);
    if (value == null) {
      return extracted;
    }
    double sample = index == 2 ? value : value / 1000.0; // index 2 is CLS (dimensionless)
    if (extracted == null) {
      extracted = initNaN(VITAL_COUNT);
    }
    if (Double.isNaN(extracted[index]) || sample > extracted[index]) {
      extracted[index] = sample;
    }
    return extracted;
  }

  private static void extractPhases(Map<String, Object> attrs, ViewExperienceInput input) {
    Double navigation = parseNonNegativeDouble(attrs.get("timing.start_time"));
    Double dns = parseNonNegativeDouble(attrs.get("timing.domain_lookup_start"));
    Double connect = parseNonNegativeDouble(attrs.get("timing.connect_start"));
    Double secure = parseNonNegativeDouble(attrs.get("timing.secure_connection_start"));
    Double connected = parseNonNegativeDouble(attrs.get("timing.connect_end"));
    Double response = parseNonNegativeDouble(attrs.get("timing.response_start"));
    Double downloaded = parseNonNegativeDouble(attrs.get("timing.response_end"));
    Double interactive = parseNonNegativeDouble(attrs.get("timing.dom_interactive"));
    Double loaded = parseNonNegativeDouble(attrs.get("timing.load_event_end"));

    double[] p = null;
    p = recordPhase(p, 0, navigation, dns);
    p = recordPhase(p, 1, dns, parseNonNegativeDouble(attrs.get("timing.domain_lookup_end")));
    // Resource Timing 用 0 表示无 TLS，缺字段时不能推断连接类型。
    if (connect != null && connected != null && connected >= connect) {
      if (connected.equals(connect) || (secure != null && secure == 0)) {
        p = recordPhase(p, 2, connect, connected);
        p = recordPhase(p, 3, connected, connected);
      } else if (secure != null && connect <= secure && secure <= connected) {
        p = recordPhase(p, 2, connect, secure);
        p = recordPhase(p, 3, secure, connected);
      }
    }
    p = recordPhase(p, 4, parseNonNegativeDouble(attrs.get("timing.request_start")), response);
    p = recordPhase(p, 5, response, downloaded);
    p = recordPhase(p, 6, downloaded, interactive);
    if (loaded != null && loaded > 0) {
      p = recordPhase(p, 7, interactive, loaded);
    }
    if ("auto".equals(attrs.get("view.loading_time_source")) && loaded != null && loaded > 0) {
      Double loadingTime = parseNonNegativeDouble(attrs.get("view.loading_time"));
      if (loadingTime != null && loadingTime > 0) {
        p = recordPhase(p, 8, loaded, Math.max(loaded, loadingTime));
      }
    }
    input.phases = p;
  }

  @Nullable
  private static double[] recordPhase(
      @Nullable double[] phases, int index, @Nullable Double start, @Nullable Double end) {
    if (start == null || end == null || end < start) {
      return phases;
    }
    if (phases == null) {
      phases = initNaN(PHASE_COUNT);
    }
    if (Double.isNaN(phases[index])) {
      phases[index] = (end - start) / 1000.0;
    }
    return phases;
  }

  public static double[] initNaN(int size) {
    double[] arr = new double[size];
    Arrays.fill(arr, Double.NaN);
    return arr;
  }
}
