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

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.state.ValueState;
import org.apache.flink.api.common.state.ValueStateDescriptor;
import org.apache.flink.api.java.tuple.Tuple3;
import org.apache.flink.streaming.api.functions.KeyedProcessFunction;
import org.apache.flink.util.Collector;

/** 在开始分钟的修正截止点统一发射最终样本，避免 VM 对同时间戳的修正重复求和。 */
final class ViewExperienceFunction
    extends KeyedProcessFunction<String, RumEvent, Tuple3<ViewExperienceState, String, Double>> {
  private static final long serialVersionUID = 1L;
  private final int maxChars;
  // 从页面开始分钟结束起等待后续样本的时长。水位线到达截止点后输出并清理状态。
  private final long delayMs;
  private transient ValueState<ViewExperienceState> state;

  ViewExperienceFunction(int maxChars, long delayMs) {
    this.maxChars = maxChars;
    this.delayMs = delayMs;
  }

  static boolean accepts(RumEvent event) {
    if (!VisitOutcomeFunction.Scope.VIEW.accepts(event)) {
      return false;
    }
    String type = event.normalizedSpanType();
    return "view".equals(type) || "vital".equals(type);
  }

  @Override
  public void open(OpenContext context) {
    state =
        getRuntimeContext()
            .getState(new ValueStateDescriptor<>("experience", ViewExperienceState.class));
  }

  @Override
  public void processElement(
      RumEvent event, Context ctx, Collector<Tuple3<ViewExperienceState, String, Double>> out)
      throws Exception {
    ViewExperienceState view = state.value();
    if (view == null) {
      view = new ViewExperienceState();
    }
    long previous = view.minuteEnd;
    view.add(event, maxChars);
    if (previous != view.minuteEnd) {
      if (previous > 0) {
        ctx.timerService().deleteEventTimeTimer(previous + delayMs - 1);
      }
      long deadline = view.minuteEnd + delayMs - 1;
      if (deadline <= ctx.timerService().currentWatermark()) {
        state.clear();
        return;
      }
      ctx.timerService().registerEventTimeTimer(deadline);
    }
    state.update(view);
  }

  @Override
  public void onTimer(
      long timestamp, OnTimerContext ctx, Collector<Tuple3<ViewExperienceState, String, Double>> out)
      throws Exception {
    ViewExperienceState view = state.value();
    state.clear();
    for (Double value : view.vitals) {
      if (value != null) {
        out.collect(Tuple3.of(view, "", 0.0));
        break;
      }
    }
    if (view.phases != null && view.initialLoad) {
      for (int i = 0; i < view.phases.length; i++) {
        if (view.phases[i] != null) {
          out.collect(Tuple3.of(view, ViewExperienceState.phaseName(i), view.phases[i]));
        }
      }
    }
  }
}
