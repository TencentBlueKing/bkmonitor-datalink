// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.sink.victoriametrics;

import com.google.protobuf.CodedOutputStream;
import com.google.protobuf.WireFormat;
import com.tencent.bk.bkmonitor.rum.RumJobConfig;
import com.tencent.bk.bkmonitor.rum.model.MetricSample;
import com.tencent.bk.bkmonitor.rum.monitoring.SlidingWindowHistogram;
import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.time.ZonedDateTime;
import java.time.format.DateTimeFormatter;
import java.time.format.DateTimeParseException;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Base64;
import java.util.List;
import java.util.Objects;
import java.util.concurrent.ThreadLocalRandom;
import java.util.function.LongSupplier;
import javax.annotation.Nullable;
import org.apache.flink.api.common.operators.ProcessingTimeService;
import org.apache.flink.api.connector.sink2.Sink;
import org.apache.flink.api.connector.sink2.SinkWriter;
import org.apache.flink.api.connector.sink2.WriterInitContext;
import org.apache.flink.metrics.Counter;
import org.apache.flink.metrics.MetricGroup;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.xerial.snappy.Snappy;

/**
 * 将通用 {@link MetricSample} 以标准 Prometheus Remote Write 1.0 协议（Protobuf + Snappy）批量推送到
 * bk-collector / VictoriaMetrics / Prometheus Remote Write 接收端的 Flink Sink V2 实现。
 *
 * <p>采用官方 {@code protobuf-java}（{@link CodedOutputStream}）按 {@code prompb.WriteRequest} wire
 * format 编码，并经 {@code snappy-java} 压缩发送。支持自定义 {@code X-BK-TOKEN} 请求头、按请求体大小与
 * HTTP {@code 413} 自动拆分批次、字典序标签、可选注入 {@code result_table_id}、超长标签截断、
 * {@code [now - 7d, now + 1d]} 时间戳防护及 ±30% Jitter 指数退避重试。
 */
public final class VictoriaMetricsSink implements Sink<MetricSample> {
  private static final long serialVersionUID = 1L;
  private static final Logger LOG = LoggerFactory.getLogger(VictoriaMetricsSink.class);

  static final long MAX_PAST_MS = Duration.ofDays(7).toMillis();
  static final long MAX_FUTURE_MS = Duration.ofDays(1).toMillis();
  static final String REMOTE_WRITE_CONTENT_TYPE = "application/x-protobuf";
  static final String REMOTE_WRITE_CONTENT_ENCODING = "snappy";
  static final String REMOTE_WRITE_VERSION_HEADER = "X-Prometheus-Remote-Write-Version";
  static final String REMOTE_WRITE_VERSION = "0.1.0";
  static final String BK_TOKEN_HEADER = "X-BK-TOKEN";
  static final String METRIC_NAME_LABEL = "__name__";
  private static final String RESULT_TABLE_ID_TAG = "result_table_id";

  // prompb.WriteRequest / TimeSeries / Label / Sample 字段编号
  private static final int FIELD_WRITE_REQUEST_TIMESERIES = 1;
  private static final int FIELD_TIMESERIES_LABELS = 1;
  private static final int FIELD_TIMESERIES_SAMPLES = 2;
  private static final int FIELD_LABEL_NAME = 1;
  private static final int FIELD_LABEL_VALUE = 2;
  private static final int FIELD_SAMPLE_VALUE = 1;
  private static final int FIELD_SAMPLE_TIMESTAMP = 2;

  private static final int HTTP_PAYLOAD_TOO_LARGE = 413;

  private final String url;
  @Nullable private final String resultTableId;
  @Nullable private final String bkToken;
  @Nullable private final String authorizationHeader;
  private final int batchMaxSize;
  private final int batchMaxBytes;
  private final long batchFlushIntervalMs;
  private final long timeoutMs;
  private final int maxRetries;
  private final long retryDelayMs;
  private final long maxRetryDelayMs;
  private final int maxTagLength;
  private final boolean timestampCheckEnabled;

