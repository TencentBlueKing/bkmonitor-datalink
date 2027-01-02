// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.monitoring;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import org.apache.flink.metrics.HistogramStatistics;
import org.junit.jupiter.api.Test;

class SlidingWindowHistogramTest {

  @Test
  void returnsZeroedStatisticsWhenEmpty() {
    SlidingWindowHistogram histogram = new SlidingWindowHistogram(16);
    HistogramStatistics stats = histogram.getStatistics();

    assertThat(histogram.getCount()).isZero();
    assertThat(stats.size()).isZero();
    assertThat(stats.getMin()).isZero();
    assertThat(stats.getMax()).isZero();
    assertThat(stats.getMean()).isZero();
    assertThat(stats.getStdDev()).isZero();
    assertThat(stats.getQuantile(0.5)).isZero();
    assertThat(stats.getQuantile(0.95)).isZero();
  }

  @Test
  void computesQuantilesAndWrapsAroundRingBuffer() {
    SlidingWindowHistogram histogram = new SlidingWindowHistogram(5);
    // 先写入 1000..1004，再写入 10, 20, 30, 40, 50 覆盖整个环形缓冲。
    for (int i = 0; i < 5; i++) {
      histogram.update(1000L + i);
    }
    histogram.update(50L);
    histogram.update(10L);
    histogram.update(40L);
    histogram.update(20L);
    histogram.update(30L);

    assertThat(histogram.getCount()).isEqualTo(10L);
    HistogramStatistics stats = histogram.getStatistics();
    assertThat(stats.size()).isEqualTo(5);
    assertThat(stats.getMin()).isEqualTo(10L);
    assertThat(stats.getMax()).isEqualTo(50L);
    assertThat(stats.getMean()).isEqualTo(30.0);
    assertThat(stats.getQuantile(0.5)).isEqualTo(30.0);
    assertThat(stats.getQuantile(0.95)).isEqualTo(50.0);
    assertThat(stats.getValues()).containsExactly(10L, 20L, 30L, 40L, 50L);
  }

  @Test
  void rejectsInvalidWindowSizeAndQuantile() {
    assertThatThrownBy(() -> new SlidingWindowHistogram(0))
        .isInstanceOf(IllegalArgumentException.class);
    SlidingWindowHistogram histogram = new SlidingWindowHistogram(4);
    histogram.update(5L);
    assertThatThrownBy(() -> histogram.getStatistics().getQuantile(1.5))
        .isInstanceOf(IllegalArgumentException.class);
  }
}
