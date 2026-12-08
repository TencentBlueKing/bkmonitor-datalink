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
Kafka -> 过滤非法和缺身份事件 -> keyBy(租户、应用、实体 ID)
      -> 事件时间会话窗口（15 分钟空闲，默认最长 4 小时）
      -> 处理时间每分钟快照；watermark 越过末端后关闭，默认再保留 24 小时迟到归入
```

Session 和 View 都按客户端给出的实体 ID 聚合，服务端不再按到达时间重切会话。同一 ID 上，相邻事件的事件时间间隔不超过 15 分钟时合成一个窗口；从窗口内最早事件算起达到 `session.max-duration.hours`（默认 4 小时）后强制切开，新的一段使用新的 `window_id`。活动窗口按处理时间每分钟检查一次；有新事件时输出累计快照，无变化时跳过。

Watermark 越过窗口末端后把结果标成关闭。默认再保留 `session.allowed-lateness.hours`（24 小时）：这段时间内，事件时间仍落在原窗口里的迟到或离线事件继续累加到同一份结果。宽限结束后窗口状态被清理，更晚到达的事件被丢弃，计入 Flink 的 `lateRecordsDropped`。默认 watermark 滞后 120 秒。分区超过 `watermark.idle.minutes`（默认 1 分钟）没有新记录时，已经读到过数据的分区改为按处理时间推进水位，因此没有后续数据时窗口也会关闭。从未读到数据的分区只标记为 idle。反压不计入这段空闲。SDK 的 `phase=end` 只记录正常关闭标记，不提前结束窗口。

聚合在窗口内增量累计，不保存原始事件。Session 的 view 数量按固定哈希桶近似统计。`window_id` 取这段窗口内最早事件的事件时间（毫秒）。同一窗口的快照写入同一 ES 文档；更早的事件并入时起点前移，`window_id` 随之变化。

> 关闭后的窗口在宽限期内仍保留累加状态。默认 24 小时，活跃会话很多时要观察窗口状态大小和 checkpoint 时长。

作业不按事件身份保存去重状态。同一条 Span 被重复投递或在 checkpoint 之后重放时，会再次进入当前窗口并累计。Session 分支中身份不完整的事件进入审计侧输出；View 分支只要求 `view.id` 和事件时间。

解析失败的 Kafka record 或 item 被跳过并计入 `serde.malformed_records` / `serde.malformed_items`。限频 WARN 包含 topic、partition、offset 和 item 下标，可在 Kafka 保留期内定位原始消息；日志不会覆盖每条错误，也不提供自动重放。Session/View 过滤掉的事件不包含在这两个解析指标中。

## 恢复与升级

**窗口已改为事件时间，旧的处理时间 Session Window 状态不能直接恢复。** 更早的 keyed-process 窗口状态，以及已删除的 `session-dedup` / `view-dedup` 状态，同样不能直接恢复。请从空状态启动并按实际需要规划 Kafka 回放及 ES 数据重建。`window_id` 是窗口内最早事件的事件时间（毫秒）。同一条 Span 的重放会再次累计。
