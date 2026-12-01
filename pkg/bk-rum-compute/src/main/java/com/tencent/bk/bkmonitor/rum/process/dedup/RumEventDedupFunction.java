// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
package com.tencent.bk.bkmonitor.rum.process.dedup;

import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import java.time.Duration;
import org.apache.flink.api.common.state.StateTtlConfig;
import org.apache.flink.api.common.state.ValueState;
import org.apache.flink.api.common.state.ValueStateDescriptor;
import org.apache.flink.api.common.typeinfo.TypeInformation;
import org.apache.flink.api.common.functions.OpenContext;
import org.apache.flink.streaming.api.functions.KeyedProcessFunction;
import org.apache.flink.util.Collector;
import org.apache.flink.util.OutputTag;

/** Filters replayed event identities for the configured retention period. */
public final class RumEventDedupFunction extends KeyedProcessFunction<String, RumEvent, RumEvent> {
  private static final long serialVersionUID = 1L;
  public static final OutputTag<RumEvent> AUDIT_EVENTS =
      new OutputTag<>("dedup-audit-events", TypeInformation.of(RumEvent.class));
  private final long ttlMs;
  private transient ValueState<Boolean> seen;

  public RumEventDedupFunction(long ttlMs) {
    this.ttlMs = ttlMs;
  }

  @Override
  public void open(OpenContext context) {
    ValueStateDescriptor<Boolean> descriptor = new ValueStateDescriptor<>("rum-event-dedup-seen", Boolean.class);
    descriptor.enableTimeToLive(
        StateTtlConfig.newBuilder(Duration.ofMillis(ttlMs))
            .cleanupFullSnapshot()
            .cleanupInRocksdbCompactFilter(1000L)
            .build());
    seen = getRuntimeContext().getState(descriptor);
  }

  @Override
  public void processElement(RumEvent event, Context context, Collector<RumEvent> out) throws Exception {
    if (seen.value() != null) {
      return;
    }
    seen.update(true);
    out.collect(event);
  }
}
