// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.process.window;

import java.time.Duration;
import org.apache.flink.api.common.functions.ReduceFunction;
import org.apache.flink.api.common.state.ReducingState;
import org.apache.flink.api.common.state.ReducingStateDescriptor;
import org.apache.flink.api.common.typeutils.base.LongSerializer;
import org.apache.flink.streaming.api.windowing.triggers.Trigger;
import org.apache.flink.streaming.api.windowing.triggers.TriggerResult;
import org.apache.flink.streaming.api.windowing.windows.Window;

/**
 * 事件时间 Session Window 的快照触发器。
 *
 * <p>处理时间每到一个间隔就触发一次，供活动窗口输出累计快照。窗口末端的事件时间定时器（Flink 在
 * {@code maxTimestamp + allowedLateness} 注册的清理定时器）再触发一次，保证关闭快照在状态被清掉之前发出。
 * 不能只用 {@code ContinuousProcessingTimeTrigger}：它的 {@code onEventTime} 始终返回 CONTINUE，
 * 清理定时器触发时窗口会被直接清掉，最后一次关闭快照发不出来。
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
    ReducingState<Long> fireTimestamp = ctx.getPartitionedState(fireTimeDesc);
    if (fireTimestamp.get() == null) {
      long now = ctx.getCurrentProcessingTime();
      registerNextFireTimestamp(now - (now % interval), ctx, fireTimestamp);
    }
    return TriggerResult.CONTINUE;
  }

  @Override
  public TriggerResult onEventTime(long time, W window, TriggerContext ctx) {
    if (time >= window.maxTimestamp()) {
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
    registerNextFireTimestamp(time, ctx, fireTimestamp);
    return TriggerResult.FIRE;
  }

  @Override
  public void clear(W window, TriggerContext ctx) throws Exception {
    ReducingState<Long> fireTimestamp = ctx.getPartitionedState(fireTimeDesc);
    Long timestamp = fireTimestamp.get();
    if (timestamp != null) {
      ctx.deleteProcessingTimeTimer(timestamp);
      fireTimestamp.clear();
    }
  }

  @Override
  public boolean canMerge() {
    return true;
  }

  @Override
  public void onMerge(W window, OnMergeContext ctx) throws Exception {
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

  private static final class Min implements ReduceFunction<Long> {
    private static final long serialVersionUID = 1L;

    @Override
    public Long reduce(Long left, Long right) {
      return Math.min(left, right);
    }
  }
}
