// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.metrics;

import java.io.Serializable;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * Flink SQL 指标的过滤条件、分组维度与聚合规则。
 *
 * <p>每条规则通过 {@link #oneMinuteTumble} 声明过滤条件、维度列、标量聚合与直方图规格；生成的 SQL 列顺序固定为： {@code [labels...,
 * window_end, scalarMetrics..., histogram(sum, count, buckets...)...]}，供 {@link MetricRowMapper}
 * 直接按位置展开为 {@link com.tencent.bk.bkmonitor.rum.model.MetricSample}。
 */
public final class SqlMetricRule {

  /** 声明顺序同时决定输入视图的公共列顺序和指标的分组标签顺序。 */
  enum CommonLabel {
    BK_BIZ_ID("bkBizId", "bk_biz_id"),
    APP_NAME("appName", "app_name"),
    SERVICE_NAME("serviceName", "service_name"),
    SERVICE_VERSION("serviceVersion", "service_version"),
    ENV_NAME("envName", "env_name"),
    SDK_NAME("sdkName", "sdk_name"),
    SDK_VERSION("sdkVersion", "sdk_version"),
    SDK_LANGUAGE("sdkLanguage", "sdk_language"),
    DEVICE_TYPE("deviceType", "device_type"),
    USER_AGENT_NAME("userAgentName", "user_agent_name"),
    USER_AGENT_VERSION("userAgentVersion", "user_agent_version"),
    USER_AGENT_OS_NAME("userAgentOsName", "user_agent_os_name"),
    NETWORK_CONNECTION_TYPE("networkConnectionType", "network_connection_type"),
    NETWORK_EFFECTIVE_TYPE("networkEffectiveType", "network_effective_type"),
    USER_EXT1("userExt1", "user_ext1"),
    USER_EXT2("userExt2", "user_ext2"),
    USER_EXT3("userExt3", "user_ext3"),
    URL_TEMPLATE("urlTemplate", "url_template");

    final String field;
    final String column;

    CommonLabel(String field, String column) {
      this.field = field;
      this.column = column;
    }
  }

  /** 页面、错误与资源指标共享的 17 个公共维度和页面路径。 */
  public static final List<String> COMMON_LABELS = commonLabels();

  private static List<String> commonLabels() {
    List<String> labels = new ArrayList<>();
    for (CommonLabel label : CommonLabel.values()) {
      labels.add(label.column);
    }
    return Collections.unmodifiableList(labels);
  }

  /**
   * @deprecated 仅保留旧接口的独立副本。内置指标统一使用 HistogramBuckets。
   */
  @Deprecated
  public static final double[] DURATION_BUCKETS_SECONDS =
      HistogramBuckets.DURATION_SECONDS.copyBounds();

  // 规则名参与生成 Flink 算子 UID，修改会影响状态恢复。一个规则可输出多个指标。
  private final String name;
  private final String sql;
  // 维度列同时用于 SQL 分组和结果读取，顺序必须与 SELECT 一致。
  private final List<String> labelColumns;
  private final List<String> scalarMetricNames;
  private final List<HistogramSpec> histograms;

  private SqlMetricRule(
      String name,
      String sql,
      List<String> labelColumns,
      List<String> scalarMetricNames,
      List<HistogramSpec> histograms) {
    this.name = name;
    this.sql = sql;
    this.labelColumns = List.copyOf(labelColumns);
    this.scalarMetricNames = List.copyOf(scalarMetricNames);
    this.histograms = List.copyOf(histograms);
  }

  /** 各指标域独立过滤并按自身维度聚合。 */
  public static List<SqlMetricRule> defaultRules() {
    return List.of(
        apiRequestsRule(),
        staticAssetsRule(),
        pageViewsRule(),
        oneMinuteTumble(
            VIEW_OUTCOMES,
            "view-count",
            "TRUE",
            withCommonLabels(List.of("code_type")),
            Map.of("view_count", "COUNT(*)"),
            List.of()),
        vitalsRule(),
        loadPhasesRule(),
        oneMinuteTumble(
            SESSION_OUTCOMES,
            "session-count",
            "TRUE",
            sessionLabels(),
            Map.of("session_count", "COUNT(*)"),
            List.of()),
        oneMinuteTumble(
            "errors",
            "span_type = 'error'",
            withCommonLabels(List.of("error_type", "error_source")),
            Map.of("error_count", "COUNT(*)"),
            List.of()));
  }

  static final String VIEW_OUTCOMES = "rum_view_outcomes";
  static final String SESSION_OUTCOMES = "rum_session_outcomes";

