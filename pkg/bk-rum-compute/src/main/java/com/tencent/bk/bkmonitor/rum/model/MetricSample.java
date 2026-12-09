// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.model;

import java.util.LinkedHashMap;
import java.util.Map;
import lombok.AllArgsConstructor;
import lombok.Data;
import lombok.NoArgsConstructor;

/**
 * 通用时序指标样本，可由 Flink SQL 聚合结果展开并写入 VictoriaMetrics。
 *
 * <p>全 POJO 字段，避免 Flink 退化为 Kryo 序列化。
 */
@Data
@NoArgsConstructor
@AllArgsConstructor
public class MetricSample {

  private String name;
  private Map<String, String> labels = new LinkedHashMap<>();
  private double value;
  private long timestampMs;
}
