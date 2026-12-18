# 作业参数说明

作业参数由 [RumJobConfig](../../src/main/java/com/tencent/bk/bkmonitor/rum/RumJobConfig.java) 解析，ES 连接参数见 [ElasticsearchSinkFactory](../../src/main/java/com/tencent/bk/bkmonitor/rum/sink/elasticsearch/ElasticsearchSinkFactory.java)。Flink 集群配置见[部署](operation.md)。

## 1. 配置加载与作业

[RumPrecomputeJob](../../src/main/java/com/tencent/bk/bkmonitor/rum/RumPrecomputeJob.java) 按以下优先级加载配置（从高到低）

**命令行参数 → JSON 配置文件 → 代码默认值**。

- 命令行使用 `--key value`，例如 `--kafka.startup.mode earliest`。
- `--config <path>` 读取扁平 JSON 对象；所有值必须是字符串，包括数值和布尔值，如 `"120"`、`"false"`。不支持嵌套对象、数组、JSON 数字或 JSON 布尔值。
- 文件扩展名不影响解析；即使命名为 `submit.ini`，内容也必须是 JSON。
- 配置文件必须能被执行 `main` 的进程读取。Web UI / REST 提交时，需要放在 JobManager 可读取的位置。
- 本文数值参数均使用整数，单位由参数名决定；不能填写 `2h`、`15m` 之类的时长表达式。
- 枚举参数会去除两端空白并忽略大小写；布尔参数使用 `true` / `false`。
- 参数在启动时加载，没有动态刷新。添加源码未读取的参数不会自动获得相应功能，也不保证报告未知参数错误。

| 参数 | 默认值 | 类型 / 约束 | 说明 |
| --- | --- | --- | --- |
| `config` | 不读取文件 | 文件路径，可选 | 仅通过 `--config <path>` 指定；同名命令行参数覆盖文件内容 |
| `job.name` | `bk-monitor-datalink-rum-session-precompute` | 非空字符串 | Flink 作业名称；修改它不会自动修改消费组名称 |
| `parallelism` | 未设置 | 正整数，可选 | 显式覆盖作业并行度；未设置时不调用 `env.setParallelism`，沿用 Flink 提交参数（`-p` / Web UI / REST API）或集群 `parallelism.default` |

## 2. Kafka 输入

| 参数 | 默认值 | 单位 / 约束 | 说明 |
| --- | --- | --- | --- |
| `kafka.bootstrap.servers` | **必填** | 非空字符串 | Broker 地址，可逗号分隔，如 `kafka-1:9092,kafka-2:9092` |
| `kafka.topic` | **必填** | 非空字符串 | 单个输入 topic 名称；当前入口不把逗号列表拆成多个 topic |
| `kafka.group.id` | `rum-session-precompute` | 非空字符串 | Kafka 消费组；`committed` 模式读取该消费组的位点 |
| `kafka.startup.mode` | `latest` | `latest` / `earliest` / `committed` | 无恢复状态时的起始位点，具体行为见下表 |
| `kafka.fetch.min.bytes` | `1048576`（1 MiB） | 字节，正整数 | 拉取请求希望积累的最小数据量；增大有利于攒批，也可能增加低流量时的等待 |
| `kafka.fetch.max.wait.ms` | `500` | 毫秒，正整数 | 未达到最小拉取量时，Broker 等待凑批的最长时间 |
| `kafka.max.partition.fetch.bytes` | `16777216`（16 MiB） | 字节，正整数 | 单分区拉取数据量配置，按 Kafka 对批次大小的规则生效 |
| `kafka.max.poll.records` | `5000` | 条，正整数 | 单次 `poll` 最多返回的记录数 |
| `kafka.receive.buffer.bytes` | `262144`（256 KiB） | 字节，正整数 | Consumer 网络接收缓冲区大小 |
| `kafka.connections.max.idle.ms` | `540000`（9 分钟） | 毫秒，正整数 | Kafka 连接的空闲回收时长，不是 Session/View 的空闲关闭时间 |
| `kafka.partition.discovery.interval.ms` | `300000`（5 分钟） | 毫秒，正整数 | KafkaSource 发现新增分区的间隔；本应用不接受用零或负数禁用 |
| `kafka.security.protocol` | 未设置（默认 `PLAINTEXT`；仅配 `kafka.sasl.*` 默认 `SASL_PLAINTEXT`，仅配 `kafka.ssl.*` 默认 `SSL`，两者都配默认 `SASL_SSL`） | `PLAINTEXT` / `SSL` / `SASL_PLAINTEXT` / `SASL_SSL` | Kafka 安全协议 |
| `kafka.sasl.mechanism` | 启用 SASL 时默认 `PLAIN` | 字符串，如 `PLAIN` / `SCRAM-SHA-256` / `SCRAM-SHA-512` / `GSSAPI` | SASL 认证机制；忽略大小写并归一化为大写 |
| `kafka.sasl.username` | 未设置 | 非空字符串，不含换行 | SASL 用户名（`PLAIN` / `SCRAM-SHA-256` / `SCRAM-SHA-512` 简化配置，须与 `kafka.sasl.password` 同时提供，且不能与 `kafka.sasl.jaas.config` 混用） |
| `kafka.sasl.password` | 未设置 | 非空字符串，不含换行 | SASL 密码，自动转义并生成对应 LoginModule 的 `sasl.jaas.config` |
| `kafka.sasl.jaas.config` | 未设置 | 非空字符串 | 完整 JAAS 配置字符串；适用于 `GSSAPI` 等需要自定义 LoginModule 的场景，与 `username`/`password` 互斥 |
| `kafka.ssl.*` | 未设置 | 标准 Kafka SSL 客户端参数 | 任意 `kafka.ssl.*`（如 `ssl.truststore.location`、`ssl.truststore.password`、`ssl.keystore.*`、`ssl.endpoint.identification.algorithm`）自动剥离 `kafka.` 前缀后透传给 KafkaSource；要求协议为 `SSL` 或 `SASL_SSL` |

