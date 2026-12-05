# 指标元数据消费模块

> 消费 Collector 经由 Kafka 上报的指标元数据，完成解码、路由、聚批与缓存去重，并持久化至 Metadata MySQL，为**自定义指标管理**、**按服务过滤指标**与 **Histogram 指标族视图**提供数据底座。

- **存储表**：`metadata_timeseriesreportvalue` · `metadata_timeseriesreportscope`
- **运行形态**：独立进程（`start_metricmetadata`）· BMW 常驻任务（`daemon:metricmetadata:consume`）
- **核心特性**：At-least-once 消费 · 有界 LRU+TTL 缓存 · 4 路并发刷盘 · 事务内原子归零回收

---

## 整体架构

```mermaid
flowchart LR
    subgraph Ingest["采集与缓冲"]
        C["Collector"] --> K["Kafka Topic"]
        K --> M["ConsumeClaim → msgCh"]
    end

    subgraph Pipeline["聚批与并发刷盘"]
        M --> L["窗口聚批与路由<br/>30,000 条 / 16 MiB / 30s"]
        L --> F["有界并发刷盘<br/>最多 4 组并行"]
    end

    subgraph Storage["存储与提交"]
        F --> S["MetricMetaSvc.Apply<br/>LRU+TTL groupCache"]
        S --> DB[("Metadata MySQL")]
        S --> A["全部提交成功<br/>session.MarkMessage"]
    end
```

---

## 目录与职责

包内采用扁平布局，收口为 **5 个核心实现文件** 与 **4 个对称测试文件**：

```text
internal/metricmetadata/
├── config.go            # 运行参数（Options）与 Consul Kafka 发现配置
├── record.go            # JSON/信封解码、APM scope 转义、指纹与 uint32 blob 编解码
├── store.go             # MetricMetaSvc 存储核心与有界 LRU+TTL groupCache
├── cleanup.go           # 过期清理（ExpireGroup）、删除清理（Purge）与建表探测
├── consumer.go          # Kafka 消费组、聚批并发刷盘、路由快照与退避重连
├── record_test.go       # 协议解析与编解码单元测试
├── store_test.go        # 缓存 LRU/TTL 与写入计划单元测试
├── consumer_test.go     # 消费组、路由降级与并发刷盘单元测试
└── integration_test.go  # 真实 MySQL 端到端生命周期与 20w 吞吐基准
```

---

## 快速启动与部署

> [!IMPORTANT]
> 启动前需先由 Metadata migration 创建两张 report 表；模块不自动建表，遇到表缺失（MySQL `1146`）时会自动进入退避降级模式等待迁移完成。

### 方式一：独立进程（推荐，支持多副本横向扩展）

在 `pkg/bk-monitor-worker` 目录执行：

```bash
go run -tags jsonsonic ./bmw.go start_metricmetadata --config ./bmw.yaml
```

### 方式二：BMW Daemon（单活主备高可用）

Worker 开启 `taskConfig.metadata.metricMeta.enabled: true` 且监听 `metricmetadata` 专用队列时，自动调度固定常驻任务 `daemon:metricmetadata:consume`。

| 部署形态 | 扩展能力 | 高可用机制 | 分区建议 |
| :--- | :--- | :--- | :--- |
| **独立进程** | 多副本并行（上限 = Topic 分区数） | Kafka ConsumerGroup 自动 Rebalance | 建议生产端按 `data_id` 分区，最大化缓存命中率 |
| **BMW Daemon** | 单活（同一时间 1 个 Worker 运行） | Worker 宕机自动漂移至其他节点 | 适合单实例吞吐已足够的集群 |

---

## 配置说明

### 1. Consul Kafka 发现配置

消费 DataID 与 Kafka 连接信息读取自 `${store.consul.pathPrefix}/metricmetadata/kafka`：

```json
{
  "data_id": 12345,
  "brokers": ["kafka.example.com:9092"],
  "topic": "metric-metadata",
  "username": "",
  "password": ""
}
```

> [!NOTE]
> `brokers` 使用 `host:port` 格式；`username` 与 `password` 同为空时不启用 SASL，同时填写时启用 `SCRAM-SHA512`。

### 2. 消费与写入参数（`taskConfig.metadata.metricMeta`）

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
      maxCachedGroups: 512
      cacheTTL: 30m
