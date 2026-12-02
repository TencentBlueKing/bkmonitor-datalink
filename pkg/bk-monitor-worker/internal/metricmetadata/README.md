# 指标元数据消费模块

`metricmetadata` 消费 Collector 通过 Kafka 上报的指标元数据，解析、路由并按业务数据源聚批写入 Metadata MySQL（`metadata_timeseriesreportvalue` 与 `metadata_timeseriesreportscope`），为自定义指标管理、按服务查询指标和 Histogram 指标族展示提供数据。

```mermaid
flowchart LR
    C[Collector] --> K[Kafka]
    K --> M["ConsumeClaim → msgCh"]
    M --> L["单协程聚批（30,000 条或 30s）"]
    L --> S["MetricMetaSvc.Apply（groupCache 缓存去重）"]
    S --> DB[(MySQL)]
    S --> A[全部提交后 MarkMessage]
```

独立进程（`start_metricmetadata`）和 BMW daemon（`daemon:metricmetadata:consume`）共用同一套消费与持久化链路。

## 模块结构

包内按职责收口为 5 个核心文件：

- `config.go`：运行配置（`Options` 默认值与校验）与 Consul Kafka 连接发现（`LoadConsulConfig`）。
- `record.go`：直接 JSON 数组与 Collector `data[].dimension` 信封解码（`jsonsonic` + 强类型结构体）、APM scope 转义解码、四字节字符替换 `U+FFFD`、指纹计算与 `uint32` 小端序编解码。
- `store.go`：`MetricMetaSvc` 存储与缓存核心，维护有界 LRU+TTL `groupCache`，负责 `Apply`、`commitBatch`、`touchLastSeen`、`CheckSchema` 与 `LoadMetricRoutes`。
- `cleanup.go`：生命周期清理实现与对外入口（`ProbeSchema`、`ExpireGroup`、`PurgeDeletedMetrics`）。
- `consumer.go`：Kafka 消费组、`ConsumeClaim -> msgCh -> loop` 聚批与有界并发刷盘、5 分钟路由快照（含降级复用）、提交 offset 与指数退避重连（`Run` / `RunStandalone` / `GetTaskDimension`）。

## 配置

### Kafka 与 Consul

消费 DataID 和 Kafka 连接信息从 Consul 固定 key 读取，位于 `store.consul.pathPrefix` 下：

```text
${store.consul.pathPrefix}/metricmetadata/kafka
```

Value 使用以下 JSON 格式：

```json
{
  "data_id": 12345,
  "brokers": ["kafka.example.com:9092"],
  "topic": "metric-metadata",
  "username": "",
  "password": ""
}
```

`brokers` 中每项使用 `host:port` 格式。用户名和密码同时为空时不启用 SASL，同时填写时使用 SCRAM-SHA512。

### 消费与写入参数

配置位于 `taskConfig.metadata.metricMeta` 下：

```yaml
taskConfig:
  metadata:
    metricMeta:
      enabled: true
      consumerGroup: bkmonitor_metric_meta
      batchSize: 30000
      batchWait: 30s
      maxReportScopesPerGroup: 2000
      maxReportValuesPerGroup: 60000
```

核心及运行时可配置项如下：

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `enabled` | `false`（模块默认值 `true`） | 全局开关；需与数据源级 `enable_metric_metadata` 同时为真才入库 |
| `consulKey` | `metricmetadata/kafka` | Consul 中 Kafka 配置路径：相对路径与 `store.consul.pathPrefix` 拼接，以 `/` 开头时直接作为完整 key |
| `consumerGroup` | `bkmonitor_metric_meta` | Kafka 消费组名 |
| `batchSize` | `30000` | 单次聚批触发写入的最大记录数 |
| `batchWait` | `30s` | 聚批窗口时长上限（从窗口内首条消息开始计时） |
| `maxReportScopesPerGroup` | `2000` | 单数据源最大 scope 数；`0` 表示不限制 |
| `maxReportValuesPerGroup` | `60000` | 单数据源最大取值数；`0` 表示不限制 |
| `queueMaxMessages` | `128` | `ConsumeClaim` 到消费循环 `msgCh` 的缓冲消息数 |
| `databaseTimeout` / `drainTimeout` | `20s` / `25s` | 单次 DB 操作超时 / 会话退出排空超时 |
| `retryInterval` | `5s` | DB/Kafka 超时或 1146 缺表降级后重建消费实例前的退避时长 |
| `routeRefreshInterval` | `5m` | `DataID → group_id` 路由与开关快照刷新周期 |
| `touchInterval` | `24h` | 活跃 scope 刷新 `last_seen` 的最小间隔 |
| `kafkaOffsetReset` | `newest` | 消费组无已提交位点时的起始位点（`newest` 或 `oldest`） |

