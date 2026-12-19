// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.sink.victoriametrics;

import static org.assertj.core.api.Assertions.assertThat;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.tencent.bk.bkmonitor.rum.RumJobConfig;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Instant;
import java.time.temporal.ChronoUnit;
import java.util.HashMap;
import java.util.Map;
import org.apache.flink.api.connector.sink2.SinkWriter;
import org.apache.flink.util.ParameterTool;
import org.junit.jupiter.api.Test;
import org.testcontainers.containers.GenericContainer;
import org.testcontainers.containers.wait.strategy.Wait;

/** 验证 Compose 同版本 VM 的实际查询语义，防止将重复写误当成覆盖。 */
class MetricCorrectionIT {
  private static final int PORT = 8428;
  private static final String METRIC = "rum_correction_probe";
  private static final long MINUTE_MS = 60_000L;
  private final HttpClient client = HttpClient.newHttpClient();
  private final ObjectMapper mapper = new ObjectMapper();

  @Test
  void sameTimestampCorrectionsAndReplayRemainVisibleInMinuteSum() throws Exception {
    try (GenericContainer<?> vm =
        new GenericContainer<>("victoriametrics/victoria-metrics:v1.110.0")
            .withExposedPorts(PORT)
            .withCommand("-search.latencyOffset=5s", "-retentionPeriod=30d")
            .waitingFor(Wait.forHttp("/health").forPort(PORT))) {
      vm.start();
      String base = "http://" + vm.getHost() + ":" + vm.getMappedPort(PORT);
      ParameterTool params =
          ParameterTool.fromMap(
              Map.of(
                  "kafka.bootstrap.servers", "localhost:9092",
                  "kafka.topic", "rum-events",
                  "sink.vm.url", base + "/api/v1/write"));
      VictoriaMetricsSink sink =
          new VictoriaMetricsSink(RumJobConfig.from(params).victoriaMetrics());
      long minute =
          Instant.now().truncatedTo(ChronoUnit.MINUTES).minus(3, ChronoUnit.HOURS).toEpochMilli();
      try (SinkWriter<MetricSample> writer = sink.newWriter(null, null, System::currentTimeMillis)) {
        write(writer, minute, "decrease", 2);
        write(writer, minute, "success", 1);
        write(writer, minute - MINUTE_MS, "exception", 0);
        write(writer, minute, "replay", 1);
        write(writer, minute, "stale", 2);
        write(writer, minute, "final", 1);
        write(writer, minute + MINUTE_MS, "out_of_order", 4);
        get(base + "/internal/force_flush");
        assertThat(sums(base, minute)).containsEntry("decrease", 2).containsEntry("success", 1);
        assertThat(sums(base, minute - MINUTE_MS)).containsOnly(Map.entry("exception", 0));

        write(writer, minute, "decrease", 1);
        write(writer, minute, "success", 0);
        write(writer, minute - MINUTE_MS, "exception", 1);
        write(writer, minute, "replay", 1);
        write(writer, minute, "stale", 1);
        write(writer, minute, "stale", 2);
        write(writer, minute, "out_of_order", 3);
      }
      get(base + "/internal/force_flush");
      assertThat(sums(base, minute))
          .containsEntry("decrease", 3)
          .containsEntry("success", 1)
          .containsEntry("replay", 2)
          .containsEntry("stale", 5)
          .containsEntry("final", 1)
          .containsEntry("out_of_order", 3);
      assertThat(sums(base, minute - MINUTE_MS)).containsOnly(Map.entry("exception", 1));
      assertThat(sums(base, minute + MINUTE_MS)).containsOnly(Map.entry("out_of_order", 4));
    }
  }

  private static void write(SinkWriter<MetricSample> writer, long time, String scenario, int value)
      throws Exception {
    writer.write(new MetricSample(METRIC, Map.of("scenario", scenario), value, time), null);
    // 每次独立发起 Remote Write，模拟跨批次修正。
    writer.flush(false);
  }

  private Map<String, Integer> sums(String base, long minute) throws Exception {
    String query = "&query=sum_over_time(" + METRIC + "%5B1m%5D)";
    String body = get(base + "/api/v1/query?nocache=1&time=" + minute / 1000 + query);
    Map<String, Integer> values = new HashMap<>();
    for (JsonNode row : mapper.readTree(body).path("data").path("result")) {
      values.put(
          row.path("metric").get("scenario").asText(),
          Integer.parseInt(row.get("value").get(1).asText()));
    }
    return values;
  }

  private String get(String url) throws Exception {
    HttpResponse<String> response =
        client.send(
            HttpRequest.newBuilder(URI.create(url)).build(), HttpResponse.BodyHandlers.ofString());
    assertThat(response.statusCode()).isBetween(200, 299);
    return response.body();
  }
}