  public VictoriaMetricsSink(RumJobConfig.VictoriaMetricsConfig config) {
    Objects.requireNonNull(config, "config");
    this.url = config.url();
    this.resultTableId = config.resultTableId();
    this.bkToken = config.token();
    this.authorizationHeader = buildAuthorizationHeader(config);
    this.batchMaxSize = config.batchMaxSize();
    this.batchMaxBytes = config.batchMaxBytes();
    this.batchFlushIntervalMs = config.batchFlushIntervalMs();
    this.timeoutMs = config.timeoutMs();
    this.maxRetries = config.maxRetries();
    this.retryDelayMs = config.retryDelayMs();
    this.maxRetryDelayMs = config.maxRetryDelayMs();
    this.maxTagLength = config.maxTagLength();
    this.timestampCheckEnabled = config.timestampCheckEnabled();
  }

  @Override
  public SinkWriter<MetricSample> createWriter(WriterInitContext context) {
    ProcessingTimeService timeService =
        context == null ? null : context.getProcessingTimeService();
    MetricGroup metricGroup =
        context == null || context.metricGroup() == null
            ? null
            : context.metricGroup().addGroup("vm");
    return newWriter(timeService, metricGroup, System::currentTimeMillis);
  }

  VictoriaMetricsSinkWriter newWriter(
      @Nullable ProcessingTimeService timeService,
      @Nullable MetricGroup metricGroup,
      LongSupplier nowMillisSupplier) {
    return new VictoriaMetricsSinkWriter(this, timeService, metricGroup, nowMillisSupplier);
  }

  /**
   * 将单条 {@link MetricSample} 编码为 {@code prompb.WriteRequest} 中的一条 {@code timeseries} 字段字节
   * （含外层 field 1 tag 与长度前缀）。多条结果直接按字节拼接即构成合法的 {@code prompb.WriteRequest}。
   */
  @Nullable
  public static byte[] encodeTimeSeriesEntry(MetricSample sample, @Nullable String resultTableId)
      throws IOException {
    return encodeTimeSeriesEntry(sample, resultTableId, 512, null);
  }