| 启动模式 | 没有 Checkpoint/Savepoint 恢复状态时的行为 |
| --- | --- |
| `latest` | 从启动时取得的最新位点读取，不回放之前积压的数据 |
| `earliest` | 从 Kafka 当前仍保留的最早可用位点读取 |
| `committed` | 从消费组已提交位点读取；没有可用位点时回退到最早可用位点 |

从 Checkpoint/Savepoint 恢复时，Source 使用恢复状态中的位点。修改 `kafka.startup.mode` 不是强制重置已恢复位点的方法。

上述拉取参数只传给输入 KafkaSource；任意额外 `kafka.*` 参数不会自动透传，迟到审计 Kafka Sink 也不会继承这些拉取参数。数值最终还受 Kafka 客户端自身的类型和范围校验约束。

## 3. Watermark 与乱序

| 参数 | 默认值 | 单位 / 约束 | 说明 |
| --- | --- | --- | --- |
| `watermark.out-of-orderness.seconds` | `30` | 秒，非负整数 | 有界乱序 Watermark 的滞后时长；不是事件接收时长的硬上限 |
| `watermark.idle.minutes` | `1` | 分钟，正整数 | 分区没有新记录后的等待时长。从未读到数据的分区标记为 idle；已经读到过数据的分区改为按处理时间推进 Watermark |
| `metrics.watermark.out-of-orderness.seconds` | 未设置（复用全局） | 秒，非负整数，可选 | 指标 1 分钟滚动窗口独立的乱序滞后时长；配置后仅覆盖指标分支 Watermark，不影响 Session/View |

Watermark 决定 Session/View 窗口何时关闭。有数据时 Watermark 停在最大事件时间减去乱序滞后。分区安静超过 `watermark.idle.minutes` 后，已有数据的分区继续按处理时间推进，因此没有后续数据时窗口也会关闭。反压期间不计入空闲。窗口关闭后是否还接收迟到事件，由下面的宽限期决定。

## 4. Session 与 View 窗口

两个分支都按实体 ID 做事件时间会话窗口。空闲 15 分钟按事件时间计算，不可配置。处理时间每分钟检查一次，有变化才输出累计值。

