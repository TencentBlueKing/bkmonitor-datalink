// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import com.tencent.bk.bkmonitor.rum.metrics.SqlMetricRule.HistogramSpec;

/**
 * 预计算直方图的有限桶上界，按指标单位严格递增。
 *
 * <p>引用同一枚举常量的指标共享边界。只需声明有限上界，+Inf 由 MetricRowMapper 使用有效样本数补齐。
 */
enum HistogramBuckets {
  // API 请求和静态资源加载共用耗时桶。若只调整其中一项，需新增一套桶并切换对应规则。
  DURATION_SECONDS(0, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60),

  // 同类资源的响应体和传输大小共用字节桶。API 与静态资源的最大有限上界分别为 32 MiB 和 128 MiB。
  API_SIZE_BYTES(
      0,
      256,
      512,
      1024,
      2048,
      4096,
      8192,
      16_384,
      32_768,
      65_536,
      131_072,
      524_288,
      2_097_152,
      8_388_608,
      33_554_432),

  ASSET_SIZE_BYTES(
      0,
      1024,
      2048,
      4096,
      8192,
      16_384,
      32_768,
      65_536,
      131_072,
      262_144,
      524_288,
      2_097_152,
      8_388_608,
      33_554_432,
      134_217_728),

  // LCP 和 FCP 共用绘制耗时桶，输入已换算为秒。
  PAINT_SECONDS(0, 0.5, 1, 1.5, 1.8, 2, 2.5, 3, 3.5, 4, 5, 10, 15, 30),

  INP_SECONDS(0, 0.05, 0.1, 0.15, 0.2, 0.25, 0.3, 0.4, 0.5, 0.75, 1, 2, 5, 10),

  // CLS 是无量纲分数，直接使用原值。
  CLS(0, 0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.2, 0.25, 0.3, 0.5, 1, 2, 5),

  TTFB_SECONDS(0, 0.05, 0.1, 0.2, 0.3, 0.5, 0.8, 1, 1.5, 1.8, 3, 5, 10, 30),

  // DNS、TCP 等阶段可能很短，最小非零上界为 1 ms。
  LOAD_PHASE_SECONDS(0, 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30);

  // 每个值都是包含等值样本的有限上界，按升序排列。数组长度不含自动补齐的 +Inf 桶。
  private final double[] bounds;

  HistogramBuckets(double... bounds) {
    this.bounds = bounds;
  }

  HistogramSpec histogram(String metricName, String valueColumn) {
    return HistogramSpec.of(metricName, valueColumn, bounds);
  }

  double[] copyBounds() {
    return bounds.clone();
  }
}