  @Nullable
  static byte[] encodeTimeSeriesEntry(
      MetricSample sample,
      @Nullable String resultTableId,
      int maxTagLength,
      @Nullable Counter truncatedTagsCounter)
      throws IOException {
    String metricName = sample.getName();
    if (!isValidMetricName(metricName) || !Double.isFinite(sample.getValue())) {
      return null;
    }

    String[] rawNames = sample.getLabelNames();
    String[] rawValues = sample.getLabelValues();
    int rawCount =
        rawNames == null || rawValues == null ? 0 : Math.min(rawNames.length, rawValues.length);
    boolean hasResultTableId = resultTableId != null && !resultTableId.isEmpty();
    int maxLabels = rawCount + (hasResultTableId ? 2 : 1);

    String[] sortedNames = new String[maxLabels];
    String[] sortedValues = new String[maxLabels];
    int labelCount = 0;

    for (int i = 0; i < rawCount; i++) {
      labelCount =
          insertSortedLabel(
              sortedNames,
              sortedValues,
              labelCount,
              rawNames[i],
              rawValues[i],
              maxTagLength,
              truncatedTagsCounter);
    }
    if (hasResultTableId) {
      labelCount =
          insertSortedLabel(
              sortedNames,
              sortedValues,
              labelCount,
              RESULT_TABLE_ID_TAG,
              resultTableId,
              maxTagLength,
              truncatedTagsCounter);
    }
    // 始终以样本指标名作为 __name__，防止外部标签意外覆盖。
    labelCount =
        insertSortedLabelUnchecked(sortedNames, sortedValues, labelCount, METRIC_NAME_LABEL, metricName);

    int[] labelSizes = new int[labelCount];
    int tsBodySize = 0;
    for (int i = 0; i < labelCount; i++) {
      int labelSize =
          CodedOutputStream.computeStringSize(FIELD_LABEL_NAME, sortedNames[i])
              + CodedOutputStream.computeStringSize(FIELD_LABEL_VALUE, sortedValues[i]);
      labelSizes[i] = labelSize;
      tsBodySize +=
          CodedOutputStream.computeTagSize(FIELD_TIMESERIES_LABELS)
              + CodedOutputStream.computeUInt32SizeNoTag(labelSize)
              + labelSize;
    }

    double value = sample.getValue();
    long timestampMs = sample.getTimestampMs();
    int sampleSize =
        CodedOutputStream.computeDoubleSize(FIELD_SAMPLE_VALUE, value)
            + CodedOutputStream.computeInt64Size(FIELD_SAMPLE_TIMESTAMP, timestampMs);
    tsBodySize +=
        CodedOutputStream.computeTagSize(FIELD_TIMESERIES_SAMPLES)
            + CodedOutputStream.computeUInt32SizeNoTag(sampleSize)
            + sampleSize;

    int entrySize =
        CodedOutputStream.computeTagSize(FIELD_WRITE_REQUEST_TIMESERIES)
            + CodedOutputStream.computeUInt32SizeNoTag(tsBodySize)
            + tsBodySize;
    byte[] bytes = new byte[entrySize];
    CodedOutputStream out = CodedOutputStream.newInstance(bytes);
    out.writeTag(FIELD_WRITE_REQUEST_TIMESERIES, WireFormat.WIRETYPE_LENGTH_DELIMITED);
    out.writeUInt32NoTag(tsBodySize);

    for (int i = 0; i < labelCount; i++) {
      out.writeTag(FIELD_TIMESERIES_LABELS, WireFormat.WIRETYPE_LENGTH_DELIMITED);
      out.writeUInt32NoTag(labelSizes[i]);
      out.writeString(FIELD_LABEL_NAME, sortedNames[i]);
      out.writeString(FIELD_LABEL_VALUE, sortedValues[i]);
    }

    out.writeTag(FIELD_TIMESERIES_SAMPLES, WireFormat.WIRETYPE_LENGTH_DELIMITED);
    out.writeUInt32NoTag(sampleSize);
    out.writeDouble(FIELD_SAMPLE_VALUE, value);
    out.writeInt64(FIELD_SAMPLE_TIMESTAMP, timestampMs);
    out.checkNoSpaceLeft();
    return bytes;
  }

  /** 将指定区间的已编码 {@code TimeSeries} 片段拼接并做 Snappy 块压缩，生成 Remote Write 请求体。 */
  static byte[] encodeSnappyBatch(List<byte[]> entries, int start, int end) throws IOException {
    int totalLen = 0;
    for (int i = start; i < end; i++) {
      totalLen += entries.get(i).length;
    }
    byte[] rawProto = new byte[totalLen];
    int offset = 0;
    for (int i = start; i < end; i++) {
      byte[] entry = entries.get(i);
      System.arraycopy(entry, 0, rawProto, offset, entry.length);
      offset += entry.length;
    }
    return Snappy.compress(rawProto);
  }

  private static int insertSortedLabel(
      String[] names,
      String[] values,
      int count,
      @Nullable String key,
      @Nullable String rawValue,
      int maxTagLength,
      @Nullable Counter truncatedTagsCounter) {
    if (rawValue == null || rawValue.isEmpty() || !isValidLabelName(key)) {
      return count;
    }
    String value = truncateValue(rawValue, maxTagLength, truncatedTagsCounter);
    return insertSortedLabelUnchecked(names, values, count, key, value);
  }

