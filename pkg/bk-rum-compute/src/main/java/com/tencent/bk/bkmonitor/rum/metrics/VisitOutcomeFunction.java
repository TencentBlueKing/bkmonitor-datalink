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
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import com.tencent.bk.bkmonitor.rum.util.TimeUtils;
import java.util.Map;
import javax.annotation.Nullable;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.api.common.state.ValueState;
import org.apache.flink.api.common.state.ValueStateDescriptor;
import org.apache.flink.api.java.tuple.Tuple3;
import org.apache.flink.streaming.api.functions.KeyedProcessFunction;
import org.apache.flink.util.Collector;

/** 每个页面或会话窗口只派生一次结果。错误立即发射，成功等水位线确认结束或超时。 */
final class VisitOutcomeFunction
    extends KeyedProcessFunction<String, RumEvent, Tuple3<MetricInputEvent, String, Long>> {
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
  }

  private final Scope scope;
  private final int maxChars;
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
  }

  VisitOutcomeFunction(Scope scope, int maxChars, long gapMs, long maxDurationMs) {
    this.scope = scope;
    this.maxChars = maxChars;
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
      RumEvent event, Context ctx, Collector<Tuple3<MetricInputEvent, String, Long>> out)
      throws Exception {
    long now = event.getEventTime() / TimeUtils.US_TO_MS;
    // 水位线已确认的事件不能重开已结算的窗口。
    if (now <= ctx.timerService().currentWatermark()) {
      return;
    }
    Visit visit = state.value();
    long previous = visit == null ? -1 : deadline(visit);
    // 快速回放时水位线可能还没推进，新一轮访问不能沿用上一窗口的结果。
    if (visit != null && (now > visit.lastMs + gapMs || now >= visit.firstMs + maxDurationMs)) {
      ctx.timerService().deleteEventTimeTimer(previous);
      if (!visit.emitted) {
        emit(visit, previous, MetricInputEvent.CODE_TYPE_SUCCESS, out);
      }
      visit = null;
      previous = -1;
    }
    if (visit == null) {
      visit = new Visit();
      visit.firstMs = now;
    }
    visit.lastMs = Math.max(visit.lastMs, now);
    if (!visit.emitted) {
      Map<String, Object> attrs = event.getSpan().getAttributes();
      String type = event.normalizedSpanType();
      String phase =
          scope.spanType.equals(type)
              ? SpanAttributes.getAttributeStringTrimmed(attrs, scope.phaseKey)
              : null;
      boolean start = "start".equals(phase) || (scope == Scope.SESSION && "rotate".equals(phase));
      if (!visit.startSeen && (start || visit.labels == null || now < visit.firstMs)) {
        visit.labels = MetricInputEvent.commonLabels(event, maxChars);
        visit.startSeen = start;
      }
      visit.firstMs = Math.min(visit.firstMs, now);
      if ("error".equals(type)) {
        emit(visit, now, MetricInputEvent.CODE_TYPE_EXCEPTION, out);
      } else if ("end".equals(phase)) {
        visit.endMs = Math.min(visit.endMs, now);
      }
    }
    long next = deadline(visit);
    if (previous != next) {
      if (previous >= 0) {
        ctx.timerService().deleteEventTimeTimer(previous);
      }
      ctx.timerService().registerEventTimeTimer(next);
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
    if (!visit.emitted) {
      emit(visit, timestamp, MetricInputEvent.CODE_TYPE_SUCCESS, out);
    }
    // 显式结束后仍可能收到重复快照，保留已输出标记直到空闲或达到时长上限。
    if (timestamp < expiry(visit)) {
      state.update(visit);
      ctx.timerService().registerEventTimeTimer(expiry(visit));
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
