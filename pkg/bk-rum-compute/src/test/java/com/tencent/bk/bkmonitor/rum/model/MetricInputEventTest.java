// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.model;

import static org.assertj.core.api.Assertions.assertThat;

import java.util.HashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

class MetricInputEventTest {

  @Test
  void classifiesResourceTypeForFetchXhrAndStaticExtensions() {
    // fetch / xhr + API 路径（无后缀、.json、缺失 URL、仅域名）-> api
    assertThat(MetricInputEvent.classifyResourceType("fetch", "/api/v1/orders")).isEqualTo("api");
    assertThat(MetricInputEvent.classifyResourceType("xhr", "/api/v1/config.json?v=1#top"))
        .isEqualTo("api");
    assertThat(MetricInputEvent.classifyResourceType("fetch", null)).isEqualTo("api");
    assertThat(MetricInputEvent.classifyResourceType("fetch", "https://api.example.com"))
        .isEqualTo("api");

    // fetch / xhr 命中静态后缀（忽略大小写、查询参数、片段）-> static
    assertThat(MetricInputEvent.classifyResourceType("fetch", "/assets/app.JS?v=123#main"))
        .isEqualTo("static");
    assertThat(MetricInputEvent.classifyResourceType("xhr", "https://cdn.example.com/a/logo.WEBP"))
        .isEqualTo("static");
    assertThat(MetricInputEvent.classifyResourceType("fetch", "/static/engine.wasm"))
        .isEqualTo("static");
    assertThat(MetricInputEvent.classifyResourceType("fetch", "/fonts/inter.woff2?t=1"))
        .isEqualTo("static");
    assertThat(MetricInputEvent.classifyResourceType("fetch", "/media/intro.mp4#t=5"))
        .isEqualTo("static");

    // 其余 resource.type（script / img / css / 空）一律归入 static
    assertThat(MetricInputEvent.classifyResourceType("script", "/api/v1/orders"))
        .isEqualTo("static");
    assertThat(MetricInputEvent.classifyResourceType("img", null)).isEqualTo("static");
    assertThat(MetricInputEvent.classifyResourceType("", "/api/v1/orders")).isEqualTo("static");
  }

  @Test
  void classifiesCodeTypeByStatusCodeAndCompletionState() {
    // 100-399 且正常完成 -> success
    assertThat(MetricInputEvent.classifyCodeType("100", 1, null)).isEqualTo("success");
    assertThat(MetricInputEvent.classifyCodeType("200", 0, null)).isEqualTo("success");
    assertThat(MetricInputEvent.classifyCodeType("304", null, null)).isEqualTo("success");

    // 400-599 / 缺失 / 非数字 -> exception
    assertThat(MetricInputEvent.classifyCodeType("400", 1, null)).isEqualTo("exception");
    assertThat(MetricInputEvent.classifyCodeType("503", 1, null)).isEqualTo("exception");
    assertThat(MetricInputEvent.classifyCodeType("", 1, null)).isEqualTo("exception");
    assertThat(MetricInputEvent.classifyCodeType("abc", 1, null)).isEqualTo("exception");

    // HTTP 状态码为 200 但请求未正常完成（span status=ERROR 或 outcome=error/timeout）-> exception
    assertThat(MetricInputEvent.classifyCodeType("200", 2, null)).isEqualTo("exception");
    assertThat(MetricInputEvent.classifyCodeType("200", 1, Map.of("outcome.type", "error")))
        .isEqualTo("exception");
    assertThat(MetricInputEvent.classifyCodeType("200", 1, Map.of("outcome.type", "timeout")))
        .isEqualTo("exception");
  }

  @Test
  void readsOtlpExceptionWithoutChangingTheOriginalEvent() {
    RumEvent event = new RumEvent();
    Span span = new Span();
    event.setSpan(span);
    event.setEventTime(1_000_000L);
    span.setBkBizId(100);
    span.setAppName("app-a");
    span.setAttributes(Map.of("span_type", "error", "error.source", "window.error"));
    Map<String, Object> type =
        Map.of("key", "exception.type", "value", Map.of("stringValue", " TypeError "));
    span.setEvents(List.of(Map.of("name", "exception", "attributes", List.of(type))));

    MetricInputEvent flat = MetricInputEvent.fromEligibleEvent(event, 6);

    assertThat(flat).isNotNull();
    assertThat(flat.getErrorType()).isEqualTo("TypeEr");
    assertThat(flat.getErrorSource()).isEqualTo("window");
    assertThat(MetricInputEvent.from(event).getErrorType()).isEqualTo("TypeError");
    assertThat(MetricInputEvent.fromEligibleResource(event, 6)).isNull();
  }

  @Test
  void resourceErrorIsNotAnotherResourceLoad() {
    RumEvent event = new RumEvent();
    Span span = new Span();
    span.setSpanName("browser.resource_error");
    event.setSpan(span);
    event.setSpanType("error");
    assertThat(MetricInputEvent.isResourceSpan(event)).isFalse();
  }

  @Test
  void leavesResourceAndCodeTypeEmptyForNonResourceSpan() {
    Span span = new Span();
    span.setBkBizId(100);
    span.setAppName("app-a");
    span.setSpanName("view.load");
    span.setAttributes(
        Map.of(
            "resource.type", "fetch",
            "url.template", "/api/v1/users",
            "http.request.method", "GET",
            "http.response.status_code", 200));

    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setSpanType("view");

    MetricInputEvent flat = MetricInputEvent.from(event);
    assertThat(flat.getResourceType()).isEmpty();
    assertThat(flat.getCodeType()).isEmpty();
    assertThat(flat.getTargetUrlTemplate()).isEqualTo("/api/v1/users");
    assertThat(flat.getHttpRequestMethod()).isEqualTo("GET");
    assertThat(flat.getCode()).isEqualTo("200");
  }

  @Test
  void extractsAllResourceAndHttpFieldsForResourceSpan() {
    Map<String, Object> attrs = new HashMap<>();
    attrs.put("resource.type", "fetch");
    attrs.put("resource.initiator_type", "xmlhttprequest");
    attrs.put("resource.transfer_size", 4096);
    attrs.put("url.template", "/api/v1/orders/:id");
    attrs.put("http.request.method", "POST");
    attrs.put("http.response.status_code", 201);

    Span span = new Span();
    span.setBkBizId(100);
    span.setAppName("app-a");
    span.setSpanName("resource.fetch");
    span.setStartTime(1_000_000L);
    span.setEndTime(1_250_000L);
    span.setAttributes(attrs);

    SpanStatus status = new SpanStatus();
    status.setCode(1);
    span.setStatus(status);

    RumEvent event = new RumEvent();
    event.setSpan(span);
    event.setStatus(status);
    event.setSpanType("resource");

    MetricInputEvent flat = MetricInputEvent.from(event);
    assertThat(flat.getTargetUrlTemplate()).isEqualTo("/api/v1/orders/:id");
    assertThat(flat.getResourceType()).isEqualTo("api");
    assertThat(flat.getHttpRequestMethod()).isEqualTo("POST");
    assertThat(flat.getInitiatorType()).isEqualTo("xmlhttprequest");
    assertThat(flat.getCodeType()).isEqualTo("success");
    assertThat(flat.getCode()).isEqualTo("201");
    assertThat(flat.getDurationSeconds()).isEqualTo(0.25);
    assertThat(flat.getTransferSizeBytes()).isEqualTo(4096.0);
  }
}
