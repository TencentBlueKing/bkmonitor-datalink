# 代码结构

包根为 `com.tencent.bk.bkmonitor.rum`。

| 类或包 | 职责 |
| --- | --- |
| `RumPrecomputeJob` | 读取 JSON 和命令行参数，配置 Flink 环境，提交及停止作业 |
| `RumJobConfig` | 解析并校验运行参数 |
|`RumJobTopology`|装配 Kafka Source、Session、View、指标分支及 Sink|
| `serde` | Kafka 消息与 `RumEvent` 的转换 |
|`eventtime`|生成水位线，处理空闲分区|
|`window`|会话窗口、增量聚合与快照触发|
|`metrics`|事件去重、访问判定、页面体验、[DataStream 1m 窗口聚合与直方图展开](../development.md)|
| `aggregation` | 事件分类及 Session/View 字段累计 |
| `model` | 输入事件、聚合状态和输出对象 |
|`sink/elasticsearch/routing`|索引命名、分表选择及路由缓存|
|`sink/elasticsearch`|Session 和 View 文档映射与写入|
|`sink/victoriametrics`|通过 Remote Write 推送指标|
|`identity`|事件身份和实体键编码|
|`monitoring`|作业吞吐量、直方图和状态大小估算|
|`util`|Span 属性读取和时间转换|

源码位于 [src/main/java](../../src/main/java/com/tencent/bk/bkmonitor/rum)，测试位于 [src/test/java](../../src/test/java/com/tencent/bk/bkmonitor/rum)。

新增聚合字段时，同步检查状态模型、聚合器、输出映射、Elasticsearch 模板和字段文档。修改状态字段、key、算子 UID 或状态描述符时，需要验证 Checkpoint/Savepoint 兼容性。
