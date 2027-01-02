// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.eventtime;

import java.time.Duration;
import java.util.Objects;
import org.apache.flink.api.common.eventtime.Watermark;
import org.apache.flink.api.common.eventtime.WatermarkGenerator;
import org.apache.flink.api.common.eventtime.WatermarkGeneratorSupplier;
import org.apache.flink.api.common.eventtime.WatermarkOutput;
import org.apache.flink.api.common.eventtime.WatermarkStrategy;
import org.apache.flink.util.clock.Clock;
import org.apache.flink.util.clock.RelativeClock;
import org.apache.flink.util.clock.SystemClock;

/**
 * 有界乱序水位。分区安静之后继续按处理时间向前推进，避免没有后续数据时事件时间窗口无法关闭。
 *
 * <p>有数据时与 {@code BoundedOutOfOrdernessWatermarks} 相同：水位是当前最大事件时间减去乱序滞后。超过空闲时长后分两种情况：
 *
 * <ul>
 *   <li>这个分区还没读到过记录：标记 idle，避免空分区把全局水位卡在最小值。
 *   <li>已经读到过记录：不再标记 idle，改为按处理时间继续推进（仍减去同一份乱序滞后）。下游水位取各分区最小值，因此整条流都安静时水位会跟着处理时间走，Session 窗口才能关闭。
 * </ul>
 *
 * <p>空闲计时使用 Source 的 input activity clock，反压或水位对齐造成的阻塞不计入空闲。水位数值本身用墙上时钟，才能和事件时间比较。
 */
public final class IdleProgressWatermarks<T> implements WatermarkGenerator<T> {
  private final long outOfOrdernessMillis;
  private final long idleTimeoutNanos;
  private final RelativeClock idleClock;
  private final Clock wallClock;

  private long maxTimestamp;
  private long lastEmitted = Long.MIN_VALUE;
  private long lastActivityNanos;
  private boolean seenEvent;
  private boolean idleMarked;

  public IdleProgressWatermarks(
      Duration maxOutOfOrderness, Duration idleTimeout, RelativeClock idleClock, Clock wallClock) {
    Objects.requireNonNull(maxOutOfOrderness, "maxOutOfOrderness");
    Objects.requireNonNull(idleTimeout, "idleTimeout");
    if (maxOutOfOrderness.isNegative()) {
      throw new IllegalArgumentException("maxOutOfOrderness cannot be negative");
    }
    if (idleTimeout.isZero() || idleTimeout.isNegative()) {
      throw new IllegalArgumentException("idleTimeout must be positive");
    }
    this.outOfOrdernessMillis = maxOutOfOrderness.toMillis();
    this.idleTimeoutNanos = idleTimeout.toNanos();
    this.idleClock = Objects.requireNonNull(idleClock, "idleClock");
    this.wallClock = Objects.requireNonNull(wallClock, "wallClock");
    this.maxTimestamp = Long.MIN_VALUE + outOfOrdernessMillis + 1;
    this.lastActivityNanos = idleClock.relativeTimeNanos();
  }

  public static <T> WatermarkStrategy<T> strategy(Duration maxOutOfOrderness, Duration idleTimeout) {
    return WatermarkStrategy.forGenerator(
        (WatermarkGeneratorSupplier<T>)
            context ->
                new IdleProgressWatermarks<>(
                    maxOutOfOrderness,
                    idleTimeout,
                    context.getInputActivityClock(),
                    SystemClock.getInstance()));
  }

  @Override
  public void onEvent(T event, long eventTimestamp, WatermarkOutput output) {
    maxTimestamp = Math.max(maxTimestamp, eventTimestamp);
    lastActivityNanos = idleClock.relativeTimeNanos();
    seenEvent = true;
    idleMarked = false;
  }

  @Override
  public void onPeriodicEmit(WatermarkOutput output) {
    if (!idle()) {
      emit(output, eventTimeWatermark());
      return;
    }
    if (!seenEvent) {
      if (!idleMarked) {
        output.markIdle();
        idleMarked = true;
      }
      return;
    }
    // 安静后继续推进。若在这里 markIdle，全部分区都空闲时下游水位会停住，窗口无法关闭。
    emit(output, Math.max(eventTimeWatermark(), processingTimeWatermark()));
  }

  private void emit(WatermarkOutput output, long watermark) {
    if (watermark > lastEmitted) {
      lastEmitted = watermark;
      output.emitWatermark(new Watermark(watermark));
    }
  }

  private boolean idle() {
    return idleClock.relativeTimeNanos() - lastActivityNanos >= idleTimeoutNanos;
  }

  private long eventTimeWatermark() {
    return maxTimestamp - outOfOrdernessMillis - 1;
  }

  private long processingTimeWatermark() {
    return wallClock.absoluteTimeMillis() - outOfOrdernessMillis - 1;
  }
}
