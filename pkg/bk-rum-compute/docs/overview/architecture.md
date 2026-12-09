# 数据流与状态

`RumJobTopology` 将同一条 `RumEvent` 分发给三个分支。各分支独立筛选，`sink.type=stdout` 时均输出到控制台。

|分支|输入条件|分组|默认输出|
| --- | --- | --- | --- |
|Session|有效时间、非空 `session.id`、完整事件身份|业务、应用、Session ID|ES 会话快照|
|View|有效时间、非空 `view.id`|业务、应用、View ID|ES 页面快照|
|Metrics|有效时间、业务、应用及各规则要求的字段|自然分钟和指标标签|VictoriaMetrics 样本|

## 输入

常用 Kafka 消息格式为包含 `items` 数组的 JSON，每个 item 对应一条 Span：

```json
{
  "bk_biz_id": 1,
  "items": [{
    "app_name": "demo",
    "trace_id": "8a9c04cff257c21fd7cb2e37ec0f75a9",
    "span_id": "65d098884e12b153",
    "span_name": "browser.view",
    "start_time": 1785241902220000,
    "end_time": 1785241902220000,
    "attributes": {
      "session.id": "session-1",
      "view.id": "view-1",
      "span_type": "view"
    }
  }]
}
```

[反序列化](../../src/main/java/com/tencent/bk/bkmonitor/rum/serde/RumEventDeserializationSchema.java)兼容历史 flat event 和 `spanStatus` 别名。事件时间统一为微秒，窗口和水位线使用毫秒。分区用的 Session ID 和 View ID 去除首尾空白，原始 Session ID 保留用于文档输出。

解析失败的消息和条目分别计入 `serde.malformed_records`、`serde.malformed_items`。限频 WARN 提供 topic、partition、offset 和条目下标，可在 Kafka 保留期内定位原始消息。业务过滤不计入解析失败。

## Session 和 View 窗口

两个分支只保存累加结果。Session 用固定哈希桶估算页面数，缺少业务、应用、Trace ID 或 Span ID 的会话事件进入审计侧输出。两个快照分支都不按 Span 身份去重，重复投递会重复累计。

|阶段|行为|
|---|---|
|划分窗口|同一实体相邻事件间隔不超过 15 分钟时合并，默认从最早事件起满 4 小时另开窗口|
|活动快照|有新事件时按处理时间的分钟边界输出，无变化时跳过|
|关闭|水位线到达窗口末端时输出关闭快照。SDK 的 `phase=end` 不提前关闭 ES 窗口|
|迟到修正|关闭后默认保留 2 小时，仍属该窗口的事件可以更新快照。清理后丢弃的迟到事件计入 `lateRecordsDropped`|

水位线默认滞后 30 秒。分区空闲满 1 分钟后，读过数据的分区按处理时间继续推进，从未收到数据的分区标记为空闲。反压时间不计入空闲时长。

