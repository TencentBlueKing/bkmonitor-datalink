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

import com.tencent.bk.bkmonitor.rum.model.MetricInputEvent;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.ViewExperienceInput;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import javax.annotation.Nullable;

/** 每个 View 只保存固定数量的候选值，不保留原始 Span 或事件列表。 */
public class ViewExperienceState {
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
  // 最近一次事件时间（毫秒），用于无 end 时的空闲超时判断。
  public long lastMs;
  // 首次收到 view.phase=end 的事件时间（毫秒），未收到时为 Long.MAX_VALUE。
  public long endMs = Long.MAX_VALUE;
  // 当前已注册的事件时间定时器；采用延迟更新策略避免每条事件反复删建定时器。
  public long registeredTimer = -1L;
  // 是否已收到 start 快照。仅收到更新或性能事件时也可能已有开始时间。
  public boolean startSeen;
  // 按截断前的 loading_type 判断是否首次导航，决定是否输出加载阶段。
  public boolean initialLoad;
  // 每项保留当前 View 的最大有效值（顺序：lcp, inp, cls, fcp, ttfb）。CLS 无量纲，其余为秒，Double.NaN 表示尚无样本。
  public double[] vitals = ViewExperienceInput.initNaN(ViewExperienceInput.VITAL_COUNT);
  // 首次得到有效阶段耗时才分配数组。每阶段保留首个有效值（秒），0 是有效耗时，Double.NaN 表示尚无样本。
  @Nullable public double[] phases;

  /** 获取与阶段耗时数组对应的维度名。 */
  public static String phaseName(int index) {
    return PHASES[index];
  }

  /** 兼容测试与直接调用：先投影为 {@link ViewExperienceInput} 再合入状态。 */
  public void add(RumEvent event, int maxChars) {
    add(ViewExperienceInput.from(event, "", maxChars));
  }

  /** 优先用开始快照固定分组。若先收到 vital，允许乱序到达的开始快照校正归属分钟。 */
  public void add(ViewExperienceInput input) {
    boolean start = !startSeen && input.start;
    long ms = input.eventTimeMs;
    lastMs = Math.max(lastMs, ms);
    if (input.end) {
      endMs = Math.min(endMs, ms);
    }
    long end = (ms / TimeUtils.MINUTE_TO_MS + 1) * TimeUtils.MINUTE_TO_MS;
    if (!startSeen && (start || minuteEnd == 0 || end < minuteEnd)) {
      minuteEnd = end;
      labels = input.labels;
      startSeen = start;
    }
    if (!input.loadingType.isEmpty() && (start || loadingType.isEmpty())) {
      initialLoad = input.initialLoad;
      loadingType = input.loadingType;
    }
    if (input.vitals != null) {
      for (int i = 0; i < vitals.length; i++) {
        double sample = input.vitals[i];
        if (!Double.isNaN(sample) && (Double.isNaN(vitals[i]) || sample > vitals[i])) {
          vitals[i] = sample;
        }
      }
    }
    // 更新快照可能早于 start 到达。加载类型尚未知时先保留候选，最终只输出首次导航。
    if ((initialLoad || loadingType.isEmpty()) && input.phases != null) {
      if (phases == null) {
        phases = ViewExperienceInput.initNaN(PHASES.length);
      }
      for (int i = 0; i < PHASES.length; i++) {
        if (Double.isNaN(phases[i]) && !Double.isNaN(input.phases[i])) {
          phases[i] = input.phases[i];
        }
      }
    }
  }
}
