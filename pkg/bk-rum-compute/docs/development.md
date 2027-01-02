# RUM 分钟指标设计与扩展

**输入流、过滤条件、分组维度和时间归属都相同时，直接在对应的 `AggregateFunction` 和 `MetricWindowEmitter` 中追加聚合字段或直方图。** 任一项不同，新增独立的 1 分钟窗口分支并合入输出流。需要跨分钟判断访问结果时，优先复用已有结果流。

## 计算流程

[MetricsPipeline](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricsPipeline.java) 基于纯 DataStream API 装配指标流水线，上游共享同一 `DataStream<RumEvent>` 与 Watermark。预处理阶段通过侧输出按指标域直接分流，进入各自的 1 分钟事件时间滚动窗口（`TumblingEventTimeWindows.of(Duration.ofMinutes(1))`），由 [MetricWindowFunctions](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricWindowFunctions.java) 完成增量聚合与直方图展开，最后 `union` 为统一的 `MetricSample` 流写入 VictoriaMetrics。

```mermaid
flowchart TD
  E[归一化事件 RumEvent] --> P[metrics-extract-events 拍平与分流]
  E --> V[View / Session 结果判定]
  E --> X[ViewExperienceFunction 页面体验聚合]
  P -->|API / Static / Error 带身份| D[metrics-dedup-resource-error 5m TTL 去重]
  P -->|无身份旁路 & View Start| W1[1m 滚动窗口增量聚合]
  D -->|API / Static / Error| W1
  V -->|View / Session Outcome| W2[1m 滚动窗口聚合]
  X -->|Web Vitals & Load Phases| W3[1m 滚动窗口聚合]
  W1 -->|MetricSample| U[union 合并样本流]
  W2 -->|MetricSample| U
  W3 -->|MetricSample| U
  U -->|Remote Write| VM[(VictoriaMetrics)]
```

## 选择输入分支

|上游分支|每条记录含义|对应窗口算子 UID|指标示例|
|---|---|---|---|
|API / 静态资源 / 错误（经 `PrepareMetrics` + `DeduplicateMetrics` + `LocalMetricMiniBatchOperator`）|单次资源加载或错误事件（带身份经 5 分钟 State TTL 去重，缺身份走旁路侧输出，再经 `keyBy` 前置 Local MiniBatch 预聚合）|`metrics-1m-window-api-requests` / `metrics-1m-window-static-assets` / `metrics-1m-window-js-errors`|API 请求数与耗时/大小、静态资源加载、JS 错误次数|
|页面开始（`VIEW_STARTS` 侧输出）|一次 `view.phase=start` 事件|`metrics-1m-window-pv-and-uv`|PV（`page_views`）、分钟 UV（`minutely_unique_visitors`）|
|页面与会话结果（`VisitOutcomeFunction`）|一次页面或会话访问的最终结果（`Tuple3<MetricInputEvent, codeType, minuteEnd>`）|`metrics-1m-window-view-success-error` / `metrics-1m-window-session-success-error`|按 `code_type` 统计 `view_count`、`session_count`|
|页面体验（`ViewExperienceFunction`）|一页的 Web Vitals 汇总（主输出）或单个加载阶段耗时（`LOAD_PHASES_OUTPUT` 侧输出）|`metrics-1m-window-web-vitals` / `metrics-1m-window-page-load-phases`|5 项 Web Vitals、`view_load_phase_duration_seconds`|

同一次页面访问发生两次独立错误，`metrics-1m-window-js-errors` 计两次错误，`metrics-1m-window-view-success-error` 计一次异常访问。PV 和分钟 UV 由 `PvUvAggregate` + `PvUvWindowEmitter` 在同一窗口计算，`PvUvAccumulator.uniqueUsers` 对非空用户 ID 精确去重。跨页面或跨分钟汇总 UV 不能直接相加。

### 样本归属时间

事件时间戳决定记录落入哪个 1 分钟滚动窗口，水位线决定窗口何时触发输出。