  private static int insertSortedLabelUnchecked(
      String[] names, String[] values, int count, String key, String value) {
    int pos = Arrays.binarySearch(names, 0, count, key);
    if (pos >= 0) {
      values[pos] = value;
      return count;
    }
    int insertAt = -pos - 1;
    if (insertAt < count) {
      System.arraycopy(names, insertAt, names, insertAt + 1, count - insertAt);
      System.arraycopy(values, insertAt, values, insertAt + 1, count - insertAt);
    }
    names[insertAt] = key;
    values[insertAt] = value;
    return count + 1;
  }

  private static String truncateValue(
      String value, int maxTagLength, @Nullable Counter truncatedTagsCounter) {
    if (value.length() <= maxTagLength) {
      return value;
    }
    inc(truncatedTagsCounter, 1L);
    int end = maxTagLength;
    if (end > 0 && Character.isHighSurrogate(value.charAt(end - 1))) {
      end--;
    }
    return value.substring(0, end);
  }

  private static boolean isValidMetricName(@Nullable String name) {
    if (name == null || name.isEmpty()) {
      return false;
    }
    char first = name.charAt(0);
    if (!isAsciiLetter(first) && first != '_' && first != ':') {
      return false;
    }
    for (int i = 1; i < name.length(); i++) {
      char c = name.charAt(i);
      if (!isAsciiLetter(c) && !isAsciiDigit(c) && c != '_' && c != ':') {
        return false;
      }
    }
    return true;
  }

  private static boolean isValidLabelName(@Nullable String name) {
    if (name == null || name.isEmpty()) {
      return false;
    }
    char first = name.charAt(0);
    if (!isAsciiLetter(first) && first != '_') {
      return false;
    }
    for (int i = 1; i < name.length(); i++) {
      char c = name.charAt(i);
      if (!isAsciiLetter(c) && !isAsciiDigit(c) && c != '_') {
        return false;
      }
    }
    return true;
  }

  private static boolean isAsciiLetter(char c) {
    return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z');
  }

  private static boolean isAsciiDigit(char c) {
    return c >= '0' && c <= '9';
  }

  static long jitterBackoffMs(long baseMs) {
    if (baseMs <= 0L) {
      return 0L;
    }
    double factor = 0.7 + ThreadLocalRandom.current().nextDouble(0.6);
    return Math.max(1L, Math.round(baseMs * factor));
  }

  private static void inc(@Nullable Counter counter, long delta) {
    if (counter != null) {
      counter.inc(delta);
    }
  }

  @Nullable
  private static String buildAuthorizationHeader(RumJobConfig.VictoriaMetricsConfig config) {
    if (config.bearerToken() != null) {
      return "Bearer " + config.bearerToken();
    }
    if (config.username() != null && config.password() != null) {
      String raw = config.username() + ":" + config.password();
      return "Basic "
          + Base64.getEncoder().encodeToString(raw.getBytes(StandardCharsets.UTF_8));
    }
    return null;
  }

  private static final class PayloadTooLargeException extends IOException {
    private static final long serialVersionUID = 1L;

    PayloadTooLargeException(String message) {
      super(message);
    }
  }

  static final class VictoriaMetricsSinkWriter implements SinkWriter<MetricSample> {
    private final VictoriaMetricsSink options;
    private final URI endpoint;
    @Nullable private final ProcessingTimeService timeService;
    private final LongSupplier nowMillisSupplier;
    @Nullable private final Counter samplesWrittenCounter;
    @Nullable private final Counter droppedBadTimestampCounter;
    @Nullable private final Counter truncatedTagsCounter;
    @Nullable private final Counter batchesSentCounter;
    @Nullable private final Counter bytesSentCounter;
    @Nullable private final Counter batchesSplitCounter;
    @Nullable private final Counter retriesCounter;
    @Nullable private final Counter writeFailuresCounter;
    @Nullable private final SlidingWindowHistogram writeLatencyHistogram;
    @Nullable private final SlidingWindowHistogram e2eWriteLatencyHistogram;
    private final HttpClient httpClient;
    private final List<byte[]> buffer;
    private long[] bufferTimestamps;
    private volatile int bufferSamples;
    private volatile long bufferBytes;
    private boolean flushScheduled;

