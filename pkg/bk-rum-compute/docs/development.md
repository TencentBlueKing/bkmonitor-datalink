# RUM 指标的 Flink SQL 设计与扩展

**输入表、过滤条件、分组维度和时间归属都相同时，直接在原规则中追加聚合表达式。** 任一项不同，新增独立规则。需要跨分钟判断访问结果时，优先复用已有结果视图。

## 计算流程

[MetricsPipeline](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricsPipeline.java) 将 DataStream 预处理结果注册为临时视图。每条 SQL 按自然分钟和标签分组，每组返回一行。[MetricRowMapper](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricRowMapper.java) 按规则定义的列顺序将每行拆成指标样本。

```mermaid
flowchart TD
  E[归一化事件 RumEvent] --> P[筛选、拍平与去重]
  E --> V[页面和会话结果判定]
  E --> X[页面体验聚合]
  P --> T[rum_events]
  V --> A[rum_view_outcomes]
  V --> B[rum_session_outcomes]
  X --> C[rum_view_experience]
  T --> R[按规则执行分钟 SQL]
  A --> R
  B --> R
  C --> R
  D[SqlMetricRule] -. 生成查询 .-> R
  D -. 定义结果列顺序 .-> M[MetricRowMapper]
  R -->|每组一行| M
  M -->|每行多个样本| U[合并各规则的样本流]
  U -->|Remote Write| VM[(VictoriaMetrics)]
```

## 选择输入表

|临时视图|每行含义|指标示例|
|---|---|---|
|`rum_events`|一次页面开始、资源加载或错误事件|PV、分钟 UV、API 请求数、错误次数|
|`rum_view_outcomes`|一次页面访问的结果|按 `code_type` 统计成功或异常页面数|
|`rum_session_outcomes`|一次会话的结果|按 `code_type` 统计会话数，不按页面路径拆分|
|`rum_view_experience`|一页的 Web Vitals 汇总或一个加载阶段的耗时|`load_phase = ''` 选 Web Vitals，`load_phase <> ''` 选加载阶段|

同一次页面访问发生两次独立错误，`rum_events` 计两次错误，`rum_view_outcomes` 计一次异常访问。资源和错误按分钟、事件类型和事件身份去重，缺少身份时跳过去重。页面开始事件直接进入 SQL，PV 用 `COUNT(*)`，UV 用 `COUNT(DISTINCT user_id)`。跨页面相加 UV 可能重复计算同一用户。

### 样本归属时间

`event_time` 决定记录进入哪个一分钟窗口，水位线决定何时输出。`rum_events` 取 `window_end` 作为样本时间，例如 `[10:00, 10:01)` 内的事件记为 10:01。其余三张视图按 `minute_end` 额外分组，用它保留业务归属时间。

- [页面和会话结果](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/VisitOutcomeFunction.java) 归入首次有效错误或成功结算所在的分钟。`registerOutcome` 将事件时间设为 `minute_end - 1` 毫秒，避免落入下一分钟。
- [页面体验](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/ViewExperienceFunction.java) 归入页面开始分钟，默认等待 6 小时 15 分钟（最长窗口 4 小时 + 空闲间隔 15 分钟 + 迟到宽限期 2 小时）。10:00:40 开始的页面，水位线到约 16:16 才输出，样本时间仍为 10:01。

## 定义聚合规则

[SqlMetricRule](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/SqlMetricRule.java) 的 `oneMinuteTumble` 默认查询 `rum_events`。其他视图使用带 `source` 参数的重载。

|参数|作用|
|---|---|
|`name`|生成映射算子 UID `sql-metrics-<name>`，新规则名须唯一，已有规则保留原名|
|`whereClause`|生成 `WHERE` 过滤条件|
|`labels`|决定 `SELECT`、`GROUP BY` 和输出标签的顺序|
|`scalarAggsByMetricName`|将指标名映射到聚合表达式，如 `page_views` 对应 `COUNT(*)`|
|`histograms`|指定直方图名称、数值列和桶边界|

`CommonLabel` 定义 18 个公共维度的 Java 字段名和 SQL 列名。`withCommonLabels(...)` 在全部公共维度上追加标签。只按少数维度分组时，直接列出所需标签。

### 示例：按应用和 HTTP 方法统计请求数与最大耗时

现有 `apiRequestsRule()` 还按接口路径、响应码等维度分组。要合并不同接口和响应码的请求，需新增规则，只保留业务、应用和 HTTP 方法三个标签。

在 `SqlMetricRule` 中定义以下方法，并将 `apiByMethodRule()` 加入 `defaultRules()`。此示例未在默认规则中启用。

```java
private static SqlMetricRule apiByMethodRule() {
  Map<String, String> scalars = new LinkedHashMap<>();
  scalars.put("api_method_request_count", "COUNT(*)");
  scalars.put("api_method_max_duration_seconds", "MAX(duration_seconds)");
  return oneMinuteTumble(
      "api-by-method",
      "resource_type = 'api'",
      List.of("bk_biz_id", "app_name", "http_method"),
      scalars,
      List.of());
}
```

生成的 SQL 如下，无需另行维护。

```sql
SELECT bk_biz_id, app_name, http_method, window_end,
       COUNT(*) AS api_method_request_count,
       MAX(duration_seconds) AS api_method_max_duration_seconds
FROM TABLE(TUMBLE(TABLE rum_events, DESCRIPTOR(event_time), INTERVAL '1' MINUTE))
WHERE resource_type = 'api'
GROUP BY bk_biz_id, app_name, http_method, window_start, window_end
```

同一分钟内，业务 `100`、应用 `app-a` 的两个 GET 请求分别访问不同接口，耗时 0.1 秒和 0.3 秒。第一个请求的重传由上游去重，静态资源由 `WHERE` 排除。两个样本共享标签 `bk_biz_id=100, app_name=app-a, http_method=GET` 和分钟结束时间。

|指标|值|耗时全部缺失时|
|---|---:|---|
|`api_method_request_count`|2|仍为 2|
|`api_method_max_duration_seconds`|0.3|`MAX` 返回 `NULL`，不输出该样本。真实的 0 仍输出|

### 增加字段或直方图

- **新增分组字段**时，依次检查 [MetricInputEvent](../src/main/java/com/tencent/bk/bkmonitor/rum/model/MetricInputEvent.java)、`registerSourceView()` 和规则的 `labels`。只补缺失的映射，避免用完整 URL 等高基数字段分组。
- **新增直方图**时，从 [HistogramBuckets](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/HistogramBuckets.java) 选择与数值列单位一致的桶。SQL 计算 `SUM(列)`、`COUNT(列)` 和各上界的累计计数 `COUNT(*) FILTER (WHERE 列 <= 上界)`。映射器用有效样本数生成 `+Inf` 桶。每组有 `N` 个有限桶时，通常输出 `N + 3` 个样本（有限桶、`+Inf`、`_sum`、`_count`）。没有有效值时跳过整项直方图。

## 验证规则

在 [MetricsPipelineTest](../src/test/java/com/tencent/bk/bkmonitor/rum/metrics/MetricsPipelineTest.java) 中断言样本名、完整标签、数值和时间戳。示例需验证同组跨接口合并、不同方法和租户隔离、跨分钟分组、重传去重及耗时缺失。

```bash
mvn -Dtest=MetricInputEventTest,MetricsPipelineTest test
```

变更指标或标签时同步[指标口径](Precalculate-metrics.md)和[维度说明](Precalculate-metrics-dimensions.md)。涉及窗口或状态变更时，检查[状态兼容性](overview/architecture.md)并执行[恢复测试](overview/integration-tests.md)。