```

<details>
<summary><b>展开查看全部可配置项与默认值</b></summary>

| 配置项 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `enabled` | `false`（模块默认 `true`） | 全局开关；需与数据源级 `enable_metric_metadata` 同时为真才入库 |
| `consulKey` | `metricmetadata/kafka` | Consul 路径：相对路径拼接 `store.consul.pathPrefix`，`/` 开头作为完整 key |
| `consumerGroup` | `bkmonitor_metric_meta` | Kafka 消费组名 |
| `batchSize` | `30000` | 单次聚批触发刷盘的最大记录数 |
| `batchMaxBytes` | `16 MiB` | 单次聚批触发刷盘的原始消息字节上限 |
| `batchWait` | `30s` | 聚批窗口时长上限（从窗口首条消息起算） |
| `maxReportScopesPerGroup` | `2000` | 单数据源最大 scope 数；`0` 表示不限制 |
| `maxReportValuesPerGroup` | `60000` | 单数据源最大取值数；`0` 表示不限制 |
| `maxCachedGroups` | `512` | 进程内 LRU 缓存最大数据源数；`0` 表示不限制 |
| `cacheTTL` | `30m` | 单组缓存强制刷新周期（兜底跨进程清理一致性）；`0` 表示不启用 |
| `queueMaxMessages` | `128` | `ConsumeClaim` 到消费循环 `msgCh` 的缓冲消息数 |
| `databaseTimeout` | `20s` | 单次 DB 操作超时 |
| `drainTimeout` | `25s` | 会话退出时的排空超时（需大于 `databaseTimeout`） |
| `retryInterval` | `5s` | 运行时故障指数退避初始间隔（上限 `60s`，含 ±20% jitter） |
| `routeRefreshInterval` | `5m` | `DataID → group_id` 路由快照刷新周期（失败自动降级复用旧快照） |
| `touchInterval` | `24h` | 活跃 scope 刷新 `last_seen` 的最小间隔 |
| `kafkaOffsetReset` | `newest` | 消费组无已提交位点时的起始位点（`newest` / `oldest`） |

</details>

> [!TIP]
> 指标与 scope 过期时长共用 `taskConfig.metadata.global.timeSeriesMetricExpiredSeconds`（默认 30 天），由 `RefreshTimeSeriesMetric()` 调用 `ExpireGroup()` 执行，消费任务本身不另起周期清理协程。

---

## 核心设计要点

| 维度 | 实现机制 |
| :--- | :--- |
| **协议与清洗** | 兼容直接 JSON 数组与 Collector `data[].dimension` 信封（含 `present` 位掩码）；APM scope 以 `-` 分隔 `service_name` 与 `scope_name`（`-` / `%` 转义为 `%2D` / `%25`）；四字节 UTF-8 字符替换为 `U+FFFD` |
| **缓存与去重** | 同批相同 `(scope_hash, field_name)` 保留时间戳较新或最后到达记录；`MetricMetaSvc` 按数据源维护有界 **LRU+TTL `groupCache`**（单组独立互斥锁），热路径 `slices.BinarySearch` 命中（24h 内重报零 DB 写） |
| **事务与回收** | 严格遵循 `scope → value` 升序主键加锁；新 scope 按 200 行 / 4 MiB 聚批插入并以 `WHERE group_id=? AND scope_hash IN (...)` 命中唯一索引回查 ID；`commitBatch` 与 `expireOneScope` 在事务内原子删除 `scope_count=0` 取值行；`Purge` 先非锁预检再加锁 |
| **可靠与容错** | 多组批次最多 4 路并发提交，全部成功且未取消时才 `MarkMessage`；仅致命配置错误退出，DB/Kafka/Consul 瞬态故障指数退避 + jitter 自愈；MySQL 开启 `ClientFoundRows=true` 与连接生命周期回收 |

---

## 运行指标

统一注册在项目 Prometheus Registry 下，前缀 `bmw_metadata_metric_meta_`：

| 指标名 | 标签 | 说明 |
| :--- | :--- | :--- |
| `bmw_metadata_metric_meta_records_total` | `data_id`, `result` | 记录处理计数（`applied` / `cached` / `dropped`） |
| `bmw_metadata_metric_meta_dropped_total` | `data_id`, `reason` | 按丢弃原因细分的记录计数 |
| `bmw_metadata_metric_meta_rows_total` | `table`, `op` | DB 行操作计数（`report_value` / `report_scope`，`insert` / `update` / `delete`） |
| `bmw_metadata_metric_meta_retries_total` | `reason` | 事务冲突重试次数（`duplicate_key` / `version_conflict` / `value_missing` / `deadlock` / `lock_timeout`） |
| `bmw_metadata_metric_meta_db_errors_total` | `op`, `code` | DB 异常计数（`apply` / `expire` / `purge` / `routes`） |
| `bmw_metadata_metric_meta_apply_seconds` | — | 单数据源单次 `Apply()` 耗时直方图 |

---

## 测试与参考

```bash
# 1. 单元测试（含竞态检测）
GOTOOLCHAIN=go1.24.4 go test -race -tags jsonsonic -vet=off ./internal/metricmetadata/...

# 2. 真实 MySQL 端到端集成测试与 20w 吞吐基准（自动创建并清理临时库）
METRICMETADATA_TEST_DSN="root:123456@tcp(127.0.0.1:3306)/" \
  GOTOOLCHAIN=go1.24.4 go test -v -race -tags jsonsonic -vet=off ./internal/metricmetadata/...
```

- **设计方案**：[自定义指标元信息存储与开发方案 (PLAN.md)](https://github.com/ZhuoZhuoCrayon/ai-workspace/blob/main/knowledge/bkmonitor/issues/2026-09-15-custom-metric-metadata/PLAN.md)