  private static List<String> sessionLabels() {
    List<String> labels = new ArrayList<>(COMMON_LABELS);
    labels.remove(CommonLabel.URL_TEMPLATE.column);
    labels.add("code_type");
    return Collections.unmodifiableList(labels);
  }

  static final String EXPERIENCE_VIEW = "rum_view_experience";

  private static SqlMetricRule vitalsRule() {
    return oneMinuteTumble(
        EXPERIENCE_VIEW,
        "view-vitals",
        "load_phase = ''",
        withCommonLabels(List.of("loading_type")),
        Map.of(),
        List.of(
            HistogramBuckets.PAINT_SECONDS.histogram("view_lcp_seconds", "lcp"),
            HistogramBuckets.INP_SECONDS.histogram("view_inp_seconds", "inp"),
            HistogramBuckets.CLS.histogram("view_cls", "cls"),
            HistogramBuckets.PAINT_SECONDS.histogram("view_fcp_seconds", "fcp"),
            HistogramBuckets.TTFB_SECONDS.histogram("view_ttfb_seconds", "ttfb")));
  }

  private static SqlMetricRule loadPhasesRule() {
    return oneMinuteTumble(
        EXPERIENCE_VIEW,
        "view-load-phases",
        "load_phase <> ''",
        withCommonLabels(List.of("loading_type", "load_phase")),
        Map.of(),
        List.of(
            HistogramBuckets.LOAD_PHASE_SECONDS.histogram(
                "view_load_phase_duration_seconds", "phase_seconds")));
  }

  private static SqlMetricRule pageViewsRule() {
    Map<String, String> scalars = new LinkedHashMap<>();
    scalars.put("page_views", "COUNT(*)");
    scalars.put("minutely_unique_visitors", "COUNT(DISTINCT user_id)");
    return oneMinuteTumble("page-views", "span_type = 'view'", COMMON_LABELS, scalars, List.of());
  }

  private static SqlMetricRule apiRequestsRule() {
    return oneMinuteTumble(
        "api-requests",
        "resource_type = 'api'",
        withCommonLabels(
            List.of("target_url_template", "resource_type", "http_method", "code_type", "code")),
        Map.of("api_request_count", "COUNT(*)"),
        List.of(
            HistogramBuckets.DURATION_SECONDS.histogram(
                "api_request_duration_seconds", "duration_seconds"),
            HistogramBuckets.API_SIZE_BYTES.histogram(
                "api_response_size_bytes", "response_size_bytes"),
            HistogramBuckets.API_SIZE_BYTES.histogram(
                "api_transfer_size_bytes", "transfer_size_bytes")));
  }

  private static SqlMetricRule staticAssetsRule() {
    return oneMinuteTumble(
        "static-assets",
        "resource_type = 'static'",
        withCommonLabels(
            List.of("target_url_template", "resource_type", "code_type", "code", "initiator_type")),
        Map.of("asset_load_count", "COUNT(*)"),
        List.of(
            HistogramBuckets.DURATION_SECONDS.histogram(
                "asset_load_duration_seconds", "duration_seconds"),
            HistogramBuckets.ASSET_SIZE_BYTES.histogram(
                "asset_response_size_bytes", "response_size_bytes"),
            HistogramBuckets.ASSET_SIZE_BYTES.histogram(
                "asset_transfer_size_bytes", "transfer_size_bytes")));
  }

  /** 构造标准 1 分钟事件时间滚动窗口（TVF TUMBLE）规则。 */
  public static SqlMetricRule oneMinuteTumble(
      String name,
      String whereClause,
      List<String> labels,
      Map<String, String> scalarAggsByMetricName,
      List<HistogramSpec> histograms) {
    return oneMinuteTumble(
        MetricsPipeline.SOURCE_VIEW_NAME,
        name,
        whereClause,
        labels,
        scalarAggsByMetricName,
        histograms);
  }