| 参数 | 默认值 | 单位 / 约束 | 说明 |
| --- | --- | --- | --- |
| `session.max-duration.hours` | `4` | 小时，正整数 | 从窗口内最早事件起算的最长时长。到达后同一 ID 另开一个窗口 |
| `session.allowed-lateness.hours` | `2` | 小时，非负整数 | 窗口关闭后仍接受原窗口内迟到事件的时长。`0` 表示关闭后立即丢弃 |
| `session.max.string.chars` | `512` | 字符，正整数 | 限制 Session、View 及指标分支中展示类字符串字段（如 URL 模板、User-Agent、扩展维度等）的最大长度 |

Watermark 越过窗口末端时输出关闭快照。宽限期内迟到事件更新同一份结果；宽限结束后丢弃。没有后续数据时，水位按处理时间推进，窗口仍会关闭。

Session 和 View 快照分支不按事件身份去重，指标分支对资源和错误事件按自然分钟和事件身份去重。详见 [窗口与状态](architecture.md)。

## 5. Checkpoint

| 参数 | 默认值 | 单位 / 约束 | 说明 |
| --- | --- | --- | --- |
| `checkpoint.interval.ms` | `60000`（1 分钟） | 毫秒，至少 `10` | Checkpoint 调度间隔；本应用要求正数，Flink 2.2.1 另要求至少 10 ms |
| `checkpoint.timeout.ms` | `600000`（10 分钟） | 毫秒，至少 `10` | 单次 Checkpoint 允许的最长执行时间 |
| `checkpoint.tolerable-failures` | `3` | 次，非负整数 | Flink Checkpoint 失败管理的容忍次数；`0` 表示不容忍，不是作业重启次数 |
| `checkpoint.min-pause.ms` | `30000`（30 秒） | 毫秒，非负整数 | 下一次 Checkpoint 触发前的最小暂停；`0` 表示不额外暂停 |
| `checkpoint.aligned-timeout.ms` | `30000`（30 秒） | 毫秒，非负整数 | 对齐超时后自动降级为 Unaligned Checkpoint；`0` 表示全程使用 Unaligned Checkpoint |
| `checkpoint.storage.path` | 未设置 | Flink 文件系统 URI | 可选地覆盖本作业的 Checkpoint 存储目录，例如 `hdfs://hdfs-default/flink/checkpoints/rum`；未设置时沿用 Flink 集群配置 |

入口固定启用 Flink `EXACTLY_ONCE` Checkpoint 模式，并默认开启 Unaligned Checkpoint（超 `checkpoint.aligned-timeout.ms` 自动降级）与 Buffer Debloating（`taskmanager.network.memory.buffer-debloat.enabled=true`）以缓解背压对 Checkpoint 的拖累。ES Sink、VictoriaMetrics Sink 和迟到 Kafka Sink 使用 `AT_LEAST_ONCE` 投递，不能据此宣称整个外部存储链路具有 exactly-once 结果保证。