    VictoriaMetricsSinkWriter(
        VictoriaMetricsSink options,
        @Nullable ProcessingTimeService timeService,
        @Nullable MetricGroup metricGroup,
        LongSupplier nowMillisSupplier) {
      this.options = options;
      this.endpoint = URI.create(options.url);
      this.timeService = timeService;
      this.nowMillisSupplier = nowMillisSupplier;
      this.samplesWrittenCounter = metricGroup == null ? null : metricGroup.counter("samples_written");
      this.droppedBadTimestampCounter =
          metricGroup == null ? null : metricGroup.counter("samples_dropped_bad_timestamp");
      this.truncatedTagsCounter = metricGroup == null ? null : metricGroup.counter("tags_truncated");
      this.batchesSentCounter = metricGroup == null ? null : metricGroup.counter("batches_sent");
      this.bytesSentCounter = metricGroup == null ? null : metricGroup.counter("bytes_sent");
      this.batchesSplitCounter = metricGroup == null ? null : metricGroup.counter("batches_split");
      this.retriesCounter = metricGroup == null ? null : metricGroup.counter("write_retries");
      this.writeFailuresCounter = metricGroup == null ? null : metricGroup.counter("write_failures");
      this.writeLatencyHistogram =
          metricGroup == null
              ? null
              : SlidingWindowHistogram.register(metricGroup, "write_latency_ms");
      this.e2eWriteLatencyHistogram =
          metricGroup == null
              ? null
              : SlidingWindowHistogram.register(metricGroup, "e2e_write_latency_ms");
      if (metricGroup != null) {
        metricGroup.gauge("buffer_samples", () -> bufferSamples);
        metricGroup.gauge("buffer_bytes", () -> bufferBytes);
      }
      HttpClient.Builder clientBuilder =
          HttpClient.newBuilder().connectTimeout(Duration.ofMillis(options.timeoutMs));
      // 明文 http:// 显式使用 HTTP/1.1，避免 JDK HttpClient 默认发 Upgrade: h2c 在部分代理/网关上触发额外降级开销。
      if ("http".equalsIgnoreCase(this.endpoint.getScheme())) {
        clientBuilder.version(HttpClient.Version.HTTP_1_1);
      }
      this.httpClient = clientBuilder.build();
      int initialCapacity = Math.min(options.batchMaxSize, 1024);
      this.buffer = new ArrayList<>(initialCapacity);
      this.bufferTimestamps = new long[initialCapacity];
    }

    @Override
    public void write(MetricSample element, Context context)
        throws IOException, InterruptedException {
      if (element == null) {
        return;
      }
      if (options.timestampCheckEnabled && isOutOfAllowedTimeRange(element.getTimestampMs())) {
        inc(droppedBadTimestampCounter, 1L);
        return;
      }
      byte[] entryBytes =
          encodeTimeSeriesEntry(
              element, options.resultTableId, options.maxTagLength, truncatedTagsCounter);
      if (entryBytes == null) {
        return;
      }
      if (!buffer.isEmpty() && bufferBytes + entryBytes.length > options.batchMaxBytes) {
        flushBuffer();
      }
      appendBufferedEntry(entryBytes, element.getTimestampMs());
      if (buffer.size() >= options.batchMaxSize || bufferBytes >= options.batchMaxBytes) {
        flushBuffer();
      } else {
        scheduleFlushIfNeeded();
      }
    }

    @Override
    public void flush(boolean endOfInput) throws IOException, InterruptedException {
      flushBuffer();
    }

    @Override
    public void close() throws Exception {
      flushBuffer();
    }

    private boolean isOutOfAllowedTimeRange(long timestampMs) {
      long now = nowMillisSupplier.getAsLong();
      return timestampMs < now - MAX_PAST_MS || timestampMs > now + MAX_FUTURE_MS;
    }

