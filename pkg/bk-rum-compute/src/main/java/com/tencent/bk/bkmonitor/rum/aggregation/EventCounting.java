// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.aggregation;

import com.tencent.bk.bkmonitor.rum.model.EventCounters;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.SpanLink;
import java.util.function.ObjIntConsumer;
import java.util.function.ToIntFunction;
import javax.annotation.Nullable;

/** 每个计数只绑定一次读写方法，窗口合并自动覆盖全部绑定。 */
enum EventCounting {
  ACTION(EventCounters::getActionCount, EventCounters::setActionCount),
  RESOURCE(EventCounters::getResourceCount, EventCounters::setResourceCount),
  REQUEST(EventCounters::getRequestCount, EventCounters::setRequestCount),
  ERROR(EventCounters::getErrorCount, EventCounters::setErrorCount),
  REQUEST_ERROR(EventCounters::getRequestErrorCount, EventCounters::setRequestErrorCount),
  LONG_TASK(EventCounters::getLongTaskCount, EventCounters::setLongTaskCount),
  FRUSTRATION(EventCounters::getFrustrationCount, EventCounters::setFrustrationCount),
  TRACE(EventCounters::getTraceCount, EventCounters::setTraceCount);

  private static final EventCounting[] COUNTERS = values();
  private final ToIntFunction<EventCounters> get;
  private final ObjIntConsumer<EventCounters> set;

  EventCounting(ToIntFunction<EventCounters> get, ObjIntConsumer<EventCounters> set) {
    this.get = get;
    this.set = set;
  }

  static void count(EventCounters target, int classification, @Nullable Span span) {
    count(target, classification, countLinks(span));
  }

  static void count(EventCounters target, int classification, int linkCount) {
    // 同一条失败请求可同时命中资源、请求、错误和请求错误。
    if (RumEventClassification.isAction(classification)) {
      ACTION.add(target, 1);
    }
    if (RumEventClassification.isResource(classification)) {
      RESOURCE.add(target, 1);
    }
    if (RumEventClassification.isRequest(classification)) {
      REQUEST.add(target, 1);
    }
    if (RumEventClassification.isError(classification)) {
      ERROR.add(target, 1);
    }
    if (RumEventClassification.isRequestError(classification)) {
      REQUEST_ERROR.add(target, 1);
    }
    if (RumEventClassification.isLongTask(classification)) {
      LONG_TASK.add(target, 1);
    }
    if (RumEventClassification.isFrustration(classification)) {
      FRUSTRATION.add(target, 1);
    }
    if (linkCount > 0) {
      TRACE.add(target, linkCount);
    }
  }

  /** 统计 span 中非空关联链接的数量，供 Shuffle 前投影复用。 */
  public static int countLinks(@Nullable Span span) {
    if (span == null || span.getLinks() == null) {
      return 0;
    }
    int links = 0;
    for (SpanLink link : span.getLinks()) {
      if (link != null) {
        links++;
      }
    }
    return links;
  }

  static void merge(EventCounters target, EventCounters source) {
    for (EventCounting counter : COUNTERS) {
      counter.add(target, counter.get.applyAsInt(source));
    }
  }

  private void add(EventCounters target, int delta) {
    int current = get.applyAsInt(target);
    set.accept(target, current >= Integer.MAX_VALUE - delta ? Integer.MAX_VALUE : current + delta);
  }
}
