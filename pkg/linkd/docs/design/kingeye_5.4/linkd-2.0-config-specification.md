---
title: Linkd 2.0 全量配置格式规范（定稿基线）
module: linkd
status: draft-frozen-for-implementation
updated: 2026-12-09
---

# Linkd 2.0 全量配置格式规范（定稿基线）

本文档汇总并冻结 Linkd 2.0 所需的全部配置格式，涵盖 **进程静态启动配置（`linkd.yaml`）**、**基础动态配置（`EventSource` / `dynamic_config` / 单表字段目录与 `field_bindings`）**、**五类 As-Code 业务策略配置** 以及 **控制面 v2 发布 / 校验 / 预览接口契约**。

> **范围与拍板边界（2026-12-09 对齐更新）**：
> 1. **告警源插件完全外部化，Linkd 仅作为统一标准告警接收端**：Linkd 2.x 不再关注或承载告警源插件管理、插件运行时（Python Runtime）、主动拉取/恢复周期调度及第三方原始数据清洗能力，上述能力完全外部化。Linkd 仅负责实现统一的标准告警接收端（支持标准 REST/HTTP 接收并入 Kafka 及既有 Kafka 订阅接入，支持按来源鉴权与携带额外自定义扩展字段并配合单表字段定义），对上游推送方保持无感知（不区分数据由外部插件推送还是由用户/第三方监控系统直接推送）。
> 2. **告警处理（`linkd run handle`）与原子动作执行边界**：本次改造后，**告警处理编排本身迁入 Linkd 独立 `handle` 进程负责**（五级仲裁与决策冻结、内置分派/自动关闭/审批、升级与提醒、工单/自愈状态跟踪与 `CloseAlertCommand` 闭环）；仅涉及 **Python Runtime / 外部原子动作执行**（工单建单/查单、自愈建启/查态、辅助分析等）的部分，**本阶段暂时继续由 KAC 负责执行**，并在 `handle.action_executor` 中抽象统一执行契约，以便后续平滑切换至**独立的原子执行服务**。
> 3. **2.0 架构收口与去中转共识**：字段管理合并为**单表 + 路径映射 + 租户/`bk_biz_id`（全局 `0`）隔离**；**`Event` 与 `Alert` 均重构为直接面向检索的结构（丰富后覆盖本体字段 + 记录 `raw_overrides` 原值与 `enrich_trace` 过程）**，后续 KAC 告警中心直接检索 Linkd `Event` / `Alert`，**不再经过 KAC 原本的 `alarm_event` 作为中转**；模板渲染统一采用纯大括号变量替换 `{{...}}`（禁止 Python/Jinja 脚本）。

---

## 目录

