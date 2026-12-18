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
import com.tencent.bk.bkmonitor.rum.model.ViewExperienceInput;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.state.ValueState;
import org.apache.flink.api.common.state.ValueStateDescriptor;
import org.apache.flink.api.java.tuple.Tuple3;
import org.apache.flink.streaming.api.functions.KeyedProcessFunction;
import org.apache.flink.util.Collector;
import org.apache.flink.util.OutputTag;

/**
 * 按单个 View 汇总体验指标并在页面结束宽限或空闲超时后一次性发射，避免同一 View 重复计入直方图。
 *
 * <p>收到 {@code view.phase=end} 后等待短宽限（默认 1 分钟）即发射并清理状态；未收到 {@code end} 时按空闲超时
 * （默认 15 分钟）与最长等待上限（默认 30 分钟）兜底。主输出发射 Web Vitals，加载阶段耗时通过
 * {@link #LOAD_PHASES_OUTPUT} 侧输出分流。
 */
final class ViewExperienceFunction
    extends KeyedProcessFunction<String, ViewExperienceInput, ViewExperienceState> {
  private static final long serialVersionUID = 1L;
  static final OutputTag<Tuple3<ViewExperienceState, String, Double>> LOAD_PHASES_OUTPUT =
      new OutputTag<Tuple3<ViewExperienceState, String, Double>>("metrics-load-phases") {};

  // 收到 view.phase=end 后等待最后一条乱序 vital 的宽限时长。
  private final long endGraceMs;
  // 未收到 end 时，距最后一条事件的空闲超时时长。
  private final long idleTimeoutMs;
  // 从页面开始分钟结束起的最长等待上限，防止长挂页面无限续命。
  private final long maxWaitMs;
  private transient ValueState<ViewExperienceState> state;

  ViewExperienceFunction(long endGraceMs, long idleTimeoutMs, long maxWaitMs) {
    this.endGraceMs = endGraceMs;
    this.idleTimeoutMs = idleTimeoutMs;
    this.maxWaitMs = maxWaitMs;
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
      ViewExperienceInput input, Context ctx, Collector<ViewExperienceState> out) throws Exception {
    ViewExperienceState view = state.value();
    boolean existed = view != null;
    if (view == null) {
      view = new ViewExperienceState();
    }
    view.add(input);
    long next = deadline(view);
    if (view.registeredTimer < 0L || next < view.registeredTimer) {
      if (view.registeredTimer >= 0L) {
        ctx.timerService().deleteEventTimeTimer(view.registeredTimer);
      }
      if (next <= ctx.timerService().currentWatermark()) {
        state.clear();
        if (existed) {
          emit(view, ctx, out);
        }
        return;
      }
      ctx.timerService().registerEventTimeTimer(next);
      view.registeredTimer = next;
    }
    state.update(view);
  }

  @Override
  public void onTimer(long timestamp, OnTimerContext ctx, Collector<ViewExperienceState> out)
      throws Exception {
    ViewExperienceState view = state.value();
    if (view == null) {
      return;
    }
    long currentDeadline = deadline(view);
    if (timestamp < currentDeadline) {
      view.registeredTimer = currentDeadline;
      state.update(view);
      ctx.timerService().registerEventTimeTimer(currentDeadline);
      return;
    }
    state.clear();
    emit(view, ctx, out);
  }

  private long deadline(ViewExperienceState view) {
    long maxDeadline = view.minuteEnd + maxWaitMs - 1;
    if (view.endMs < Long.MAX_VALUE) {
      return Math.min(view.endMs + endGraceMs, maxDeadline);
    }
    return Math.min(view.lastMs + idleTimeoutMs, maxDeadline);
  }

  private static void emit(
      ViewExperienceState view,
      KeyedProcessFunction<String, ViewExperienceInput, ViewExperienceState>.Context ctx,
      Collector<ViewExperienceState> out) {
    for (double value : view.vitals) {
      if (!Double.isNaN(value)) {
        out.collect(view);
        break;
      }
    }
    if (view.phases != null && view.initialLoad) {
      for (int i = 0; i < view.phases.length; i++) {
        if (!Double.isNaN(view.phases[i])) {
          ctx.output(
              LOAD_PHASES_OUTPUT,
              Tuple3.of(view, ViewExperienceState.phaseName(i), view.phases[i]));
        }
      }
    }
  }
}