  private static SqlMetricRule oneMinuteTumble(
      String source,
      String name,
      String whereClause,
      List<String> labels,
      Map<String, String> scalarAggsByMetricName,
      List<HistogramSpec> histograms) {
    String labelSelect = String.join(", ", labels);
    List<String> selectItems = new ArrayList<>();
    selectItems.add(labelSelect);
    // 体验和会话结果的 window_end 包含等待时间，写入时用 minute_end 保留原始归属分钟。
    boolean delayed = !MetricsPipeline.SOURCE_VIEW_NAME.equals(source);
    selectItems.add(delayed ? "minute_end" : "window_end");

    List<String> scalarNames = new ArrayList<>(scalarAggsByMetricName.size());
    for (Map.Entry<String, String> entry : scalarAggsByMetricName.entrySet()) {
      scalarNames.add(entry.getKey());
      selectItems.add(entry.getValue() + " AS " + entry.getKey());
    }
    for (HistogramSpec hist : histograms) {
      selectItems.addAll(hist.sqlSelectExpressions());
    }

    String sql =
        "SELECT "
            + String.join(", ", selectItems)
            + " FROM TABLE(TUMBLE(TABLE "
            + source
            + ", DESCRIPTOR(event_time), INTERVAL '1' MINUTE)) "
            + "WHERE "
            + whereClause
            + " GROUP BY "
            + labelSelect
            + ", window_start, window_end"
            + (delayed ? ", minute_end" : "");
    return new SqlMetricRule(name, sql, labels, scalarNames, histograms);
  }

  public static List<String> withCommonLabels(List<String> extraLabels) {
    List<String> combined = new ArrayList<>(COMMON_LABELS.size() + extraLabels.size());
    combined.addAll(COMMON_LABELS);
    combined.addAll(extraLabels);
    return Collections.unmodifiableList(combined);
  }

  public String name() {
    return name;
  }

  public String sql() {
    return sql;
  }

  public List<String> labelColumns() {
    return labelColumns;
  }

  public List<String> scalarMetricNames() {
    return scalarMetricNames;
  }

  public List<HistogramSpec> histograms() {
    return histograms;
  }

  static String formatBucketBound(double value) {
    if (value == Math.rint(value) && value >= Long.MIN_VALUE && value <= Long.MAX_VALUE) {
      return Long.toString((long) value);
    }
    return Double.toString(value);
  }

  /** 声明式直方图规格：在 Flink SQL 内生成 O(1) 增量分桶聚合，输出 {@code _bucket / _sum / _count}。 */
  public static final class HistogramSpec implements Serializable {
    private static final long serialVersionUID = 1L;

    // 直方图基础名，输出时追加 _sum、_count 或 _bucket。
    private final String metricName;
    // SQL 输入视图中的样本列，单位必须与所选桶上界一致。
    private final String valueColumn;
    // SQL 比较值和 le 标签共用同一份文本，避免同一上界被写成 1 和 1.0 两条时序。
    private final List<String> bucketLabels;

    private HistogramSpec(String metricName, String valueColumn, double[] buckets) {
      if (buckets == null || buckets.length == 0) {
        throw new IllegalArgumentException(
            "Histogram '" + metricName + "' buckets must not be empty");
      }
      List<String> labels = new ArrayList<>(buckets.length);
      for (int i = 0; i < buckets.length; i++) {
        if (!Double.isFinite(buckets[i])) {
          throw new IllegalArgumentException(
              "Histogram '" + metricName + "' bucket bound must be finite: " + buckets[i]);
        }
        if (i > 0 && buckets[i] <= buckets[i - 1]) {
          throw new IllegalArgumentException(
              "Histogram '" + metricName + "' buckets must be strictly increasing");
        }
        labels.add(formatBucketBound(buckets[i]));
      }
      this.metricName = metricName;
      this.valueColumn = valueColumn;
      this.bucketLabels = List.copyOf(labels);
    }

    public static HistogramSpec of(String metricName, String valueColumn, double[] buckets) {
      return new HistogramSpec(metricName, valueColumn, buckets);
    }

    public String metricName() {
      return metricName;
    }

    List<String> bucketLabels() {
      return bucketLabels;
    }

    List<String> sqlSelectExpressions() {
      List<String> exprs = new ArrayList<>(bucketLabels.size() + 2);
      exprs.add("SUM(" + valueColumn + ") AS " + metricName + "__h_sum");
      // COUNT(列) 排除缺失值，保留真实的 0。例如没有传输大小的请求仍计入请求次数。
      exprs.add("COUNT(" + valueColumn + ") AS " + metricName + "__h_count");
      // 累计桶包含上界。例如 0.1 秒同时计入 le=0.1 和所有更大的桶。
      for (int i = 0; i < bucketLabels.size(); i++) {
        exprs.add(
            "COUNT(*) FILTER (WHERE "
                + valueColumn
                + " <= "
                + bucketLabels.get(i)
                + ") AS "
                + metricName
                + "__h_b"
                + i);
      }
      return exprs;
    }
  }
}