    private void scheduleFlushIfNeeded() {
      if (flushScheduled || timeService == null || options.batchFlushIntervalMs <= 0L) {
        return;
      }
      flushScheduled = true;
      long targetTime = timeService.getCurrentProcessingTime() + options.batchFlushIntervalMs;
      timeService.registerTimer(
          targetTime,
          timestamp -> {
            flushScheduled = false;
            try {
              flushBuffer();
            } catch (InterruptedException e) {
              Thread.currentThread().interrupt();
              throw new RuntimeException("Interrupted while flushing metrics via Remote Write", e);
            } catch (IOException e) {
              throw new RuntimeException("Failed to flush metrics via Remote Write", e);
            }
          });
    }

    private void appendBufferedEntry(byte[] entryBytes, long timestampMs) {
      int index = buffer.size();
      if (index == bufferTimestamps.length) {
        bufferTimestamps = Arrays.copyOf(bufferTimestamps, Math.max(16, bufferTimestamps.length * 2));
      }
      buffer.add(entryBytes);
      bufferTimestamps[index] = timestampMs;
      bufferSamples = index + 1;
      bufferBytes += entryBytes.length;
    }

    private long minTimestampMs(int start, int end) {
      long minTs = Long.MAX_VALUE;
      for (int i = start; i < end; i++) {
        long ts = bufferTimestamps[i];
        if (ts > 0L && ts < minTs) {
          minTs = ts;
        }
      }
      return minTs == Long.MAX_VALUE ? 0L : minTs;
    }

    private void flushBuffer() throws IOException, InterruptedException {
      if (buffer.isEmpty()) {
        return;
      }
      flushRange(0, buffer.size());
      buffer.clear();
      bufferSamples = 0;
      bufferBytes = 0L;
    }

    private void flushRange(int start, int end) throws IOException, InterruptedException {
      int count = end - start;
      byte[] bodyBytes = encodeSnappyBatch(buffer, start, end);
      if (bodyBytes.length > options.batchMaxBytes) {
        if (count > 1) {
          inc(batchesSplitCounter, 1L);
          int mid = start + (count >>> 1);
          flushRange(start, mid);
          flushRange(mid, end);
          return;
        }
        LOG.warn(
            "Single Remote Write TimeSeries exceeds sink.vm.batch.max-bytes ({} > {}), sending"
                + " as-is",
            bodyBytes.length,
            options.batchMaxBytes);
      }
      long startNs = System.nanoTime();
      try {
        sendWithRetry(buildRequest(bodyBytes));
      } catch (PayloadTooLargeException e) {
        if (count > 1) {
          inc(batchesSplitCounter, 1L);
          LOG.warn(
              "Remote Write endpoint returned HTTP 413 for batch of {} samples ({} bytes),"
                  + " splitting in half",
              count,
              bodyBytes.length);
          int mid = start + (count >>> 1);
          flushRange(start, mid);
          flushRange(mid, end);
          return;
        }
        inc(writeFailuresCounter, 1L);
        throw e;
      } catch (IOException e) {
        inc(writeFailuresCounter, 1L);
        throw e;
      }
      long writeLatencyMs = (System.nanoTime() - startNs) / 1_000_000L;
      if (writeLatencyHistogram != null) {
        writeLatencyHistogram.update(writeLatencyMs);
      }
      if (e2eWriteLatencyHistogram != null) {
        long minTs = minTimestampMs(start, end);
        if (minTs > 0L) {
          e2eWriteLatencyHistogram.update(Math.max(0L, nowMillisSupplier.getAsLong() - minTs));
        }
      }
      inc(samplesWrittenCounter, count);
      inc(batchesSentCounter, 1L);
      inc(bytesSentCounter, bodyBytes.length);
    }

