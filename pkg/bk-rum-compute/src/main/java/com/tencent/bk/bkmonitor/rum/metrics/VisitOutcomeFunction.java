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

import com.tencent.bk.bkmonitor.rum.identity.RumEntityKey;
import com.tencent.bk.bkmonitor.rum.model.MetricInputEvent;
import com.tencent.bk.bkmonitor.rum.model.OutcomeInput;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import javax.annotation.Nullable;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.state.ValueState;
import org.apache.flink.api.common.state.ValueStateDescriptor;
import org.apache.flink.api.java.tuple.Tuple3;
import org.apache.flink.streaming.api.functions.KeyedProcessFunction;
import org.apache.flink.util.Collector;

/** 每个页面或会话窗口只派生一次结果。错误立即发射，成功等水位线确认结束或超时。 */
final class VisitOutcomeFunction
    extends KeyedProcessFunction<String, OutcomeInput, Tuple3<MetricInputEvent, String, Long>> {
  private static final long serialVersionUID = 1L;

  /** 只有实体自身的生命周期事件能结束对应窗口，页面结束不能关闭整个会话。 */
  enum Scope {
    VIEW("view", "view.phase"),
    SESSION("session", "session.phase");

    final String spanType;
    final String phaseKey;

    Scope(String spanType, String phaseKey) {
      this.spanType = spanType;
      this.phaseKey = phaseKey;
    }

    boolean accepts(RumEvent event) {
      var span = event.getSpan();
      if (span == null
          || event.getEventTime() <= 0
          || span.getBkBizId() == null
          || span.getAppName() == null
          || span.getAppName().isBlank()) {
        return false;
      }
      return this == SESSION
          ? event.hasSessionAndTime()
          : !event.viewId().isEmpty();
    }

    String key(RumEvent event) {
      String id = this == SESSION ? event.sessionIdForKey() : event.viewId();
      return RumEntityKey.of(event.getSpan(), id);
    }

    OutcomeInput toInput(RumEvent event, int maxChars) {
      return OutcomeInput.from(
          event, key(event), spanType, phaseKey, this == SESSION, maxChars);
    }
  }

  private final Scope scope;
  private final long gapMs;
  private final long maxDurationMs;
  private transient ValueState<Visit> state;

  /** 时间均为事件时间毫秒。结果发出后释放维度，仅保留防止重复计数的状态。 */
  public static class Visit {
    @Nullable public MetricInputEvent labels;
    public boolean startSeen;
    public boolean emitted;
    public long firstMs;
    public long lastMs;
    public long endMs = Long.MAX_VALUE;
    /** 当前已注册的事件时间定时器；采用延迟更新策略避免每条事件反复删建定时器。 */
    public long registeredTimer = -1L;
  }

  VisitOutcomeFunction(Scope scope, long gapMs, long maxDurationMs) {
    this.scope = scope;
    this.gapMs = gapMs;
    this.maxDurationMs = maxDurationMs;
  }

  @Override
  public void open(OpenContext context) {
    state =
        getRuntimeContext()
            .getState(new ValueStateDescriptor<>(scope.spanType + "-outcome", Visit.class));
  }

  @Override
  public void processElement(
      OutcomeInput input, Context ctx, Collector<Tuple3<MetricInputEvent, String, Long>> out)
      throws Exception {
    long now = input.getEventTimeMs();
    // 水位线已确认的事件不能重开已结算的窗口。
    if (now <= ctx.timerService().currentWatermark()) {
      return;
    }
    Visit visit = state.value();
    // 快速回放时水位线可能还没推进，新一轮访问不能沿用上一窗口的结果。
    if (visit != null && (now > visit.lastMs + gapMs || now >= visit.firstMs + maxDurationMs)) {
      if (visit.registeredTimer >= 0L) {
        ctx.timerService().deleteEventTimeTimer(visit.registeredTimer);
      }
      if (!visit.emitted) {
        emit(visit, deadline(visit), MetricInputEvent.CODE_TYPE_SUCCESS, out);
      }
      visit = null;
    }
    if (visit == null) {
      visit = new Visit();
      visit.firstMs = now;
    }
    visit.lastMs = Math.max(visit.lastMs, now);
    if (!visit.emitted) {
      boolean start = input.isStart();
      if (!visit.startSeen && (start || visit.labels == null || now < visit.firstMs)) {
        visit.labels = input.toCommonLabels();
        visit.startSeen = start;
      }
      visit.firstMs = Math.min(visit.firstMs, now);
      if (input.isError()) {
        emit(visit, now, MetricInputEvent.CODE_TYPE_EXCEPTION, out);
      } else if (input.isEnd()) {
        visit.endMs = Math.min(visit.endMs, now);
      }
    }
    long next = deadline(visit);
    // 仅在首次注册或截止时间提前（如收到 end）时更新定时器；后移由 onTimer 延迟续期，消除高频删建定时器开销。
    if (visit.registeredTimer < 0L || next < visit.registeredTimer) {
      if (visit.registeredTimer >= 0L) {
        ctx.timerService().deleteEventTimeTimer(visit.registeredTimer);
      }
      ctx.timerService().registerEventTimeTimer(next);
      visit.registeredTimer = next;
    }
    state.update(visit);
  }

  private long expiry(Visit visit) {
    return Math.min(visit.lastMs + gapMs, visit.firstMs + maxDurationMs);
  }

  private long deadline(Visit visit) {
    return visit.emitted ? expiry(visit) : Math.min(visit.endMs, expiry(visit));
  }

  @Override
  public void onTimer(
      long timestamp, OnTimerContext ctx, Collector<Tuple3<MetricInputEvent, String, Long>> out)
      throws Exception {
    Visit visit = state.value();
    if (visit == null) {
      return;
    }
    long currentDeadline = deadline(visit);
    if (timestamp < currentDeadline) {
      visit.registeredTimer = currentDeadline;
      state.update(visit);
      ctx.timerService().registerEventTimeTimer(currentDeadline);
      return;
    }
    if (!visit.emitted) {
      emit(visit, currentDeadline, MetricInputEvent.CODE_TYPE_SUCCESS, out);
    }
    // 显式结束后仍可能收到重复快照，保留已输出标记直到空闲或达到时长上限。
    long exp = expiry(visit);
    if (timestamp < exp) {
      visit.registeredTimer = exp;
      state.update(visit);
      ctx.timerService().registerEventTimeTimer(exp);
    } else {
      state.clear();
    }
  }

  private static void emit(
      Visit visit, long time, String result, Collector<Tuple3<MetricInputEvent, String, Long>> out) {
    long minuteEnd = (time / TimeUtils.MINUTE_TO_MS + 1) * TimeUtils.MINUTE_TO_MS;
    out.collect(Tuple3.of(visit.labels, result, minuteEnd));
    visit.emitted = true;
    visit.labels = null;
  }
}
