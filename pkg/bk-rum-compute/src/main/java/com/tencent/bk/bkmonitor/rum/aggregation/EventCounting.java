// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.aggregation;

import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.SpanLink;
import javax.annotation.Nullable;

/**
 * Session / View 聚合器共用的分类计数与 Span Link 计数逻辑。
 *
 * <p>「事件分类 → 计数字段」的映射只在本类维护一份；两个聚合器各自提供 {@link Counters} 完成字段绑定，
 * 避免两份实现随业务演进发生漂移。所有计数均为饱和递增（达到类型上限后保持不变）。
 */
final class EventCounting {

  private EventCounting() {}

  /**
   * 聚合状态上七个计数维度的写入口。实现方把每个方法绑定到目标字段的饱和递增；
   * 调用频次为每条事件一次，实现不应引入额外对象分配。
   */
  interface Counters<T> {
    void incrementAction(T target);

    void incrementResource(T target);

    void incrementRequest(T target);

    void incrementError(T target);

    void incrementRequestError(T target);

    void incrementLongTask(T target);

    void incrementFrustration(T target);
  }

  /** 按分类结果递增对应计数；一个事件可同时命中多个维度（如失败的请求同时计入 error 与 requestError）。 */
  static <T> void count(int classification, T target, Counters<T> counters) {
    if (RumEventClassification.isAction(classification)) {
      counters.incrementAction(target);
    }
    if (RumEventClassification.isResource(classification)) {
      counters.incrementResource(target);
    }
    if (RumEventClassification.isRequest(classification)) {
      counters.incrementRequest(target);
    }
    if (RumEventClassification.isError(classification)) {
      counters.incrementError(target);
    }
    if (RumEventClassification.isRequestError(classification)) {
      counters.incrementRequestError(target);
    }
    if (RumEventClassification.isLongTask(classification)) {
      counters.incrementLongTask(target);
    }
    if (RumEventClassification.isFrustration(classification)) {
      counters.incrementFrustration(target);
    }
  }

  /** 统计 span 的非 null link 数量并饱和累加到 current，不去重。 */
  static int countLinks(@Nullable Span span, int current) {
    if (span == null || span.getLinks() == null) {
      return current;
    }
    for (SpanLink link : span.getLinks()) {
      if (link != null) {
        current = saturatingIncrement(current);
      }
    }
    return current;
  }

  static int saturatingIncrement(int value) {
    return value == Integer.MAX_VALUE ? value : value + 1;
  }

  static long saturatingIncrement(long value) {
    return value == Long.MAX_VALUE ? value : value + 1L;
  }
}