[窗口合并](../../src/main/java/com/tencent/bk/bkmonitor/rum/window/WindowSupport.java)保留先创建的累加器的 `window_id`。若两段窗口都已输出，合并不会自动删除另一份 ES 文档。详见[文档 ID](../index-naming.md#文档-id)。

## 分钟指标状态

指标默认复用上游水位线。`metrics.watermark.out-of-orderness.seconds` 只覆盖指标分支。SQL 使用一分钟滚动窗口，启用 MiniBatch 和两阶段聚合配置。

|计算|保存的状态|结算与清理|
|---|---|---|
|资源和错误去重|每个分钟、事件类型和完整事件身份保存一个布尔值及定时器|水位线到达分钟末毫秒时清理。缺少身份的事件逐条计数|
|PV 和分钟 UV|按页面维度累计开始次数，对非空用户 ID 精确去重|分钟结束后输出，用户 ID 不写入标签|
|页面与会话结果|按 View ID 和 Session ID 分别记录访问状态|首次错误判异常，无错误则在结束或超时时判成功。结果不追溯，页面结束不关闭会话|
|页面体验|每个 View 保存公共维度、5 项体验峰值和最多 9 个阶段耗时|默认在开始分钟结束后等待 6 小时 15 分钟，输出最终样本并清理|

状态规模主要取决于未关闭分钟内的唯一事件数、分组内访客数和保留期内的页面数。调整窗口后关注状态大小和 Checkpoint 时长。

[SQL 设计与扩展](../development.md)介绍输入表和聚合规则。[指标口径](../Precalculate-metrics.md)列出分类、分桶和查询示例。Remote Write 使用毫秒时间戳，批量、拆包、重试和时间戳限制见[参数说明](parameters.md)。

## 算子命名与自定义监控指标

### 算子展示名（`.name()`）与状态 `uid`

Flink UI 用展示名定位算子，恢复状态时按 UID 匹配。

| 链路 | Flink UI 展示名（`.name()`） | 状态 `uid()` | 说明 |
| --- | --- | --- | --- |
| Source | `rum-events-source` | `rum-events-source` | Kafka 输入与全局 Watermark |
| Session | `session-filter-malformed` | `drop-malformed-events` | 过滤缺失 `session.id` 或无效时间的事件 |
| Session | `session-audit-missing-identity` | `drop-missing-identity` | 校验事件身份，缺失则分流至审计侧输出 |
| Session | `session-window(15m-idle,{max}h-max,{late}h-late)` | `session-session-window` | Session 事件时间会话窗口（15m 空闲 / 1m 快照） |
| Session | `session-precalculate-es-sink` | `session-precalculate-es-sink` | Session 预计算 ES Sink |
| Audit | `session-audit-kafka-sink` | `late-events-kafka-sink` | 缺身份事件审计 Kafka Sink |
| View | `view-filter-events` | `filter-view-events` | 过滤缺失 `view.id` 或无效时间的事件 |
| View | `view-window(15m-idle,{max}h-max,{late}h-late)` | `view-session-window` | View 事件时间会话窗口（15m 空闲 / 1m 快照） |
| View | `view-precalculate-es-sink` | `view-precalculate-es-sink` | View 预计算 ES Sink |
| Metrics | `metrics-watermark({ooo}s-ooo)` | `metrics-watermark` | 可选的指标分支独立 Watermark |
| Metrics | `metrics-prepare-resource-events` | `prepare-sql-metric-events` | 过滤指标事件并拍平为 `MetricInputEvent` |
|Metrics|`metrics-deduplicate-resources`|`metrics-deduplicate-resources`|资源和错误按自然分钟去重，沿用原 UID|
|Metrics|`metrics-filter-experience`|`metrics-filter-experience`|筛选有效的 View 和 Vital|
|Metrics|`metrics-finalize-experience`|`metrics-finalize-experience`|保留页面样本并在截止时输出|
|Metrics|`metrics-filter-view-outcome`|`metrics-filter-view-outcome`|筛选有效页面事件|
|Metrics|`metrics-view-outcome`|`metrics-view-outcome`|首次异常或成功关窗时派生页面结果|
|Metrics|`metrics-filter-session-outcome`|`metrics-filter-session-outcome`|过滤缺失业务、应用、时间或Session ID 的记录|
|Metrics|`metrics-finalize-session-outcome`|`metrics-finalize-session-outcome`|首次异常或成功关窗时派生会话结果|
| Metrics | `metrics-1m-tumble-<rule>` | `sql-metrics-<rule>` | Flink SQL 1m 滚动窗口结果展开（`api-requests` / `static-assets` / `errors` / `page-views` / `view-vitals` / `view-load-phases` / `view-count` / `session-count`） |
| Metrics | `metrics-remote-write-sink` | `sql-metrics-vm-sink` | Prometheus Remote Write（Protobuf + Snappy）Sink |

### 自定义 Flink 监控指标

作业通过 `flink-metrics-prometheus` 在 TaskManager 暴露自定义业务与链路指标（以下为算子内注册的相对指标名）：

| 所在算子 | 指标名 | 类型 | 说明 |
| --- | --- | --- | --- |
| `rum-events-source` | `qps.input` | Meter (60s) | Kafka 输入事件 QPS |
| `rum-events-source` | `serde.malformed_records` / `serde.malformed_items` | Counter | 解析失败的 Kafka 记录数 / `items` 条目数 |
| `rum-events-source` | `serde.flat_events` | Counter | 按历史 flat 格式解析的事件数 |
| `session-audit-missing-identity` | `session.valid_identity_events` / `session.missing_identity_events` | Counter | 身份完整通过数 / 缺身份进入审计侧输出数 |
| `session-window(...)` | `qps.session_emit` | Meter (60s) | Session 窗口快照发射 QPS |
| `session-window(...)` | `window.emitted_snapshots` / `window.closed_windows` / `window.skipped_unchanged` | Counter | Session 快照发射数 / 窗口关闭数 / 无变化跳过数 |
| `view-window(...)` | `qps.view_emit` | Meter (60s) | View 窗口快照发射 QPS |
| `view-window(...)` | `window.emitted_snapshots` / `window.closed_windows` / `window.skipped_unchanged` | Counter | View 快照发射数 / 窗口关闭数 / 无变化跳过数 |
| `metrics-prepare-resource-events` | `metrics.resource_events_in` | Counter | 进入 SQL 指标分支的有效 `resource` Span 数 |
|`metrics-prepare-resource-events`|`metrics.resource_missing_identity`|Counter|缺少完整身份而逐条统计的资源记录数|
|`metrics-prepare-resource-events`|`metrics.error_missing_identity`|Counter|缺少完整身份而逐条统计的错误记录数|
|`metrics-deduplicate-resources`|`metrics.error_duplicates`|Counter|窗口内丢弃的重复错误记录数|
|`metrics-deduplicate-resources`|`metrics.resource_duplicates`|Counter|窗口内丢弃的重复资源记录数|
| `metrics-1m-tumble-<rule>` | `qps.metrics_emit` | Meter (60s) | 展开后的 `MetricSample` 输出 QPS |
| `metrics-1m-tumble-<rule>` | `metrics.rows_in` / `metrics.samples_emitted` | Counter | SQL 窗口输出行数 / 展开的 `MetricSample` 总数 |
| `metrics-1m-tumble-<rule>` | `metrics.window_emit_latency_ms` | Histogram | 窗口结束到 SQL 产出结果的延迟（`now - window_end`，P50/P95/P99） |
| `metrics-remote-write-sink` | `vm.samples_written` / `vm.batches_sent` / `vm.bytes_sent` | Counter | 成功写入样本数 / 发送批次数 / Snappy 压缩字节数 |
| `metrics-remote-write-sink` | `vm.write_latency_ms` / `vm.e2e_write_latency_ms` | Histogram | 单次 HTTP 写入耗时 / 窗口结束到写入成功的端到端延迟（P50/P95/P99） |
| `metrics-remote-write-sink` | `vm.buffer_samples` / `vm.buffer_bytes` | Gauge | 当前未刷出的缓冲样本数与字节数 |
| `metrics-remote-write-sink` | `vm.samples_dropped_bad_timestamp` / `vm.tags_truncated` | Counter | 异常时间戳拦截数 / 超长标签截断数 |
| `metrics-remote-write-sink` | `vm.batches_split` / `vm.write_retries` / `vm.write_failures` | Counter | 超限或 `413` 拆批次数 / 重试次数 / 最终失败次数 |

## 恢复与升级

Session 和 View 窗口文档的业务计数统一为 `int`，超过 2,147,483,647 后保持上限。加载耗时样本数满后停止累加总时长，合并超限时按右侧窗口均值估算剩余样本的耗时。窗口内部用于判断快照是否更新的 `eventCount` 仍为 `long`。

原来使用 `long` 计数的窗口 POJO 与新字段类型不兼容，不能依赖相同 UID 直接恢复旧 Checkpoint 或 Savepoint。ES 模板将计数映射为 `integer`，更新模板不会修改已有索引的 `long` 映射。

旧处理时间窗口、早期 keyed-process 窗口和已删除的 `session-dedup`、`view-dedup` 状态均不能直接恢复。升级这些版本时需从空状态启动，规划 Kafka 回放和 ES 数据重建。相同 UID 不能保证状态类型兼容，升级前应验证[恢复流程](integration-tests.md)。