1. [配置总览与归属矩阵](#1-配置总览与归属矩阵)
2. [进程静态启动配置（`linkd.yaml`）](#2-进程静态启动配置linkdyaml)
3. [告警源动态配置（`EventSource`）](#3-告警源动态配置eventsource)
4. [全局动态配置（`dynamic_config`）](#4-全局动态配置dynamic_config)
5. [单表字段目录与发布态 `field_bindings`](#5-单表字段目录与发布态-field_bindings)
6. [五类策略通用 As-Code 骨架与公共原语](#6-五类策略通用-as-code-骨架与公共原语)
7. [五类业务策略精确 Schema 与完整样例](#7-五类业务策略精确-schema-与完整样例)
8. [Linkd 控制面 v2 发布、校验与预览协议](#8-linkd-控制面-v2-发布校验与预览协议)
9. [全链路通用约束与长度边界](#9-全链路通用约束与长度边界)

---

## 1. 配置总览与归属矩阵

| 类别 | 配置对象 | 管理面 / 来源 | Linkd 消费入口 | 2.0 状态 |
| --- | --- | --- | --- | --- |
| **静态配置** | `linkd.yaml` | 部署文件 | 各进程 `--config` 启动加载 | 沿用既有结构；移除合并控制面配置；新增独立 `handle:` 段（`action_executor` 本期指向 KAC，后续切换至独立原子执行服务） |
| **动态基础配置** | `EventSource` | 控制面 API / Provider / `import` | `PUT /api/v1/event-sources/{id}` | 移除 `storage.type=internal_merge`；告警源插件与主动调度完全外部化，Linkd 仅聚焦统一标准告警接收端（支持额外扩展字段与统一鉴权，无感知外部插件推送或用户直推） |
| **动态基础配置** | `dynamic_config` | Kingeye MySQL / Redis 同步 | `GET /internal/settings/severity` | 沿用现行实现（同步全局 `Severity` 等级表） |
| **动态元数据** | 单表字段目录 → `field_bindings` | KAC 单张字段表（按租户 + `bk_biz_id`） | 随策略 v2 发布冻结至 `Release` | **单表简化**：取代旧三表与 `stage × usage` 笛卡尔映射 |
| **业务策略** | `AlertEnrichPolicy` | KAC 单表 `kac_alert_policy` | `PUT /api/v2/policies/AlertEnrichPolicy/{id}` | Raw Alert 域，`scope.source`，`cmdb` + `normal` |
| **业务策略** | `AlertSuppressionPolicy` | KAC 单表 `kac_alert_policy` | `PUT /api/v2/policies/AlertSuppressionPolicy/{id}` | Raw Alert 域，`scope.space`，仅防抖（`debounce`） |
| **业务策略** | `AlertShieldPolicy` | KAC 单表 `kac_alert_policy` | `PUT /api/v2/policies/AlertShieldPolicy/{id}` | Alert 域，`scope.space`，仅时间屏蔽（`shield`） |
| **业务策略** | `AlertConvergencePolicy` | KAC 单表 `kac_alert_policy` | `PUT /api/v2/policies/AlertConvergencePolicy/{id}` | Alert 域，`scope.space`，`custom_dependency` / `cmdb_dependency` / `aggregate` |
| **业务策略** | `AlertHandlePolicy` | KAC 单表 `kac_alert_policy` | `PUT /api/v2/policies/AlertHandlePolicy/{id}` | Alert 域，`scope.space`，由 Linkd `handle` 进程编排执行；涉及原 Python Runtime 的原子动作本期暂由 KAC 执行 |

---

## 2. 进程静态启动配置（`linkd.yaml`）

对应源码基线：`pkg/linkd/internal/config/`。2.0 完整参考结构如下（凭据占位仅作示例，实际部署不得写入仓库）：

```yaml
logging:
  level: info            # debug | info | warn | error
  format: json           # json | text

telemetry:
  metrics:
    exporter: prometheus # prometheus | none
    prometheus:
      listen_address: 127.0.0.1:9464

# 进程角色与中心调度配置（拆分进程部署时必填）
dispatch:
  listen_address: 127.0.0.1:8080
  jwt_secret_key: "${LINKD_JWT_SECRET_KEY}"
  worker_token: "${LINKD_WORKER_TOKEN}"

worker:
  control_plane_url: http://127.0.0.1:8080
  worker_token: "${LINKD_WORKER_TOKEN}"
  selector_labels: {}
  require_explicit_selector: false

# 统一后端存储（2.0 生产核心存储已收敛为纯 Elasticsearch + Redis）
storage:
  repository: elasticsearch
  elasticsearch:
    addresses:
      - http://127.0.0.1:9200
    index_prefix: linkd
    number_of_replicas: 0
    refresh_interval_seconds: 5
    active_alert_refresh_interval_seconds: 5
    alert_log_translog_durability: async
    time_partition:
      event_bucket_days: 7
      alert_history_bucket_days: 7
      alert_log_bucket_days: 7
      precreate_past_buckets: 1
      precreate_future_buckets: 1
      max_buckets_per_entity: 512
      max_future_skew_seconds: 300
  redis:
    mode: standalone     # standalone | sentinel | cluster
    address: 127.0.0.1:16379
    password: ""
    database: 0

# 全局默认等级表（control_plane.dynamic_config.enabled=false 时生效）
severity:
  default_severity: warning
  levels:
    - { name: critical, priority: 1 }
    - { name: warning,  priority: 2 }
    - { name: info,     priority: 3 }

# Cleaner 进程运行预算
cleaner:
  worker_count: 8
  max_batch_messages: 128
  max_batch_bytes: 4194304
  batch_wait_milliseconds: 20
  max_concurrent_batches: 2
  max_inflight_messages: 512
  max_inflight_bytes: 16777216
  max_inflight_per_lane: 256
  resume_inflight_per_lane: 128
  process_timeout_seconds: 30
  retry_max_attempts: 3
  retry_max_elapsed_seconds: 120
  shutdown_drain_timeout_seconds: 30

# Lifecycle 进程运行预算
lifecycle:
  severity_upgrade_policy: close_and_create # close_and_create | update_current
  concurrency: 32
  elasticsearch_write_batch:
    enabled: true
    max_bytes: 4194304
  process_timeout_seconds: 30
  retry_max_attempts: 3
  retry_max_elapsed_seconds: 120
  signal:
    stream: linkd:lifecycle:signals
    group: linkd-lifecycle
    consumer_prefix: linkd-lifecycle
    create_group: true
    read_block_milliseconds: 1000
    claim_min_idle_seconds: 300
    max_batch_messages: 64
    max_inflight_messages: 64
    max_message_bytes: 65536
  mailbox:
    key_prefix: linkd:lifecycle:mailbox
    max_pending: 128
    max_drain_events: 128
    backpressure:
      cache_ttl_seconds: 1
      query_timeout_seconds: 1
      high_watermark: 256
      low_watermark: 128
  lock:
    key_prefix: linkd:lifecycle:lock
    ttl_seconds: 60
    renew_interval_seconds: 20
    retry_delay_milliseconds: 500
    release_timeout_seconds: 3

# Control Plane（保持轻量：调度 / 策略发布 / 屏蔽收敛巡检 / 归档）
control_plane:
  close:
    concurrency: 16
  # 注：2.0 废弃旧 merge 控制面配置，收敛巡检/收尾预算归入 convergence 段
  convergence:
    batch_size: 128
    concurrency: 8
  active_index:
    poll_interval_seconds: 1
    reconcile_interval_seconds: 60
    operation_timeout_seconds: 60
    page_size: 2000
    max_bytes: 33554432
  dynamic_config:
    enabled: false
  elasticsearch:
    schema_and_active_reconcile_interval_seconds: 3600
    bucket_reconcile_interval_seconds: 21600
    archive_interval_seconds: 5
    archive_batch_size: 1000
    archive_worker_count: 1
  redis_stream:
    enabled: true
    reconcile_interval_seconds: 10
    operation_timeout_seconds: 3
    max_entries: 100000
    trim_batch_size: 10000
    max_trim_entries_per_cycle: 100000

# 公共外部只读依赖（不随 EventSource 发布）
resources:
  database: {}           # 只读关系库（支持 mysql / dm）
  onemodel: {}           # OneModel ES / 拓扑查询
  kingeye_display: {}    # 展示文案/指标目录只读源

# [过渡兼容段] 原 KAC alarm_event 中转投影（2.0 目标架构中 KAC 告警中心直接检索 Linkd Event/Alert，切流完成后本段可关闭下线）
plugins:
  kac:
    enabled: false
    alarm_event_index: "alarm_event"
    alarm_event_bucket_days: 7
    elasticsearch:
      addresses:
        - http://127.0.0.1:9200
      number_of_shards: 3
      number_of_replicas: 1
      max_result_window: 50000
      total_fields_limit: 5000
    action_endpoint: "http://127.0.0.1:8000/kac/internal/linkd/action/"
    rabbitmq:
      url: "amqp://user:pass@127.0.0.1:5672/vhost"
      queue: "kac_alarm_execute"
    jwt:
      secret_key: "${KAC_JWT_SECRET_KEY}"
      username: "admin"
    delivery:
      channels: 64
      action_concurrency: 64
      action_buffer: 10000

# 独立 handler 进程配置（linkd run handle，告警处理编排归 Linkd）
handle:
  enabled: true
  # 处置执行记录与共享运行库（execute_owners / execute_decisions / handle_step_executions / 升级与提醒进度）
  database:
    driver: mysql          # mysql | dm
    dsn: ""                # 实际凭据由本地配置或环境变量注入，不提交仓库
  # 消费 Lifecycle 产出的处置触发（Redis Stream）
  queue:
    stream: linkd:handle:triggers
    group: linkd-handle
    consumer_prefix: linkd-handle
    concurrency: 32
  # 后台异步 Worker 预算
  workers:
    upgrade_interval_seconds: 15
    reminder_interval_seconds: 15
    healing_poll_interval_seconds: 15
    ticket_poll_interval_seconds: 30
    notify_concurrency: 32
  # 只读资产依赖（共享日历 / 值班组 / 组织 / 通知模板）
  assets:
    base_url: "http://127.0.0.1:8000"
    timeout_seconds: 10
    jwt:
      secret_key: "${KAC_JWT_SECRET_KEY}"
      username: "admin"
  # 外部原子动作执行器（对应原 Python Runtime 承担的工单/自愈/分析等原子调用）
  # 本期 provider=kac（暂时继续由 KAC 负责执行），后续切换至独立原子执行服务（atomic_service）
  action_executor:
    provider: kac          # kac（本期）| atomic_service（后续独立原子执行服务）
    endpoint: "http://127.0.0.1:8000/kac/internal/linkd/action-execute/"
    timeout_seconds: 15
    max_response_bytes: 1048576
    jwt:
      secret_key: "${KAC_JWT_SECRET_KEY}"
      username: "admin"

# 仅用于 `linkd event-source import --file` 显式导入，常驻进程不自动加载
event_sources: []
```

---

## 3. 告警源动态配置（`EventSource`）

通过 `PUT /api/v1/event-sources/{id}`（带 `expected_revision` CAS）管理并发布不可变 `EventSourceRelease`。

**2.0 调整与告警源外部化边界**：
- **移除** `storage.type = internal_merge`（原 `builtin_alarm_merge` 内置合并来源随旧合并下线）；
- **告警源插件与主动采集调度完全外部化**：Linkd 不再内建或维护告警源插件管理、插件运行时（Python Runtime）及主动拉取/查恢复周期调度能力，`EventSource` 配置不包含来源插件绑定与主动调度字段；
- **Linkd 仅作为统一标准告警接收端**：Linkd 对上游推送方保持无感知（不区分数据是由外部插件加工推送，还是由用户/第三方监控系统直接推送），统一按标准告警接入契约接收数据（支持标准 REST/HTTP 接收直入 Kafka 及既有 Kafka 订阅模式，支持按来源鉴权与上报额外自定义扩展字段并配合单表字段定义），随后进入 Cleaner → Lifecycle 处理链路。

```json
{
  "expected_revision": 0,
  "allow_subscription_change": false,
  "spec": {
    "event_source_id": "src_demo_kafka",
    "related_tenant_id": "t-demo",
    "enabled": true,
    "cleaner": {
      "type": "standard",
      "runtime": {
        "worker_count": 4
      }
    },
    "fingerprint_mode": "fields",
    "fingerprint_field": "",
    "fingerprint_fields": ["source_alert_id", "dimensions.ip"],
    "severity_mapping": {
      "1": "critical",
      "2": "warning",
      "3": "info"
    },
    "default_severity": "warning",
    "enrich": {
      "cmdb_set_module_enabled": false,
      "processors": [
        { "type": "strategy", "reuse_on_active": false },
        { "type": "monitor-resource", "reuse_on_active": false },
        { "type": "display" },
        { "type": "metric" },
        { "type": "source" }
      ]
    },
    "active_alert_limits": {
      "enabled": false,
      "group_fields": ["labels.strategy_id"],
      "max_active_per_group": 5000
    },
    "storage": {
      "type": "kafka",
      "kafka": {
        "brokers": ["127.0.0.1:9092"],
        "topic": "linkd_demo_events",
        "consumer_group": "linkd_cleaner_demo",
        "security": {}
      }
    },
    "scheduling": {
      "cleaner": { "replicas": "all", "selector": {} },
      "lifecycle": { "replicas": "all", "selector": {} }
    },
    "hooks": []
  }
}
```

---

## 4. 全局动态配置（`dynamic_config`）

沿用现行实现（[dynamic-configuration.md](../dynamic-configuration.md)），用于在 `control_plane.dynamic_config.enabled: true` 时在线同步全局 `Severity` 等级表：

- **上游来源**：`kingeye_alarmlevel`（只读 MySQL `alarm_alarmlevel`）或 `kingeye_dynamicconfig`（Redis v1 协议）；
- **Worker 拉取格式（`GET /internal/settings/severity`）**：

```json
{
  "digest": "sha256:...",
  "default_severity": "warning",
  "levels": [
    { "name": "critical", "priority": 1 },
    { "name": "warning",  "priority": 2 },
    { "name": "info",     "priority": 3 }
  ]
}
```

---

## 5. 单表字段目录与发布态 `field_bindings`

### 5.1 KAC 单表字段目录模型（单表简化方案）

不再拆分 `alert_field` 与 `kac_alert_field_mapping` 三张表，统一收敛到**单张字段表（`kac_alert_field`）**：

| 字段名 | 类型 | 说明 |
| --- | --- | --- |
| `bk_tenant_id` | `varchar(64)` | 租户隔离键 |
| `bk_biz_id` | `bigint` | 业务/空间隔离键；**`0` 表示全局空间**，非 `0` 表示具体业务空间 |
| `field_name` | `varchar(128)` | 策略 As-Code 与上层检索统一使用的标准字段名（如 `name`、`object`、`custom_region`） |
| `display_name` | `varchar(128)` | 页面展示中文名 |
| `category` | `varchar(32)` | 分类：`basic` / `object` / `extra`（外部告警源上报与丰富方案新增字段自动注册至 `extra`） |
| `source_type` | `varchar(32)` | 来源：`built_in` / `plugin` / `enrich` |
| `value_type` | `varchar(32)` | 类型：`text` / `number` / `date` / `boolean` / `list` / `object` |
| `path` | `varchar(256)` | Linkd Event / Alert 物理路径，点分格式（如 `title`、`dimensions.ip`、`extra_data.region`） |
| `method` | `varchar(16)` | 解析方式：`path`（默认，按 `path` 直接读写）或 `builtin`（仅极少数强制读原值/派生计算字段，如 `item_id`） |
| `writable` | `boolean` | 是否允许在 `AlertEnrichPolicy` 中被覆写（租户、来源、指纹、生命周期与系统保留字段固定 `false`） |

**全局与业务重复字段规则（定稿）**：
1. 唯一索引：`(bk_tenant_id, bk_biz_id, field_name)`。
2. **内置字段约束**：`source_type = built_in` 的字段仅存于 `bk_biz_id = 0`，**禁止业务空间注册同名字段**。
3. **扩展字段合并**：查询某业务（如 `bk_biz_id = 2`）可用字段目录时，联合查询 `bk_biz_id IN (0, 2)`；若全局与业务存在同名扩展字段，**以业务级定义覆盖全局定义**。

### 5.2 发布至 Linkd 的 `field_bindings` 精简格式

策略 v2 发布时，KAC 仅抽取该策略引用的字段，按单表编译为扁平 `field_bindings[]` 并计算 `bindings_digest` 随 `Release` 冻结：

```json
{
  "field_bindings": [
    { "key": "name",          "path": "title",             "type": "text",   "method": "path" },
    { "key": "object",        "path": "object",            "type": "text",   "method": "path" },
    { "key": "model_inst_id", "path": "subject_id",        "type": "text",   "method": "path" },
    { "key": "custom_region", "path": "extra_data.region", "type": "text",   "method": "path" },
    { "key": "item_id",       "path": "",                  "type": "text",   "method": "builtin" }
  ],
  "bindings_digest": "sha256:..."
}
```

> **Linkd Event / Alert 覆盖落库与去中转约定（2.0 终态）**：Linkd 重构 `events` 与 `alerts`（Active/History）共用同一套可检索字段结构。丰富完成后直接将 `path` 对应的有效值覆盖写入本体可检字段，同时将本次被覆盖的原值写入 `raw_overrides`（ES `enabled: false`）、过程写入 `enrich_trace`（ES `enabled: false`）。后续 KAC 告警中心直接检索 Linkd `Event` 与 `Alert`，不再经过 KAC 原本的 `alarm_event` 作为中转。

---

## 6. 五类策略通用 As-Code 骨架与公共原语

所有策略共享同一声明式配置格式（YAML/JSON 等价，非必填字段默认省略）：

### 6.1 顶层 Envelope

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: <PolicyKind> # AlertEnrichPolicy | AlertSuppressionPolicy | AlertShieldPolicy | AlertConvergencePolicy | AlertHandlePolicy
metadata:
  id: string       # 必填, 1..80 字节, (bk_tenant_id, kind) 内唯一
  name: string     # 必填, 空间策略 1..50 字符; Enrich 规则名 1..30 字符
  enabled: boolean # 必填
  description: ""  # 可选
  labels: {}       # 可选, map<string, string>, 治理标签（非告警标签）
scope:
  space: "0"       # Suppression/Shield/Convergence/Handle 必填; "0" 表示全局空间, 其余为具体 space_code / 业务空间标识
  # source: "src"  # AlertEnrichPolicy 必填（单告警源 ID）
spec:
  timezone: "Asia/Shanghai" # 可选, IANA 时区, 默认 Asia/Shanghai
  timeBasis: string         # Suppression 固定 processed_at; Shield 固定 ingested_at
  priority: 100             # 仅 AlertHandlePolicy 必填, 1..999, 数值越小优先级越高
  rules:
    - id: string            # 必填, 策略内唯一稳定标识
      when:
        target: TargetSpec       # 可选（Enrich 禁用）
        alert: AlertExprAST      # 可选
        schedule: ScheduleSpec   # Enrich 禁用; 其余四类必填
      then: <TypedThen>
```

### 6.2 `when.target`（复用现行 `onemodel.TargetSelector`）

对应现行源码 [internal/onemodel/selection.go](../../../internal/onemodel/selection.go)：

```yaml
target:
  model: "cw-Host"        # 必填（当存在 target 块时）; 禁止无 model 单填 selectors
  selectors:              # 可选; 省略表示该 model 全部实例; 非空时 1..64 项取并集
    - type: instances
      instances:
        - { model_id: "cw-Host", model_inst_id: "1001", entity_uid: "cw-Host|1001" }
    - type: topo_node
      provider: cmdb_mainline
      bk_biz_id: 2
      topology_node_id: "set|12"
    - type: dynamic_group
      provider: kingeye
      dynamic_group_id: "dg-001"
```

### 6.3 `when.alert`（三值安全逻辑树 AST）

- 组合节点：`all: [Expr]`（AND）、`any: [Expr]`（OR）、`not: Expr`（NOT）。
- 叶子节点：`{ field: "<field_name>", op: "<op>", value | values | valueRef | valueTemplate }`（四类值载体互斥）。
- **统一 7 操作符（严格三值逻辑 `true / false / unknown`，缺失或异常为 `unknown`，经 `not/neq/not_in/not_contains` 不可翻转为 `true`）**：

| `op` | 值字段 | 语义 |
| --- | --- | --- |
| `eq` / `neq` | `value`（标量） | 精确相等/不等；严格区分缺失、`null`、`""`、`0`、`false` |
| `in` / `not_in` | `values`（非空数组） | 集合包含/不包含 |
| `contains` / `not_contains` | `value`（string） | 子串包含/不包含 |
| `regex` | `value`（string） | **Go RE2** 正则匹配（静态校验编译合法性，运行时带超时保护） |

- **全链路统一模板语法（Go 化去 Jinja 约束）**：
  - 所有字符串变量替换统一使用纯大括号语法 **`{{field}}`** 或双告警收敛场景的 **`{{primary.field}}`**；
  - **严禁**任何 Jinja / Go `text/template` 脚本语句（`{% ... %}`、管道函数、条件循环）；
  - 当收敛子条件需要保留原标量/列表类型进行比较时，使用 **`valueRef: "$primary.<field>"`**。

### 6.4 `when.schedule`（时间窗与共享日历）

```yaml
schedule:
  windows:                # 必填非空数组, 多窗口取并集, 两端包含; 周期窗口禁止跨午夜（startTime < endTime）
    - { type: once,    startAt: "2026-12-08T20:00:00+08:00", endAt: "2026-12-09T02:00:00+08:00" }
    - { type: daily,   startTime: "00:00:00", endTime: "06:00:00" }
    - { type: weekly,  daysOfWeek: [1, 2, 3, 4, 5], startTime: "09:00:00", endTime: "18:00:00" } # ISO-8601: 1=周一..7=周日
    - { type: monthly, daysOfMonth: [1, 15, 31], startTime: "00:00:00", endTime: "04:00:00" }     # 当月无该日则跳过
  calendar:               # 可选（Handle 启用, 其余预留）; 日历不可达返回 unknown, 绝不在 exclude 下误放行
    ref: "cal-holiday"
    mode: exclude         # include（与 windows 交集）| exclude（从 windows 排除）
```

---

## 7. 五类业务策略精确 Schema 与完整样例

### 7.1 `AlertEnrichPolicy`（告警丰富，Raw Alert 域）

- `scope.source` 必填单选（同告警源至多 1 份策略）；`when` 仅允许 `alert`（禁 `target`/`schedule`）。
- 执行顺序：固定先 `stage: cmdb` 组（**仅当定位到唯一实例时原子提交身份与属性**），后 `stage: normal` 组，组内按顺序叠加；同 step 内禁多目标重叠写；`overwrite: false` 仅对缺失/`null`/`""` 生效，不覆写合法 `0` 或 `false`。

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertEnrichPolicy
metadata:
  id: enrich-demo-src
  name: 示例来源丰富策略
  enabled: true
scope:
  source: src_demo_kafka
spec:
  rules:
    - id: r-cmdb-host
      name: 主机实例定位与属性补全
      stage: cmdb
      enabled: true
      when:
        alert:
          all:
            - { field: object, op: contains, value: "192.0.2." }
      then:
        mode: lookup_cmdb
        model: cw-Host
        instanceMatch:
          all:
            - { alertField: object, op: eq, modelAttr: bk_host_innerip }
        mappings:
          - { targetField: object,        modelAttr: bk_host_innerip, overwrite: true }
          - { targetField: custom_region, modelAttr: bk_region,       overwrite: false }

    - id: r-normal-fields
      name: 字段标准化与提取
      stage: normal
      enabled: true
      when:
        alert:
          all:
            - { field: name, op: contains, value: "MySQL" }
      then:
        mode: transform
        steps:
          - id: s-set
            type: set
            targetField: custom_component
            value: "mysql-{{custom_region}}" # 支持纯大括号 {{field}} 变量替换
            overwrite: true
          - id: s-extract
            type: extract
            sourceField: content
            pattern: "port=([0-9]+)"         # Go RE2
            group: 1
            targetField: custom_port
            overwrite: true
          - id: s-replace
            type: replace
            sourceField: name
            pattern: "^\\[TEST\\]\\s*"       # Go RE2
            replacement: ""
            targetField: name
            overwrite: true
```

### 7.2 `AlertSuppressionPolicy`（告警抑制，Raw Alert 域）

- 仅作用于无活动 `Alert` 的新触发原始告警；按 `updated_at DESC` 命中首条策略/规则后**独占结束**（无论 `suppressed` 或 `allow` 均不再遍历后续策略）。
- `when.target` 与 `when.alert` 至少填一项；`when.schedule.windows` 必填。

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertSuppressionPolicy
metadata:
  id: suppress-cpu-jitter
  name: CPU 抖动防抖抑制
  enabled: true
scope:
  space: "2"
spec:
  timezone: Asia/Shanghai
  timeBasis: processed_at
  rules:
    - id: r-debounce
      when:
        target:
          model: cw-Host
        alert:
          all:
            - { field: name, op: contains, value: "CPU" }
        schedule:
          windows:
            - { type: daily, startTime: "00:00:00", endTime: "23:59:59" }
      then:
        decision: debounce
        debounce:
          window: { value: 5, unit: minute } # unit: second | minute | hour; 总时长 <= 30 天
          threshold: 3                       # 1..10000
```

### 7.3 `AlertShieldPolicy`（时间屏蔽，Alert 域）

- 仅保留时间窗口屏蔽；基于 `AlertView` 与 `ingested_at` 判定，按 `updated_at DESC` 首条命中生效。
- 命中进入`屏蔽中`；自身恢复/关闭进入`被屏蔽`终态；**屏蔽失效且仍未恢复时自动重新打开并续走收敛 → 处理**。

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertShieldPolicy
metadata:
  id: shield-night-maint
  name: 夜间变更维护屏蔽
  enabled: true
scope:
  space: "2"
spec:
  timezone: Asia/Shanghai
  timeBasis: ingested_at
  rules:
    - id: r-maint
      when:
        target:
          model: cw-Host
        alert:
          all:
            - { field: severity, op: in, values: ["warning", "info"] }
        schedule:
          windows:
            - { type: daily, startTime: "01:00:00", endTime: "05:00:00" }
      then:
        decision: shield
        reason: "例行维护窗口屏蔽"          # 必填, 1..500 字符
        addTags: ["tag-maint", "tag-night"] # 可选, 去重追加
```

### 7.4 `AlertConvergencePolicy`（告警收敛，Alert 域）

- 一份策略仅选一种 `scheme.type`；按 `updated_at DESC` → 方案序（`custom_dependency → cmdb_dependency → aggregate`）→ `metadata.id ASC` 尝试，**成功绑定真实有效主告警后停止**。
- 均使用单窗口 `window`（`1..1440` 分钟）；依赖方案允许省略外层 `when.target/alert`，`aggregate` 要求外层至少填一项。
- 绑定成功进入`收敛中`，自身或主告警恢复/关闭后子告警统一转为`被收敛`终态；主告警不受子告警全恢复影响。

```yaml
# 1) custom_dependency（自定义规则依赖）
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy
metadata:
  id: conv-host-agent
  name: 宿主机宕机收敛 Agent 失联
  enabled: true
scope:
  space: "2"
spec:
  rules:
    - id: r-custom-dep
      when:
        schedule:
          windows:
            - { type: daily, startTime: "00:00:00", endTime: "23:59:59" }
      then:
        decision: converge
        scheme:
          type: custom_dependency
          window: { value: 5, unit: minute }
          primary:
            alert:
              all:
                - { field: name, op: contains, value: "主机不可达" }
          child:
            alert:
              all:
                - { field: name, op: contains, value: "Agent 心跳丢失" }
                - { field: model_inst_id, op: eq, valueRef: "$primary.model_inst_id" }
                - { field: content, op: contains, valueTemplate: "宿主 {{primary.object}} 不可达" }
```

```yaml
# 2) cmdb_dependency（CMDB 有向多分支依赖）
then:
  decision: converge
  scheme:
    type: cmdb_dependency
    window: { value: 5, unit: minute }
    primary:
      model: cw-Switch
      alert:
        all:
          - { field: name, op: contains, value: "交换机端口中断" }
    targets: # 非空数组, 多分支取 OR, relation.asstId 为 OneModel 有向规范关系 ID
      - model: cw-Host
        relation:
          asstId: "switch_connect_host"
        alert:
          all:
            - { field: name, op: contains, value: "主机不可达" }
```

```yaml
# 3) aggregate（Alert 域关联聚合，首个真实有效 Alert 为主）
then:
  decision: converge
  scheme:
    type: aggregate
    window: { value: 5, unit: minute }
    groupBy: ["model_inst_id", "source_name"] # 非空去重; 任一分组字段缺失/空值跳过不兜底
```

### 7.5 `AlertHandlePolicy`（告警处理，Alert 域）

- `spec.priority` 必填（`1..999`，数值越小优先级越高）；同优先级按 `auto_close > auto_heal > create_ticket > dispatch` → `updated_at DESC` → `metadata.id ASC` 仲裁。
- 本期由 **Linkd 独立 `handle` 进程负责完整处置编排**（仲裁冻结、内置分派/关闭/审批、状态机推进、升级与提醒）；其中涉及原 Python Runtime 的外部原子动作执行（建/查工单、启/查自愈、辅助分析）通过 `handle.action_executor`（本期 `provider: kac`）交由 KAC 负责执行，后续平滑切换至独立原子执行服务；`preSteps` 预留为辅助分析扩展位。

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy
metadata:
  id: handle-core-dispatch
  name: 核心业务致命告警分派
  enabled: true
scope:
  space: "2"
spec:
  timezone: Asia/Shanghai
  priority: 10
  rules:
    - id: r-dispatch
      when:
        target:
          model: cw-Host
        alert:
          all:
            - { field: severity, op: eq, value: "critical" }
        schedule:
          windows:
            - { type: daily, startTime: "00:00:00", endTime: "23:59:59" }
          calendar:
            ref: "cal-workday"
            mode: include
      then:
        action: dispatch # auto_close | dispatch | create_ticket | auto_heal
        # preSteps: []   # 可选预留：后续辅助分析步骤
        assignees:
          dutyGroups: ["duty-sre-oncall"]
          users: []
          groups: []
          departments: []
        remark: "请优先排查对象 {{object}}"
        notify:
          delaySeconds: 0
          methods: ["wecom", "mail"]
          robots:
            - { channel: qy_weixin_robot, robotId: "robot-ops", atType: at_dispatch }
          notResponseRemindMinutes: 15
          notCloseRemindMinutes: 60
          upgrade:
            afterMinutes: 30
            assignees:
              groups: ["group-ops-lead"]
```

其他三种 `then.action` 精确结构：

```yaml
# auto_close
then:
  action: auto_close
  reason: "低优已知告警自动关闭"
  notify:
    scenes: ["auto_resolve"]
    methods: ["mail"]

# create_ticket
then:
  action: create_ticket
  ticketSystemId: "itsm-prod"
  ticketFlowId: "flow-incident-01"
  closeAlertOnFinish: true
  params:
    summary: "[{{severity}}] {{name}} - {{object}}"
  notify:
    scenes: ["work_order_finish", "work_order_failure"]
    methods: ["wecom"]

# auto_heal
then:
  action: auto_heal
  healFlowId: "heal-restart-service"
  needApproval: true
  approvers:
    dutyGroups: ["duty-sre-oncall"]
    users: []
    groups: []
    departments: []
  retryTimes: 1
  closeAlertOnFinish: true
  params:
    target_ip: "{{object}}"
  notify:
    scenes: ["self_heal_finish", "self_heal_failure"]
    methods: ["wecom"]
```

---

## 8. Linkd 控制面 v2 发布、校验与预览协议

| 端点 | 方法 | 用途与核心字段 |
| --- | --- | --- |
| `/api/v2/policies/{kind}/{id}` | `PUT` | CAS 发布新不可变 `Release`（请求带 `schema_version: 2`, `bk_tenant_id`, `expected_version`, `operation_id`, `origin`, `spec: { policy, updated_at, field_bindings, bindings_digest }`） |
| `/api/v2/policies/{kind}/{id}` | `GET` | 读取 Record（`revision`、`published`、`pending`） |
| `/api/v2/policies/{kind}/{id}` | `DELETE` | 仅带 `expected_version` / `operation_id`（不带 `spec`），生成 `deleted: true` tombstone Release |
| `/api/v2/policies/{kind}/{id}/releases/{version}` | `GET` | 读取不可变冻结 Release 快照 |
| `/api/v2/policies?bk_tenant_id=&kind=&after=&limit=` | `GET` | 游标分页对账 |
| `/api/v2/policies/validate` | `POST` | 只读静态校验与编译（校验 AST、RE2 正则、纯大括号模板、目标选择器与 `field_bindings`，不落盘） |
| `/api/v2/policies/preview` | `POST` | 统一 Dry-Run 试算：`mode = range`（查历史 ES `events`/`alerts`，忽略启停与时段）\| `simulate`（完整状态重放）\| `enrich_debug`（逐步补丁 diff） |

---

## 9. 全链路通用约束与长度边界

| 约束项 | 冻结规范 |
| --- | --- |
| `bk_tenant_id` | `1..64` 字节 |
| `metadata.id`（`policy_id`） | `1..80` 字节，`(bk_tenant_id, kind)` 内唯一 |
| `event_source_id` | `1..32` 字节，`^[a-zA-Z0-9_-]+$`，全局唯一 |
| `scope.space` 全局空间值 | 统一为 `"0"`（与字段单表 `bk_biz_id = 0` 对齐） |
| 正则引擎 | 统一使用 **Go RE2**（编译时校验合法性，执行时带超时限制） |
| 模板引擎 | 统一为纯大括号变量替换 `{{field}}` / `{{primary.field}}`，**禁止脚本逻辑与函数调用** |
| 兼容升级边界 | 处理侧 ES 索引与存量结果数据不动；五类策略新表需提供 5.3 → 5.4 配置映射迁移 |
