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
package com.tencent.bk.bkmonitor.rum.model;

import java.util.Arrays;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.Objects;
import javax.annotation.Nullable;

/**
 * 通用时序指标样本，由 DataStream 窗口聚合结果展开并写入 VictoriaMetrics。
 *
 * <p>使用扁平 {@code String[]} 保存标签名与标签值，确保 Flink 全链路走原生 POJO 序列化，避免 {@code Map} 字段退化为 Kryo。
 */
public class MetricSample {

  private static final String[] EMPTY_ARRAY = new String[0];

  private String name;
  private String[] labelNames = EMPTY_ARRAY;
  private String[] labelValues = EMPTY_ARRAY;
  private double value;
  private long timestampMs;

  public MetricSample() {}

  /** 高性能构造器：直接绑定预分配的标签名与标签值数组（调用方保证数组在发射后不再修改）。 */
  public MetricSample(
      String name, String[] labelNames, String[] labelValues, double value, long timestampMs) {
    this.name = name;
    this.labelNames = labelNames == null ? EMPTY_ARRAY : labelNames;
    this.labelValues = labelValues == null ? EMPTY_ARRAY : labelValues;
    this.value = value;
    this.timestampMs = timestampMs;
  }

  /** 便捷构造器：从标签 Map 构造样本（主要用于测试与外部调用）。 */
  public MetricSample(
      String name, @Nullable Map<String, String> labels, double value, long timestampMs) {
    this.name = name;
    if (labels == null || labels.isEmpty()) {
      this.labelNames = EMPTY_ARRAY;
      this.labelValues = EMPTY_ARRAY;
    } else {
      int size = labels.size();
      String[] names = new String[size];
      String[] values = new String[size];
      int i = 0;
      for (Map.Entry<String, String> entry : labels.entrySet()) {
        names[i] = entry.getKey();
        values[i] = entry.getValue();
        i++;
      }
      this.labelNames = names;
      this.labelValues = values;
    }
    this.value = value;
    this.timestampMs = timestampMs;
  }

  public String getName() {
    return name;
  }

  public void setName(String name) {
    this.name = name;
  }

  public String[] getLabelNames() {
    return labelNames;
  }

  public void setLabelNames(String[] labelNames) {
    this.labelNames = labelNames == null ? EMPTY_ARRAY : labelNames;
  }

  public String[] getLabelValues() {
    return labelValues;
  }

  public void setLabelValues(String[] labelValues) {
    this.labelValues = labelValues == null ? EMPTY_ARRAY : labelValues;
  }

  public double getValue() {
    return value;
  }

  public void setValue(double value) {
    this.value = value;
  }

  public long getTimestampMs() {
    return timestampMs;
  }

  public void setTimestampMs(long timestampMs) {
    this.timestampMs = timestampMs;
  }

  /** 按需构造只读标签视图，热路径（如 Sink 编码）应直接读取 {@link #getLabelNames()} 与 {@link #getLabelValues()}。 */
  public Map<String, String> getLabels() {
    int len = Math.min(labelNames.length, labelValues.length);
    if (len == 0) {
      return Collections.emptyMap();
    }
    Map<String, String> map = new LinkedHashMap<>((int) (len / 0.75f) + 1);
    for (int i = 0; i < len; i++) {
      map.put(labelNames[i], labelValues[i]);
    }
    return Collections.unmodifiableMap(map);
  }

  @Override
  public boolean equals(Object o) {
    if (this == o) {
      return true;
    }
    if (!(o instanceof MetricSample)) {
      return false;
    }
    MetricSample that = (MetricSample) o;
    return Double.compare(that.value, value) == 0
        && timestampMs == that.timestampMs
        && Objects.equals(name, that.name)
        && Objects.equals(getLabels(), that.getLabels());
  }

  @Override
  public int hashCode() {
    return Objects.hash(name, getLabels(), value, timestampMs);
  }

  @Override
  public String toString() {
    return "MetricSample(name="
        + name
        + ", labels="
        + Arrays.toString(labelNames)
        + "="
        + Arrays.toString(labelValues)
        + ", value="
        + value
        + ", timestampMs="
        + timestampMs
        + ")";
  }
}
