# 数据流与状态

Kafka 消息由 `RumEventDeserializationSchema` 解析为 `RumEvent`，再由 `RumJobTopology` 分成 Session 和 View 两路。

| 分支 | 进入条件 | 分组字段 | 输出 |
| --- | --- | --- | --- |
| Session | `session.id` 非空，事件时间大于 0，且事件身份完整 | 业务、应用、Session ID | `SessionEvent` |
| View | `view.id` 非空，且事件身份完整 | 业务、应用、View ID | `ViewEventDocument` |

同一事件可以同时进入两路。两路分别保存状态，将聚合结果交给各自的 Elasticsearch Sink；设置 `sink.type=stdout` 时输出到控制台。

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

作业也兼容历史 flat event 格式。时间统一转换为微秒，`status` 兼容历史别名 `spanStatus`。解析规则见 [反序列化实现](../../src/main/java/com/tencent/bk/bkmonitor/rum/serde/RumEventDeserializationSchema.java)。

## 算子链（session / view 共用）

```
Kafka -> 过滤非法和缺身份事件 -> 事件身份去重 -> keyBy(租户、应用、实体 ID)
      -> ProcessingTimeSessionWindows（15 分钟 gap）
      -> ContinuousProcessingTimeTrigger（每分钟） -> 聚合快照
```

Session 和 View 均使用 Flink 内置的处理时间 Session Window。活动窗口每分钟检查一次；有新事件时输出累计快照，无变化时跳过；连续 15 分钟没有通过去重的新事件时输出关闭快照并清理窗口。SDK 的 `phase=end` 不提前关窗，也没有最大生命周期。事件时间和 watermark 不决定窗口关闭。

窗口通过 `ProcessWindowFunction` 遍历当前 Session 内的事件重建聚合结果。Session 的 view 数量按固定哈希桶近似统计。窗口开始的处理时间作为 `window_id`，同一窗口快照写入同一 ES 文档，关闭后重新打开使用新 ID。

> 当前实现优先使用内置 Session Window 简化空闲关闭与计时逻辑。窗口保留事件并在每次触发时重算，因此活跃窗口的状态和 CPU 消耗高于只保存增量累加结果的实现；高吞吐部署应重点观测窗口状态大小、checkpoint 时长和聚合算子耗时。

事件身份去重状态独立于窗口，按 `dedup.ttl.minutes` 过期；Session 分支中身份不完整的事件进入审计侧输出，View 分支过滤此类事件。TTL 过期后的重复事件可能再次累计。

去重状态按事件身份保存，Session 和 View 各有一份。容量估算应分别使用各分支的唯一事件速率乘以 TTL，再结合实际状态后端测量每项占用及过期清理延迟；调整 TTL 会改变去重覆盖范围，需结合上游重试和恢复时长确定。

解析失败的 Kafka record 或 item 被跳过并计入 `serde.malformed_records` / `serde.malformed_items`。限频 WARN 包含 topic、partition、offset 和 item 下标，可在 Kafka 保留期内定位原始消息；日志不会覆盖每条错误，也不提供自动重放。Session/View 过滤掉的事件不包含在这两个解析指标中。

## 恢复与升级

**生产聚合算子已切换为内置 Session Window，旧 keyed-process 窗口状态不能直接恢复。** 请从空状态启动并按实际需要规划 Kafka 回放及 ES 数据重建。处理时间生成的窗口 ID 在回放时可能不同：包括最近 checkpoint 之后创建的窗口，故障恢复后也可能产生新的 ES 文档。