- **实时指标（API、静态资源、JS 错误、PV/UV）**：`WindowAccumulator.minuteEnd` 为 `0`，发射时取 `window.getEnd()` 作为样本时间戳，例如 `[10:00, 10:01)` 内的事件记为 `10:01`。
- **[页面和会话结果](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/VisitOutcomeFunction.java)**：归入首次有效错误或成功结算所在的分钟；分组 Key 拼接 `minuteEnd`，并在 `WindowAccumulator.minuteEnd` 中保留原始归属分钟右边界，发射时使用 `minuteEnd` 作为样本时间戳。
- **[页面体验](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/ViewExperienceFunction.java)**：归入页面开始分钟，超时配置独立于 Session/View 明细窗口。默认在收到 `view.phase=end` 后等待 **1 分钟** 宽限即输出并清理状态；未收到 `end` 时按 **15 分钟** 空闲超时、距开始分钟满 **30 分钟** 上限兜底。样本时间戳仍保留页面开始分钟的 `minuteEnd`。

## 扩展聚合域

在 [MetricWindowFunctions](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricWindowFunctions.java) 中，每个指标域由四部分组成：

|组件|作用|
|---|---|
|标签数组（如 `API_LABELS`）|声明输出标签顺序；`COMMON_LABELS` 包含 17 个公共维度和 `url_template`，可用 `concatCommon(...)` 追加专属维度|
|Key 构造器（如 `apiKey`）|基于长度前缀编码（`length:value`）拼接无碰撞分组 Key；延迟归属域额外拼接 `minuteEnd`|
|`AggregateFunction`（如 `ApiAggregate`）|维护标准 POJO 累加器（`WindowAccumulator` 或 `PvUvAccumulator`），单条记录增量累加计数与直方图桶|
|`MetricWindowEmitter` / `PvUvWindowEmitter`|窗口触发时展开计数指标及直方图（`_bucket`、`_sum`、`_count`），并记录 `metrics.rows_in`、`metrics.samples_emitted`、`metrics.window_emit_latency_ms` 和 `qps.metrics_emit`|

在 [MetricsPipeline](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricsPipeline.java) 中挂载新窗口分支时，须分配唯一且稳定的 `.name(...)` 与 `.uid("metrics-1m-window-<domain>")`，并将输出流加入 `unionStreams(...)`。

### 增加字段或直方图

- **新增分组维度**时，依次检查 [MetricInputEvent](../src/main/java/com/tencent/bk/bkmonitor/rum/model/MetricInputEvent.java) 的字段提取、对应域的标签数组、Key 构造器以及 `AggregateFunction` 中 `labelValues` 的填充。避免用完整 URL 等高基数字段分组。
- **新增直方图**时，从 [HistogramBuckets](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/HistogramBuckets.java) 选择与数值单位一致的桶定义，并在对应 `AggregateFunction` 的 `HISTOGRAMS` 数组中注册 `HistogramDef`。摄取阶段仅对命中的单个桶执行 `O(log B)` 二分定位并递增非累计 `long[] histBuckets`，窗口发射时在 `MetricWindowEmitter` 中执行一次前缀和生成累计桶与 `+Inf` 桶。每组有 `N` 个有限桶时，通常输出 `N + 3` 个样本（有限桶、`+Inf`、`_sum`、`_count`）；无有效样本时跳过整项直方图。

## 验证规则

在 [MetricsPipelineTest](../src/test/java/com/tencent/bk/bkmonitor/rum/metrics/MetricsPipelineTest.java) 中断言样本名、完整标签、数值和时间戳，覆盖同组聚合、租户隔离、跨分钟分组、重传去重及缺失值跳过等边界情况。

```bash
mvn -Dtest=MetricInputEventTest,MetricsPipelineTest,ViewExperienceStateTest test
```

变更指标或标签时同步[指标口径与维度字典](Precalculate-metrics.md)。涉及窗口或状态变更时，检查[状态兼容性](overview/architecture.md#恢复与升级)并执行[集成测试](overview/integration-tests.md)。