状态后端由部署方案配置；当前 Kubernetes 部署方案使用 RocksDB。JobFlow 默认使用 Pod `emptyDir` 保存 Checkpoint，Pod 被删除或重建后不能从该状态恢复。需要持久化恢复时，可选择 HA 共享 PV、HDFS、COS 或非 HA 本地 PV。设置 `checkpoint.storage.path` 后，本作业改用该 URI 并启用 filesystem checkpoint storage。使用 HDFS 时，运行集群必须提供 Hadoop 文件系统实现和 HDFS 客户端配置。恢复兼容性见 [恢复与升级](architecture.md#恢复与升级)。

## 6. 输出目标与迟到审计

| 参数 | 默认值 | 类型 / 约束 | 说明 |
| --- | --- | --- | --- |
| `sink.type` | `es` | `es` / `elasticsearch` / `stdout` | 主输出模式：`es`/`elasticsearch` 时 Session/View 写 ES 且指标分支写 VictoriaMetrics；`stdout` 时三路均打印到控制台 |
| `late.sink.type` | `kafka` | `kafka` / `stdout` / `none` | Session 审计侧输出的目标；`none` 不注册审计 Sink |
| `late.kafka.bootstrap.servers` | 继承输入 `kafka.bootstrap.servers` | 非空字符串 | 审计 Kafka 地址，可与输入 Kafka 不同 |
| `late.kafka.topic` | `rum-events-late` | 非空字符串 | 审计 topic，需要可用的目标 topic |
| `late.kafka.security.protocol` / `late.kafka.sasl.*` / `late.kafka.ssl.*` | 未显式配置 `late.kafka.bootstrap.servers` 时继承输入 `kafka.*` 认证与 SSL，否则不启用 | 与输入 `kafka.*` 同构 | 支持 `late.kafka.security.protocol`、`late.kafka.sasl.*` 与任意 `late.kafka.ssl.*` 透传 |

审计来自 Session 分支，仅包含通过 Session ID 和时间过滤后缺少稳定身份的事件。View 没有独立的审计 Sink，解析失败或被上游过滤的数据不会自动进入该 topic。关闭后到达的事件会开启新窗口。

`late.kafka.bootstrap.servers` 和 `late.kafka.topic` 即使在 `stdout` / `none` 模式下显式提供，也仍会经过非空校验。主输出和审计输出独立选择；只设 `sink.type=stdout` 不会关闭默认的 Kafka 审计输出。

## 7. Elasticsearch 连接与批量写入

本节仅在 `sink.type=es` 或 `elasticsearch` 时用于构建两个主 Sink。

### 连接

| 参数 | 默认值 | 类型 / 约束 | 说明 |
| --- | --- | --- | --- |
| `sink.es.hosts` | `http://localhost:9200` | 地址字符串 | 逗号分隔的 ES HTTP(S) 地址，如 `http://es-1:9200,http://es-2:9200` |
| `sink.es.username` | 不设置 | 字符串，可选 | HTTP 认证用户名；必须与 `sink.es.password` 同时设置，仅设置一项会在启动时抛出 `IllegalArgumentException` |
| `sink.es.password` | 不设置 | 字符串，可选 | HTTP 认证密码；必须与 `sink.es.username` 同时设置，仅设置一项会在启动时抛出 `IllegalArgumentException` |
| `sink.es.path-prefix` | 不设置 | 非空路径，可选 | REST 路径前缀，用于代理路径，如 `/elasticsearch`；空白值被忽略 |
| `sink.es.allow-insecure` | `false` | 布尔值 | `true` 跳过 HTTPS 证书链验证，通常保持 `false` |
| `sink.es.connection.request.timeout.ms` | `5000`（5 秒） | 毫秒，非负整数 | 从连接管理器申请连接的超时 |
| `sink.es.connection.timeout.ms` | `5000`（5 秒） | 毫秒，非负整数 | 建立连接的超时 |
| `sink.es.socket.timeout.ms` | `60000`（1 分钟） | 毫秒，非负整数 | 等待 socket 数据、连续数据包之间无活动的超时 |

### Bulk

| 参数 | 默认值 | 单位 / 约束 | 说明 |
| --- | --- | --- | --- |
| `sink.es.bulk.max.actions` | `1000` | 条，正整数或 `-1` | 按缓冲操作数触发提交；`-1` 禁用该条件 |
| `sink.es.bulk.max.size.mb` | `5` | MB，正整数或 `-1` | 按缓冲大小触发提交；`-1` 禁用该条件 |
| `sink.es.bulk.flush.interval.ms` | `2000`（2 秒） | 毫秒，连接器接受 `≥0` 或 `-1` | 定时提交间隔；使用正数设置周期，`-1` 禁用定时触发 |
| `sink.es.bulk.backoff.retries` | `3` | 次，正整数 | Bulk 指数退避的最大重试次数；当前构建器不接受 `0` |
| `sink.es.bulk.backoff.delay.ms` | `1000`（1 秒） | 毫秒，非负整数 | 指数退避初始延迟 |

条数、大小和时间是各自的提交触发条件。Checkpoint 还会等待待写请求完成；批量配置可能影响输出延迟和 Checkpoint 耗时。当前退避类型固定为指数退避，没有暴露类型切换参数。

窗口固定每分钟产生聚合快照，Bulk 参数控制 Sink 提交请求的节奏；ES 查询可见时间还受索引 refresh 配置影响。

### 分表路由与缓存

| 参数 | 默认值 | 单位 / 约束 | 说明 |
| --- | --- | --- | --- |
| `precalculate.dispersed-count` | `5` | 个，正整数 | 每个预计算家族的分表数量，需与目标存储约定一致 |
| `precalculate.es.cluster-id` | `1` | 非负整数 | 参与分表节点 key 的逻辑 ES 集群 ID；不替代 `sink.es.hosts` |
| `precalculate.es.cache.max-size` | `10000` | 条，正整数 | 每个 Sink emitter 的路由缓存最大条目数；部分约束在 Sink 初始化时校验 |
| `precalculate.es.cache.ttl-minutes` | `60`（1 小时） | 分钟，正整数 | 路由缓存条目写入后的过期时长，与 Session/View 状态 TTL 无关 |

改变 cluster-id 或分表数可能改变写入路由；这些值应与目标索引规划一致。路由缓存按家族、业务、应用、集群、日期和分表数区分条目，失效后按同一配置重建。

索引命名和日期规则由代码确定，见 [索引命名](../index-naming.md)。历史的 `sink.es.index*`、`view.es.index*` 和 `*.daily-index` 参数当前不被读取。TTL 也不控制 ES 已写文档的保留或删除。

## 8. 指标写入（Prometheus Remote Write）

`sink.type` 为 `es` 或 `elasticsearch` 时，[VictoriaMetricsSink](../../src/main/java/com/tencent/bk/bkmonitor/rum/sink/victoriametrics/VictoriaMetricsSink.java) 使用 Remote Write 1.0（Protobuf + Snappy）向 `sink.vm.url` 发送 HTTP POST 请求。

| 参数 | 默认值 | 类型 / 约束 | 说明 |
| --- | --- | --- | --- |
| `sink.vm.url` | `http://localhost:4318/prometheus/write` | `http(s)` URL | Prometheus Remote Write 写入地址，按原样 URL 发送 `POST` 请求 |
| `sink.vm.result-table-id` | 不设置 | 字符串，可选 | 配置后自动注入 `result_table_id` 标签 |
| `sink.vm.token` | 不设置 | 字符串，可选 | 自定义鉴权令牌，通过 `X-BK-TOKEN` 请求头发送；可与 Basic / Bearer 认证共存 |
| `sink.vm.username` / `sink.vm.password` | 不设置 | 字符串，可选 | HTTP Basic Auth（`Authorization`），须成对提供且与 `sink.vm.bearer-token` 互斥 |
| `sink.vm.bearer-token` | 不设置 | 字符串，可选 | HTTP Bearer Token 认证（`Authorization`），与 `username`/`password` 互斥 |
| `sink.vm.batch.max-size` | `2000` | 条，正整数 | 单批最大指标样本数（触发立即 flush） |
| `sink.vm.batch.max-bytes` | `1048576`（1 MiB） | 字节，正整数 | 单次请求体最大字节数；超出或收到 HTTP `413` 时自动拆分多个请求写入（单条本身超限时单独发送） |
| `sink.vm.batch.flush-interval-ms` | `2000`（2 秒） | 毫秒，正整数 | 定时 flush 间隔 |
| `sink.vm.timeout-ms` | `15000`（15 秒） | 毫秒，正整数 | HTTP 连接与请求超时 |
| `sink.vm.max-retries` | `3` | 次，非负整数 | 对 `429`/5xx/网络异常的最大重试次数（4xx 客户端错误不重试，`413` 触发自动拆分） |
| `sink.vm.retry-delay-ms` | `500`（0.5 秒） | 毫秒，正整数 | 指数退避初始延迟（附带 ±30% 随机抖动，须不大于 `sink.vm.max-retry-delay-ms`） |
| `sink.vm.max-retry-delay-ms` | `10000`（10 秒） | 毫秒，正整数 | 指数退避与 `Retry-After` 等待的最大封顶时长 |
| `sink.vm.max-tag-length` | `512` | 字符，正整数 | 标签值最大长度，超出按安全字符边界截断 |
| `sink.vm.timestamp-check.enabled` | `true` | 布尔值 | 是否拦截 `[now - 7d, now + 1d]` 之外的异常时间戳 |
| `metrics.local-batch.enabled` | `true` | 布尔值 | 是否在 API、静态资源、JS 错误 1 分钟指标窗口前启用 Local MiniBatch 预聚合（Local-Global 两阶段聚合）；设为 `false` 回退为单阶段窗口聚合 |

## 9. 客户端停止

| 参数 | 默认值 | 单位 / 约束 | 说明 |
| --- | --- | --- | --- |
| `shutdown.timeout.seconds` | `30` | 秒，正整数 | JVM 关闭钩子等待停止请求完成的最长时间；超时或失败记录日志后继续退出 |
| `shutdown.savepoint.path` | 不设置 | 路径，可选 | 设置后调用 `stopWithSavepoint(true, ..., CANONICAL)`；未设置或为空白时调用 `cancel()` |

这两个参数用于附着运行客户端的关闭钩子。Web UI 提交分支不注册该钩子；独立集群的停止和恢复应使用 Flink CLI / REST，见 [部署](operation.md)。Savepoint 路径需要对执行保存的集群可写，不能仅在提交客户端存在。

## 10. 配置示例

### 本地观察结果

该示例读取 Kafka 保留的历史数据，两个主输出和 Session 审计都写 stdout，不连接 ES：

```bash
flink run \
  -c com.tencent.bk.bkmonitor.rum.RumPrecomputeJob \
  target/rum-compute-1.0.jar \
  --kafka.bootstrap.servers localhost:29092 \
  --kafka.topic rum-events \
  --kafka.startup.mode earliest \
  --sink.type stdout \
  --late.sink.type stdout
```

### 写入 ES 并保留审计

本例将 Session/View 窗口的迟到宽限期从默认 2 小时延长至 24 小时（页面体验指标使用独立的短周期超时，不受该参数影响）。

将配置保存为 `rum-config.json`，按环境替换 Kafka、ES 和 Remote Write 地址。

```json
{
  "job.name": "bk-monitor-datalink-rum-session-precompute",
  "parallelism": "4",
  "kafka.bootstrap.servers": "kafka-1:9092,kafka-2:9092",
  "kafka.topic": "rum-events",
  "kafka.group.id": "rum-session-precompute",
  "kafka.startup.mode": "latest",
  "watermark.out-of-orderness.seconds": "30",
  "watermark.idle.minutes": "1",
  "session.max-duration.hours": "4",
  "session.allowed-lateness.hours": "24",
  "checkpoint.interval.ms": "60000",
  "checkpoint.timeout.ms": "600000",
  "checkpoint.tolerable-failures": "3",
  "checkpoint.min-pause.ms": "30000",
  "sink.type": "es",
  "sink.es.hosts": "http://es-1:9200,http://es-2:9200",
  "sink.es.bulk.max.actions": "1000",
  "sink.es.bulk.max.size.mb": "5",
  "sink.es.bulk.flush.interval.ms": "2000",
  "precalculate.dispersed-count": "5",
  "precalculate.es.cluster-id": "1",
  "sink.vm.url": "http://bk-collector:4318/prometheus/write",
  "sink.vm.result-table-id": "2_rum_metrics",
  "late.sink.type": "kafka",
  "late.kafka.topic": "rum-events-late"
}
```

提交并通过命令行把并行度覆盖为 8：

```bash
flink run \
  -c com.tencent.bk.bkmonitor.rum.RumPrecomputeJob \
  target/rum-compute-1.0.jar \
  --config /absolute/path/rum-config.json \
  --parallelism 8
```

配置文件的环境变量占位符不会由当前 JSON 加载器自动展开。认证信息应由部署环境生成或挂载到配置文件中，不应把真实凭据写入示例或提交到仓库。

## 11. 修改参数后的生效边界

- 修改文件不会更新正在运行的作业，需要重新提交或按发布流程恢复作业。
- 旧窗口状态不兼容当前实现，不能直接从旧 savepoint 恢复。
- 修改启动位点、窗口时长或 TTL 不会重建已写入 ES 的历史结果；修改分表数也不会自动迁移旧索引。
- 参数校验通过只代表配置可被解析或相应组件接受，不代表 Kafka/ES 可达、权限正确或资源足够。部署验证和恢复测试分别见 [部署](operation.md) 与 [集成测试](integration-tests.md)。
