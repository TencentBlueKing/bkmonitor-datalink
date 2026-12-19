// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.eventtime;

import static org.assertj.core.api.Assertions.assertThat;

import java.time.Duration;
import java.util.concurrent.TimeUnit;
import org.apache.flink.api.common.eventtime.Watermark;
import org.apache.flink.api.common.eventtime.WatermarkOutput;
import org.apache.flink.util.clock.ManualClock;
import org.junit.jupiter.api.Test;

class IdleProgressWatermarksTest {
  private static final Duration OUT_OF_ORDERNESS = Duration.ofSeconds(5);
  private static final Duration IDLE = Duration.ofMinutes(1);

  @Test
  void followsEventTimeWhileRecordsArrive() {
    ManualClock clock = clockAt(10_000);
    IdleProgressWatermarks<String> watermarks = watermarks(clock);
    RecordingOutput output = new RecordingOutput();

    watermarks.onEvent("old", 8_000, output);
    watermarks.onEvent("latest", 10_000, output);
    watermarks.onPeriodicEmit(output);

    assertThat(output.watermark).isEqualTo(10_000 - OUT_OF_ORDERNESS.toMillis() - 1);
    assertThat(output.idleMarks).isZero();
  }

  @Test
  void advancesWithProcessingTimeAfterSilenceSoWindowsCanClose() {
    ManualClock clock = clockAt(10_000);
    IdleProgressWatermarks<String> watermarks = watermarks(clock);
    RecordingOutput output = new RecordingOutput();
    watermarks.onEvent("last", 10_000, output);
    watermarks.onPeriodicEmit(output);
    long eventWatermark = output.watermark;

    clock.advanceTime(IDLE);
    watermarks.onPeriodicEmit(output);

    long processingWatermark = clock.absoluteTimeMillis() - OUT_OF_ORDERNESS.toMillis() - 1;
    assertThat(output.watermark).isEqualTo(processingWatermark);
    assertThat(output.watermark).isGreaterThan(eventWatermark);
    assertThat(output.idleMarks).isZero();

    clock.advanceTime(Duration.ofMinutes(15));
    watermarks.onPeriodicEmit(output);
    assertThat(output.watermark)
        .isEqualTo(clock.absoluteTimeMillis() - OUT_OF_ORDERNESS.toMillis() - 1);
  }

  @Test
  void marksPartitionIdleWhenItNeverReceivesRecords() {
    ManualClock clock = clockAt(10_000);
    IdleProgressWatermarks<String> watermarks = watermarks(clock);
    RecordingOutput output = new RecordingOutput();

    watermarks.onPeriodicEmit(output);
    assertThat(output.watermark).isNull();
    assertThat(output.idleMarks).isZero();

    clock.advanceTime(IDLE);
    watermarks.onPeriodicEmit(output);
    watermarks.onPeriodicEmit(output);

    assertThat(output.watermark).isNull();
    assertThat(output.idleMarks).isEqualTo(1);
  }

  @Test
  void doesNotMoveWatermarkBackwardsWhenLateDataArrivesAfterProgress() {
    ManualClock clock = clockAt(100_000);
    IdleProgressWatermarks<String> watermarks = watermarks(clock);
    RecordingOutput output = new RecordingOutput();
    watermarks.onEvent("last", 10_000, output);
    clock.advanceTime(IDLE);
    watermarks.onPeriodicEmit(output);
    long progressed = output.watermark;

    watermarks.onEvent("late", 10_000, output);
    watermarks.onPeriodicEmit(output);

    assertThat(output.watermark).isEqualTo(progressed);
  }

  private static IdleProgressWatermarks<String> watermarks(ManualClock clock) {
    return new IdleProgressWatermarks<>(OUT_OF_ORDERNESS, IDLE, clock, clock);
  }

  private static ManualClock clockAt(long epochMillis) {
    ManualClock clock = new ManualClock();
    clock.advanceTime(epochMillis, TimeUnit.MILLISECONDS);
    return clock;
  }

  private static final class RecordingOutput implements WatermarkOutput {
    private Long watermark;
    private int idleMarks;

    @Override
    public void emitWatermark(Watermark watermark) {
      this.watermark = watermark.getTimestamp();
    }

    @Override
    public void markIdle() {
      idleMarks++;
    }

    @Override
    public void markActive() {}
  }
}
