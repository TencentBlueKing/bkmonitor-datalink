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
import java.util.ArrayList;
import java.util.Collection;
import java.util.Collections;
import java.util.Comparator;
import java.util.HashSet;
import java.util.Iterator;
import java.util.List;
import java.util.Set;
import org.apache.flink.api.common.ExecutionConfig;
import org.apache.flink.api.common.typeutils.TypeSerializer;
import org.apache.flink.streaming.api.windowing.assigners.MergingWindowAssigner;
import org.apache.flink.streaming.api.windowing.triggers.EventTimeTrigger;
import org.apache.flink.streaming.api.windowing.triggers.Trigger;
import org.apache.flink.streaming.api.windowing.windows.TimeWindow;

/**
 * 事件时间会话窗口。相邻事件间隔不超过 {@code gap} 时合并；从窗口起点算起达到 {@code maxDuration} 后强制切开。
 *
 * <p>窗口起点是这段会话里最早的事件时间。{@code window_id} 使用这个起点。SDK 已经按会话 ID 分组，这里只在同一 ID
 * 内按事件时间做空闲合并和最长时长切分。
 */
public final class BoundedEventTimeSessionWindows extends MergingWindowAssigner<Object, TimeWindow> {
  private static final long serialVersionUID = 1L;
  private static final Comparator<TimeWindow> START_COMPARATOR =
      Comparator.comparingLong(TimeWindow::getStart);

  private final long gapMillis;
  private final long maxDurationMillis;

  private BoundedEventTimeSessionWindows(long gapMillis, long maxDurationMillis) {
    this.gapMillis = gapMillis;
    this.maxDurationMillis = maxDurationMillis;
  }

  public static BoundedEventTimeSessionWindows of(Duration gap, Duration maxDuration) {
    if (gap == null || gap.isZero() || gap.isNegative()) {
      throw new IllegalArgumentException("session gap must be positive");
    }
    if (maxDuration == null || maxDuration.isZero() || maxDuration.isNegative()) {
      throw new IllegalArgumentException("session max duration must be positive");
    }
    return new BoundedEventTimeSessionWindows(gap.toMillis(), maxDuration.toMillis());
  }

  @Override
  public Collection<TimeWindow> assignWindows(
      Object element, long timestamp, WindowAssignerContext context) {
    return Collections.singletonList(new TimeWindow(timestamp, timestamp + gapMillis));
  }

  @Override
  public Trigger<Object, TimeWindow> getDefaultTrigger() {
    return EventTimeTrigger.create();
  }

  @Override
  public TypeSerializer<TimeWindow> getWindowSerializer(ExecutionConfig executionConfig) {
    return new TimeWindow.Serializer();
  }

  @Override
  public boolean isEventTime() {
    return true;
  }

  @Override
  public void mergeWindows(Collection<TimeWindow> windows, MergeCallback<TimeWindow> callback) {
    int size = windows.size();
    if (size <= 1) {
      return;
    }
    // 99% 场景仅合并现有活跃窗口与新事件窗口（size == 2），走零集合分配快路径。
    if (size == 2) {
      Iterator<TimeWindow> it = windows.iterator();
      TimeWindow a = it.next();
      TimeWindow b = it.next();
      TimeWindow first = a.getStart() <= b.getStart() ? a : b;
      TimeWindow second = first == a ? b : a;
      if (first.intersects(second)
          && (second.getStart() - first.getStart() < maxDurationMillis)) {
        callback.merge(windows, first.cover(second));
      }
      return;
    }

    List<TimeWindow> sorted = new ArrayList<>(windows);
    sorted.sort(START_COMPARATOR);

    List<MergeGroup> groups = new ArrayList<>();
    MergeGroup current = null;
    for (TimeWindow candidate : sorted) {
      if (current == null) {
        current = MergeGroup.start(candidate);
      } else if (current.covered.intersects(candidate) && withinMaxDuration(current, candidate)) {
        current.add(candidate);
      } else {
        groups.add(current);
        current = MergeGroup.start(candidate);
      }
    }
    if (current != null) {
      groups.add(current);
    }
    for (MergeGroup group : groups) {
      if (group.parts.size() > 1) {
        callback.merge(group.parts, group.covered);
      }
    }
  }

  private boolean withinMaxDuration(MergeGroup current, TimeWindow candidate) {
    return candidate.getStart() - current.covered.getStart() < maxDurationMillis;
  }

  private static final class MergeGroup {
    private TimeWindow covered;
    private final Set<TimeWindow> parts = new HashSet<>();

    private static MergeGroup start(TimeWindow window) {
      MergeGroup group = new MergeGroup();
      group.covered = window;
      group.parts.add(window);
      return group;
    }

    private void add(TimeWindow window) {
      covered = covered.cover(window);
      parts.add(window);
    }
  }
}