    private HttpRequest buildRequest(byte[] bodyBytes) {
      HttpRequest.Builder builder =
          HttpRequest.newBuilder(endpoint)
              .timeout(Duration.ofMillis(options.timeoutMs))
              .header("Content-Type", REMOTE_WRITE_CONTENT_TYPE)
              .header("Content-Encoding", REMOTE_WRITE_CONTENT_ENCODING)
              .header(REMOTE_WRITE_VERSION_HEADER, REMOTE_WRITE_VERSION)
              .POST(HttpRequest.BodyPublishers.ofByteArray(bodyBytes));
      if (options.authorizationHeader != null) {
        builder.header("Authorization", options.authorizationHeader);
      }
      if (options.bkToken != null) {
        builder.header(BK_TOKEN_HEADER, options.bkToken);
      }
      return builder.build();
    }

    private void sendWithRetry(HttpRequest request) throws IOException, InterruptedException {
      int maxAttempts = options.maxRetries + 1;
      IOException lastException = null;
      for (int attempt = 0; attempt < maxAttempts; attempt++) {
        HttpResponse<String> response = null;
        try {
          response =
              httpClient.send(request, HttpResponse.BodyHandlers.ofString(StandardCharsets.UTF_8));
        } catch (IOException e) {
          lastException = e;
        }

        if (response != null) {
          int status = response.statusCode();
          if (status >= 200 && status < 300) {
            return;
          }
          String errorMessage =
              "Prometheus Remote Write failed with HTTP "
                  + status
                  + " from "
                  + endpoint
                  + ": "
                  + truncateBody(response.body());
          if (status == HTTP_PAYLOAD_TOO_LARGE) {
            throw new PayloadTooLargeException(errorMessage);
          }
          IOException statusError = new IOException(errorMessage);
          if (!isRetryableStatus(status)) {
            throw statusError;
          }
          lastException = statusError;
        }

        if (attempt + 1 < maxAttempts) {
          inc(retriesCounter, 1L);
          long backoffMs = computeBackoffMs(attempt, response);
          LOG.warn(
              "Prometheus Remote Write attempt {}/{} failed, retrying in {}ms: {}",
              attempt + 1,
              maxAttempts,
              backoffMs,
              lastException.getMessage());
          Thread.sleep(backoffMs);
        }
      }
      throw lastException;
    }

    private static boolean isRetryableStatus(int status) {
      return status == 429 || status >= 500;
    }

    private long computeBackoffMs(int attempt, @Nullable HttpResponse<?> response) {
      long retryAfterMs = parseRetryAfterMs(response, nowMillisSupplier.getAsLong());
      if (retryAfterMs > 0L) {
        return Math.min(retryAfterMs, options.maxRetryDelayMs);
      }
      long factor = 1L << Math.min(attempt, 10);
      long cappedBaseMs = Math.min(options.retryDelayMs * factor, options.maxRetryDelayMs);
      return Math.min(jitterBackoffMs(cappedBaseMs), options.maxRetryDelayMs);
    }

    private static long parseRetryAfterMs(@Nullable HttpResponse<?> response, long nowMs) {
      if (response == null) {
        return -1L;
      }
      String raw = response.headers().firstValue("Retry-After").orElse(null);
      if (raw == null) {
        return -1L;
      }
      String trimmed = raw.trim();
      if (trimmed.isEmpty()) {
        return -1L;
      }
      try {
        long seconds = Long.parseLong(trimmed);
        return seconds > 0L ? seconds * 1000L : -1L;
      } catch (NumberFormatException ignored) {
        // Fallback to HTTP-date (RFC 1123) format.
      }
      try {
        long targetMs =
            ZonedDateTime.parse(trimmed, DateTimeFormatter.RFC_1123_DATE_TIME)
                .toInstant()
                .toEpochMilli();
        long deltaMs = targetMs - nowMs;
        return deltaMs > 0L ? deltaMs : -1L;
      } catch (DateTimeParseException ignored) {
        return -1L;
      }
    }

    private static String truncateBody(@Nullable String body) {
      if (body == null) {
        return "";
      }
      return body.length() <= 256 ? body : body.substring(0, 256) + "...";
    }
  }
}