> **说明**：指标与 scope 过期时长共用 `taskConfig.metadata.global.timeSeriesMetricExpiredSeconds`（默认 30 天）；过期清理由 `RefreshTimeSeriesMetric()` 调用 `ExpireGroup()` 执行，消费任务本身不另起周期清理协程。

## 启动

启动前需由 Metadata migration 创建 `metadata_timeseriesreportscope` 与 `metadata_timeseriesreportvalue`；本模块不自动建表，表缺失（MySQL 1146）时以退避降级模式等待迁移完成。

### 独立进程

在 `pkg/bk-monitor-worker` 目录执行：

```bash
go run -tags jsonsonic ./bmw.go start_metricmetadata --config ./bmw.yaml
```

### BMW daemon

worker 监听 `metricmetadata`（或 `default`）队列即可运行固定常驻任务 `daemon:metricmetadata:consume`。

## 消息处理、缓存与可靠性

- **协议兼容**：同时支持直接记录 JSON 数组和 Collector `data[].dimension` 信封（含 `present` 位掩码）。APM scope 使用 `-` 分隔 `service_name` 与 `scope_name`，字面量 `-`、`%` 分别编码为 `%2D`、`%25`。
- **窗口去重与进程内缓存**：同批相同 `(scope_hash, field_name)` 保留时间戳较新或最后到达的一条。`MetricMetaSvc` 为每个业务数据源维护唯一一份进程内 `groupCache`，热路径通过 `slices.BinarySearch` 判断缓存命中（同日/24h 内重报零 DB 查询）；缓存仅在事务提交成功后更新，在 rebalance、冲突重试或指标删除（`PurgeDeletedMetrics`）时按组失效。
- **事务与锁顺序**：`Apply`、`ExpireGroup` 与 `Purge` 严格遵守 `scope → value` 加锁顺序，按升序主键 `WHERE id IN (...)` 批量加锁与更新，新增 scope 按批多行 `INSERT`，`scope_count` 引用数通过单条 `CASE id` 批量增减，确保与 MySQL 5.7/8.0 行为一致。
- **At-least-once 语义**：批次内所有数据源全部提交成功后才调用 `session.MarkMessage`；任一写入失败不标记 offset，结束当前消费会话并退避重放。

## 运行指标

模块自监控指标注册在项目已有 Prometheus Registry 下，统一使用 `bmw_metadata_metric_meta_` 前缀：

- `bmw_metadata_metric_meta_records_total{data_id, result}`（`applied` / `cached` / `dropped`）
- `bmw_metadata_metric_meta_dropped_total{data_id, reason}`
- `bmw_metadata_metric_meta_rows_total{table, op}`（`report_value` / `report_scope`，`insert` / `update` / `delete`）
- `bmw_metadata_metric_meta_retries_total{reason}`
- `bmw_metadata_metric_meta_db_errors_total{op, code}`
- `bmw_metadata_metric_meta_apply_seconds`

## 测试

运行单元测试（含竞态检测）：

```bash
GOTOOLCHAIN=go1.24.4 go test -race -tags jsonsonic -vet=off ./internal/metricmetadata/...
```

设置 `METRICMETADATA_TEST_DSN`（如 `root:123456@tcp(127.0.0.1:3306)/`）可自动创建隔离临时库运行真实 MySQL 端到端生命周期与吞吐测试，结束后自动清理临时库。

## 设计与压测

- 设计方案：[自定义指标元信息存储与开发方案 (PLAN.md)](https://github.com/ZhuoZhuoCrayon/ai-workspace/blob/main/knowledge/bkmonitor/issues/2026-09-15-custom-metric-metadata/PLAN.md)