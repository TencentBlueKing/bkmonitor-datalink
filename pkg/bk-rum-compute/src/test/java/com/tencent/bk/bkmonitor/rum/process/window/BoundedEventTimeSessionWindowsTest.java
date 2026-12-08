// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.process.window;

import static org.assertj.core.api.Assertions.assertThat;

import java.time.Duration;
import java.util.ArrayList;
import java.util.Collection;
import java.util.List;
import org.apache.flink.streaming.api.windowing.windows.TimeWindow;
import org.junit.jupiter.api.Test;

class BoundedEventTimeSessionWindowsTest {
  private static final long HOUR = Duration.ofHours(1).toMillis();

  @Test
  void mergesEventsInsideTheGapAndSplitsAtMaxDuration() {
    BoundedEventTimeSessionWindows windows =
        BoundedEventTimeSessionWindows.of(Duration.ofHours(2), Duration.ofHours(4));
    List<TimeWindow> merged = new ArrayList<>();
    windows.mergeWindows(
        List.of(window(0), window(2 * HOUR), window(4 * HOUR)),
        (Collection<TimeWindow> parts, TimeWindow result) -> merged.add(result));

    assertThat(merged).containsExactly(new TimeWindow(0, 4 * HOUR));
  }

  @Test
  void keepsEventJustBeforeMaxDurationInTheSameSession() {
    BoundedEventTimeSessionWindows windows =
        BoundedEventTimeSessionWindows.of(Duration.ofHours(2), Duration.ofHours(4));
    List<TimeWindow> merged = new ArrayList<>();
    windows.mergeWindows(
        List.of(window(0), window(2 * HOUR), window(4 * HOUR - 1)),
        (Collection<TimeWindow> parts, TimeWindow result) -> merged.add(result));

    assertThat(merged).containsExactly(new TimeWindow(0, 6 * HOUR - 1));
  }

  @Test
  void doesNotMergeAcrossTheInactivityGap() {
    BoundedEventTimeSessionWindows windows =
        BoundedEventTimeSessionWindows.of(Duration.ofMinutes(15), Duration.ofHours(4));
    List<TimeWindow> merged = new ArrayList<>();
    long gap = Duration.ofMinutes(15).toMillis();
    windows.mergeWindows(
        List.of(window(0, gap), new TimeWindow(gap + 1, gap + 1 + gap)),
        (Collection<TimeWindow> parts, TimeWindow result) -> merged.add(result));

    assertThat(merged).isEmpty();
  }

  private static TimeWindow window(long start) {
    return window(start, 2 * HOUR);
  }

  private static TimeWindow window(long start, long gap) {
    return new TimeWindow(start, start + gap);
  }
}
