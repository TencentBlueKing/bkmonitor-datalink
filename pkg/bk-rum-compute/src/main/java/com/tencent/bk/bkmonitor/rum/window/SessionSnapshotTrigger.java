// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.window;

import java.time.Duration;
import org.apache.flink.api.common.functions.ReduceFunction;
import org.apache.flink.api.common.state.ReducingState;
import org.apache.flink.api.common.state.ReducingStateDescriptor;
import org.apache.flink.api.common.typeutils.base.LongSerializer;
import org.apache.flink.streaming.api.windowing.triggers.Trigger;
import org.apache.flink.streaming.api.windowing.triggers.TriggerResult;
import org.apache.flink.streaming.api.windowing.windows.Window;

/**
 * 事件时间 Session Window 的按需快照触发器。
 *
 * <p>采用“有新事件才按固定间隔节流触发，无新事件即静默”的策略：
 * <ul>
 *   <li>有新事件到达（含活跃期与宽限期迟到事件）时，若尚无待触发的处理时间定时器，则注册单次下一个间隔点的处理时间定时器；
 *       触发后直接清空，不再无条件续订，避免在长 {@code allowedLateness} 宽限期内持续空转唤醒窗口状态。
 *   <li>窗口未关闭时在 {@code window.maxTimestamp()} 注册事件时间定时器，保证水位越过窗口末端时准时发出关闭快照，并取消多余的待触发处理时间定时器。
 *   <li>Flink 在 {@code window.maxTimestamp() + allowedLateness} 触发最终清理定时器时，若仍有尚未发射的迟到数据
 *       （存在未触发的处理时间定时器），在状态销毁前兜底触发一次；否则直接返回 {@code CONTINUE}。
 * </ul>
 */
public final class SessionSnapshotTrigger<W extends Window> extends Trigger<Object, W> {
  private static final long serialVersionUID = 1L;

  private final long interval;

  /** 合并窗口时保留更早的下一次触发时间。 */
  private final ReducingStateDescriptor<Long> fireTimeDesc =
      new ReducingStateDescriptor<>("snapshot-fire-time", new Min(), LongSerializer.INSTANCE);

  private SessionSnapshotTrigger(long interval) {
    if (interval <= 0) {
      throw new IllegalArgumentException("snapshot interval must be positive");
    }
    this.interval = interval;
  }

  public static <W extends Window> SessionSnapshotTrigger<W> of(Duration interval) {
    return new SessionSnapshotTrigger<>(interval.toMillis());
  }

  @Override
  public TriggerResult onElement(Object element, long timestamp, W window, TriggerContext ctx)
      throws Exception {
    if (ctx.getCurrentWatermark() < window.maxTimestamp()) {
      ctx.registerEventTimeTimer(window.maxTimestamp());
    }
    ReducingState<Long> fireTimestamp = ctx.getPartitionedState(fireTimeDesc);
    if (fireTimestamp.get() == null) {
      long now = ctx.getCurrentProcessingTime();
      registerNextFireTimestamp(now - (now % interval), ctx, fireTimestamp);
    }
    return TriggerResult.CONTINUE;
  }

  @Override
  public TriggerResult onEventTime(long time, W window, TriggerContext ctx) throws Exception {
    ReducingState<Long> fireTimestamp = ctx.getPartitionedState(fireTimeDesc);
    if (time == window.maxTimestamp()) {
      clearProcessingTimeTimer(ctx, fireTimestamp);
      return TriggerResult.FIRE;
    }
    if (time > window.maxTimestamp() && fireTimestamp.get() != null) {
      clearProcessingTimeTimer(ctx, fireTimestamp);
      return TriggerResult.FIRE;
    }
    return TriggerResult.CONTINUE;
  }

  @Override
  public TriggerResult onProcessingTime(long time, W window, TriggerContext ctx) throws Exception {
    ReducingState<Long> fireTimestamp = ctx.getPartitionedState(fireTimeDesc);
    Long expected = fireTimestamp.get();
    if (expected == null || expected != time) {
      return TriggerResult.CONTINUE;
    }
    fireTimestamp.clear();
    return TriggerResult.FIRE;
  }

  @Override
  public void clear(W window, TriggerContext ctx) throws Exception {
    ctx.deleteEventTimeTimer(window.maxTimestamp());
    clearProcessingTimeTimer(ctx, ctx.getPartitionedState(fireTimeDesc));
  }

  @Override
  public boolean canMerge() {
    return true;
  }

  @Override
  public void onMerge(W window, OnMergeContext ctx) throws Exception {
    if (ctx.getCurrentWatermark() < window.maxTimestamp()) {
      ctx.registerEventTimeTimer(window.maxTimestamp());
    }
    ctx.mergePartitionedState(fireTimeDesc);
    Long nextFireTimestamp = ctx.getPartitionedState(fireTimeDesc).get();
    if (nextFireTimestamp != null) {
      ctx.registerProcessingTimeTimer(nextFireTimestamp);
    }
  }

  private void registerNextFireTimestamp(
      long time, TriggerContext ctx, ReducingState<Long> fireTimestamp) throws Exception {
    long nextFireTimestamp = time + interval;
    fireTimestamp.add(nextFireTimestamp);
    ctx.registerProcessingTimeTimer(nextFireTimestamp);
  }

  private void clearProcessingTimeTimer(TriggerContext ctx, ReducingState<Long> fireTimestamp)
      throws Exception {
    Long timestamp = fireTimestamp.get();
    if (timestamp != null) {
      ctx.deleteProcessingTimeTimer(timestamp);
      fireTimestamp.clear();
    }
  }

  private static final class Min implements ReduceFunction<Long> {
    private static final long serialVersionUID = 1L;

    @Override
    public Long reduce(Long left, Long right) {
      return Math.min(left, right);
    }
  }
}
