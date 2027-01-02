// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.model;

import com.fasterxml.jackson.annotation.JsonIgnore;
import com.tencent.bk.bkmonitor.rum.util.SpanAttributes;
import javax.annotation.Nullable;
import lombok.Getter;
import lombok.Setter;

/**
 * 一条归一化后的 RUM(Real User Monitoring)事件。
 *
 * <p>由 {@code RumEventDeserializationSchema} 从采集网关 envelope(span 形式)或早期 flat event JSON 解析而来。一条
 * Kafka record 中的 {@code items[]} 可能展开成多条 RumEvent。
 *
 * <p>字段映射规则详见 README 中的「事件格式 / 核心映射」章节。
 */
@Setter
@Getter
public class RumEvent {

  @Nullable
  private Span span;

  @Nullable
  private Resource resource;

  /** 事件开始时间（微秒 epoch，全链路统一单位）。 */
  private long eventTime;

  /** 事件结束时间（微秒 epoch）；上游缺失或非法时回退为 {@link #eventTime}。 */
  private long endTime;

  @Nullable
  private SpanStatus status;

  @Nullable
  private String sessionId;

  @Nullable
  private String spanType;

  // null 表示尚未从属性提取，空串表示已确认缺失。审计 JSON 仍使用原始属性。
  @JsonIgnore @Nullable private String viewId;

  // ES 路由保留原始 sessionId，仅在分区值不同时额外传输一份字符串。
  @JsonIgnore @Nullable private String trimmedSessionId;

  /** 保留原始身份，同时准备会话分区值。 */
  public void setSessionId(@Nullable String value) {
    sessionId = value;
    String trimmed = value == null ? null : value.trim();
    trimmedSessionId = value != null && !value.equals(trimmed) ? trimmed : null;
  }

  /** 分区与有效性检查共用同一个值，缺失时返回空串。 */
  public String sessionIdForKey() {
    if (trimmedSessionId != null) {
      return trimmedSessionId;
    }
    return sessionId == null ? "" : sessionId;
  }

  /** 仅归一化显式类型，基于 spanName 的推断由各业务分支决定。 */
  public void setSpanType(@Nullable String value) {
    spanType = value == null ? null : SpanAttributes.normalizeKey(value);
  }

  /** 直接构造的事件也允许只在属性中提供类型。 */
  public String normalizedSpanType() {
    if (spanType != null && !spanType.isEmpty()) {
      return spanType;
    }
    return SpanAttributes.normalizeKey(
        SpanAttributes.getAttributeString(span == null ? null : span.getAttributes(), "span_type"));
  }

  /** 返回去除首尾空白的页面 ID，缺失时返回空串。 */
  public String viewId() {
    if (viewId != null) {
      return viewId;
    }
    String id =
        SpanAttributes.getAttributeStringTrimmed(
            span == null ? null : span.getAttributes(), "view.id");
    return id == null ? "" : id;
  }

  /** 是否具备进入会话聚合的最小条件。 */
  @JsonIgnore
  public boolean hasSessionAndTime() {
    return !sessionIdForKey().isEmpty() && eventTime > 0L;
  }
}
