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
package com.tencent.bk.bkmonitor.rum.metrics;

import static org.assertj.core.api.Assertions.assertThat;

import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import com.tencent.bk.bkmonitor.rum.model.ViewExperienceInput;
import java.util.HashMap;
import java.util.Map;
import org.apache.flink.api.common.typeinfo.TypeInformation;
import org.apache.flink.api.java.typeutils.GenericTypeInfo;
import org.apache.flink.api.java.typeutils.PojoTypeInfo;
import org.junit.jupiter.api.Test;

class ViewExperienceStateTest {
  @Test
  void usesPojoStateAndHandlesConnectionReuseAndNoTls() {
    assertPojoWithoutKryo(ViewExperienceState.class);
    assertPojoWithoutKryo(ViewExperienceInput.class);
    assertPojoWithoutKryo(MetricSample.class);
    assertThat(phases(Map.of("timing.connect_start", 10, "timing.connect_end", 10)))
        .containsOnlyKeys("tcp", "tls")
        .containsEntry("tcp", 0.0)
        .containsEntry("tls", 0.0);
    assertThat(
            phases(
                Map.of(
                    "timing.connect_start",
                    10,
                    "timing.connect_end",
                    30,
                    "timing.secure_connection_start",
                    0)))
        .containsOnlyKeys("tcp", "tls")
        .containsEntry("tcp", 0.02)
        .containsEntry("tls", 0.0);
    assertThat(
            phases(
                Map.of(
                    "timing.connect_start",
                    10,
                    "timing.connect_end",
                    30,
                    "timing.secure_connection_start",
                    40,
                    "timing.request_start",
                    90,
                    "timing.response_start",
                    50)))
        .isEmpty();
  }

  @Test
  void pageStableMeasuresTimeAfterLoadEventEndAndClampsAtZero() {
    Map<String, Object> attrs = new HashMap<>();
    attrs.put("view.loading_time", 140);
    attrs.put("timing.load_event_start", 100);
    attrs.put("timing.load_event_end", 120);
    attrs.put("view.loading_time_source", "auto");
    assertThat(phases(attrs)).containsOnlyKeys("page_stable").containsEntry("page_stable", 0.02);
    attrs.remove("timing.load_event_start");
    assertThat(phases(attrs)).containsEntry("page_stable", 0.02);
    attrs.put("view.loading_time", 110);
    assertThat(phases(attrs)).containsEntry("page_stable", 0.0);
    attrs.put("view.loading_time_source", "manual");
    assertThat(phases(attrs)).isEmpty();
    attrs.put("view.loading_time_source", "auto");
    attrs.put("view.loading_time", -1);
    assertThat(phases(attrs)).isEmpty();
    attrs.put("view.loading_time", 0);
    assertThat(phases(attrs)).isEmpty();
    attrs.put("view.loading_time", 140);
    attrs.put("timing.load_event_end", 0);
    assertThat(phases(attrs)).isEmpty();
    attrs.remove("timing.load_event_end");
    assertThat(phases(attrs)).isEmpty();
    attrs.put("view.load_event", 100);
    assertThat(phases(attrs)).isEmpty();
  }

  @Test
  void keepsFirstValidPhaseWhenStartArrivesAfterUpdate() {
    ViewExperienceState view = new ViewExperienceState();
    RumEvent event = new RumEvent();
    event.setEventTime(61_000_000L);
    Span span = new Span();
    event.setSpan(span);
    span.setAttributes(
        Map.of("view.phase", "update", "timing.request_start", 10, "timing.response_start", 15));
    view.add(event, 512);
    event.setEventTime(59_000_250L);
    span.setAttributes(
        Map.of(
            "view.phase",
            "start",
            "view.loading_type",
            "initial_load",
            "timing.request_start",
            10,
            "timing.response_start",
            20));
    view.add(event, 512);
    assertThat(view.initialLoad).isTrue();
    assertThat(view.minuteEnd).isEqualTo(60_000L);
    assertThat(view.phases).isNotNull();
    assertThat(view.phases[4]).isEqualTo(0.005);
  }

  private static Map<String, Double> phases(Map<String, Object> attrs) {
    RumEvent event = new RumEvent();
    Span span = new Span();
    Map<String, Object> input = new HashMap<>(attrs);
    input.put("view.loading_type", "initial_load");
    input.put("view.phase", "update");
    span.setAttributes(input);
    event.setSpan(span);
    event.setEventTime(1_000_000L);
    ViewExperienceState view = new ViewExperienceState();
    view.add(event, 512);
    Map<String, Double> result = new HashMap<>();
    if (view.phases != null) {
      for (int i = 0; i < view.phases.length; i++) {
        if (!Double.isNaN(view.phases[i])) {
          result.put(ViewExperienceState.phaseName(i), view.phases[i]);
        }
      }
    }
    return result;
  }

  private static void assertPojoWithoutKryo(Class<?> type) {
    TypeInformation<?> info = TypeInformation.of(type);
    assertThat(info).isInstanceOf(PojoTypeInfo.class);
    PojoTypeInfo<?> pojo = (PojoTypeInfo<?>) info;
    for (int i = 0; i < pojo.getArity(); i++) {
      assertThat(pojo.getPojoFieldAt(i).getTypeInformation())
          .as("Field %s.%s must not fall back to Kryo", type.getSimpleName(), pojo.getPojoFieldAt(i).getField().getName())
          .isNotInstanceOf(GenericTypeInfo.class);
    }
  }
}
