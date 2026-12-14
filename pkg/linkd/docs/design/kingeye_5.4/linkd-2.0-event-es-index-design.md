---
title: Linkd 2.0 Event 与 Alert ES 索引结构及丰富覆盖/原值留存模型（定稿基线）
module: linkd
status: draft-frozen-for-implementation
updated: 2026-12-09
supersedes: alert_fields/es-index-design.md
---

# Linkd 2.0 Event 与 Alert ES 索引结构及丰富覆盖/原值留存模型（定稿基线）

本文档落实 2026-12-01 与 2026-12-08 架构收口共识，与 [Linkd 2.0 全量配置格式规范](linkd-2.0-config-specification.md) 配套，**取代**旧版 [alert_fields/es-index-design.md](alert_fields/es-index-design.md) 中的“四类索引 / 新增 KAC `RawAlarmEvent` + 经由 `alarm_event` 中转”方案。

> **核心架构决策（2.0 去中转终态）**：
> 1. **彻底去 KAC `alarm_event` 中转层**：不新建 KAC `RawAlarmEvent`，2.0 新链路也**不再经过 KAC 原本的 `alarm_event` 索引作为写入与查询中转**；KAC 告警中心后续直接检索 Linkd 的 **`Event`** 与 **`Alert`（Active + History）** 索引（旧 `alarm_event` 仅作 5.3 历史只读与过渡期兼容）。
> 2. **`Event` 与 `Alert` 统一面向检索设计（Schema v4）**：两者共享同一套公共可检索字段（`title / content / object / model_* / strategy_* / item* / metric_id / bk_biz_id / dimensions / labels / extra_data(flattened)` 等），`Alert` 在此基础上额外承载生命周期状态、屏蔽/收敛关系与处置展示字段。
> 3. **丰富后直接覆盖本体 + 留存原值与过程**：在 Event 阶段完成丰富后，直接用丰富后的有效值覆盖本体可检索字段，并在同文档以 `enabled: false` 记录 **丰富前被覆盖的字段值（`raw_overrides`）** 与 **丰富过程记录（`enrich_trace`）**；创建/更新 `Alert` 时同步继承有效字段与对应快照，使 `Event` 和 `Alert` 均可直接检索丰富后的字段，同时支持完整溯源与无损还原。
> 4. **告警源完全外部化与统一接收端输入**：告警源插件管理、插件运行时与主动采集调度能力已从 Linkd 完全外部化，Linkd 仅作为统一标准告警接收端接入标准告警（无感知上游是外部插件推送还是用户/第三方监控系统直接推送）；接收端支持携带额外自定义扩展字段并写入 `extra_data`（`flattened`），与单表字段定义协同，零 mapping 变更即可支持写入与检索。

---

## 目录

1. [Linkd 2.0 统一 ES 索引全景（去 KAC `alarm_event` 中转）](#1-linkd-20-统一-es-索引全景去-kac-alarm_event-中转)
2. [Event 与 Alert 共用的三区结构与原值留存模型](#2-event-与-alert-共用的三区结构与原值留存模型)
3. [Linkd `Event` & `Alert` ES Schema v4 完整 Mapping 与 Settings](#3-linkd-event--alert-es-schema-v4-完整-mapping-与-settings)
4. [单表扩展字段（`extra_data`）检索与多租户隔离](#4-单表扩展字段extra_data检索与多租户隔离)
5. [多级别 Event 与本体顶层展示字段口径](#5-多级别-event-与本体顶层展示字段口径)
6. [写入合并、CAS 并发、重投幂等与 Dry-Run 还原](#6-写入合并cas-并发重投幂等与-dry-run-还原)
7. [典型检索、排序、关联查询与关联归档](#7-典型检索排序关联查询与关联归档)
8. [Schema 升版（v3 → v4）与性能预算](#8-schema-升版v3--v4与性能预算)

---

## 1. Linkd 2.0 统一 ES 索引全景（去 KAC `alarm_event` 中转）

| 逻辑索引 | 物理形态与 Alias | 所有者与职责 | 2.0 变化 |
| --- | --- | --- | --- |
| **1. Linkd `Event`** | 按不可变 `received_at` 分桶 `<prefix>-events-YYYYMMDD`，读 Alias `<prefix>-events` | **原始告警唯一权威存储 + 直接检索索引**；承接 KAC 原始告警列表/详情/搜索/关联归档 | **Schema v3 → v4 重构**：顶层字段面向检索对齐；丰富覆盖本体；同文档留存 `raw_overrides` + `enrich_trace`；`extra_data` 升级为 `flattened` |
| **2. Linkd `Alert`** | 热索引 `<prefix>-alerts-active` + 历史分桶 `<prefix>-alert-history-YYYYMMDD`，联合读 Alias `<prefix>-alerts` | **告警唯一权威存储 + 直接检索索引**；承接 KAC 告警中心列表/详情/统计/屏蔽/收敛/处置查询 | **Schema v3 → v4 重构**：复用与 `Event` 完全一致的可检索公共字段与原值/过程留存；补齐屏蔽终态（`被屏蔽`）、收敛主子（`收敛中/被收敛`）与处置状态检索字段（`disposal.*`） |
| **3. Linkd `AlertLog`** | 按创建锚点分桶 `<prefix>-alert-logs-YYYYMMDD`，读 Alias `<prefix>-alert-logs` | 不可变生命周期与处置审计流水 | 沿用现有结构，统一承接 Lifecycle 与 Handle 流水 |
| *(退役过渡)* KAC `alarm_event` | 原 KAC ES 集群 `alarm_event-*` | **不再作为 2.0 写入中转层**；仅作 5.3 历史数据只读与租户切流过渡，切流完成后停写 | 彻底消除跨集群双写、Painless 局部拼装与索引刷新延迟 |

### 写入开销对比（单条新触发 Event 生成/更新 Alert 到终态）

| 方案 | ES 写入路径 | 写入次数 |
| --- | --- | --- |
| 旧方案（经 KAC `alarm_event` + 新增 `RawAlarmEvent` 中转） | Event 创建/丰富/裁决（3 次）+ Alert 写入（1 次）+ KAC `RawAlarmEvent` 写/更（2 次）+ KAC `alarm_event` 投影 + `_refresh`（1 次） | **7 次**（跨 2 套 ES 集群） |
| **2.0 去中转方案（直查 Linkd `Event` / `Alert`）** | Cleaner 创建 Event（1 次）+ Lifecycle 合并更新 Event（1 次）+ Lifecycle 写入 Alert（1 次） | **3 次**（单 ES 集群，无中转投影延迟） |

---

## 2. Event 与 Alert 共用的三区结构与原值留存模型

为兼顾「直接检索丰富后有效值」与「重投幂等、审计溯源、历史 Dry-Run 回放」，同一份 `Event` 文档划分为 **三个正交区域**：

### 2.1 不可变系统锚点区（Enrich 永不可覆写）

由 Cleaner / EventFactory 在创建时固化，后续任何丰富规则禁止修改：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `bk_tenant_id` | `keyword` | 租户 ID |
| `event_id` | `keyword` | 稳定事件 ID（文档 `_id` 由 `(bk_tenant_id, event_id)` 摘要生成） |
| `event_source_id` / `event_source_version` | `keyword` / `long` | 来源 ID 与不可变 Release 版本 |
| `fingerprint` | `keyword` | 指纹（Cleaner 确定，丰富不可改写指纹） |
| `occurred_at` / `produced_at` / `received_at` / `create_at` | `date_nanos` | 稳定时间锚点（`received_at` 为物理时间桶路由锚点） |
| `source_event_id` / `source_alert_id` | `keyword` | 上游原始事件/告警 ID |
| `source_fact_digest` | `keyword` | **2.0 新增**：Cleaner 创建时对规范化原始来源事实计算的不可变 SHA-256 摘要，专供重投幂等一致性核验（免疫丰富覆写） |
| `source_raw_data` | `object (enabled: false)` | 上游原始报文 |

### 2.2 可检索本体区（对齐 Alert 与检索，Enrich 直接覆盖）

丰富完成后直接以最新有效值覆盖对应字段，所有上层检索、列表排序与策略匹配直接消费本区：

- **展示与全文模糊检索字段**（`text` + `split_by_whitespace_analyzer` + `.keyword`）：
  `title`、`content`、`object`、`model_name`、`strategy_name`、`item`、`metric_id`、`dimension_info`
- **精确筛选与归属字段**（`keyword` / `long`）：
  `severity`、`action`、`source_name`、`bk_biz_id`（`long`，全局/未归属为 `0`）、`subject_system`、`subject_type`、`subject_id`、`subject_name`（`text+.keyword`）、`model_id`、`model_inst_id`、`strategy_id`、`item_id`（注：`item_id` 强制保留原始监控项/策略标识，不被丰富改写 `strategy_id` 覆盖）、`related_alert_ids`（多值 `keyword`）
- **结构化键值检索字段**（`flattened`，`ignore_above: 8191`）：
  `dimensions`、`labels`、`extra_data`
- **多级别判定与处理状态**：
  `evaluations`（`nested`）、`processing.{state, outcome, reason_code, processed_at}`

### 2.3 原值留存与丰富过程区（`enabled: false`，仅存储不建索引）

为避免倒排索引膨胀与双份存储，以下结构全部关闭索引（仅存于 `_source` 供详情展示、溯源与无损还原）：

#### ① `raw_overrides`（差分原值记录，100% 无损可逆）

仅记录在本次 Enrich 中**实际被修改或新增**的字段路径，通过显式 `existed` 区分「原本不存在」与「原本存在且值为 `null` / `""`」：

```json
{
  "raw_overrides": [
    {
      "path": "title",
      "existed": true,
      "value": "[TEST] MySQL 主库连接异常"
    },
    {
      "path": "extra_data.region",
      "existed": true,
      "value": "华南"
    },
    {
      "path": "extra_data.custom_component",
      "existed": false
    }
  ]
}
```

- **无损还原算法 `RestoreOriginal(event)`**：
  遍历 `raw_overrides`：
  - 若 `existed == true`：将本体对应 `path` 还原为 `value`；
  - 若 `existed == false`：从本体删除对应 `path`。
- **关键收益**：
  - 未被丰富改动的字段**零冗余存储**；
  - 历史原始告警的 `enrich_debug` / `simulate` Dry-Run 试算调用 `RestoreOriginal(event)` 即可拿到与丰富前字节级等价的原始输入重跑新规则；
  - 详情页可精确对比任意被丰富字段的「原值 → 丰富后值」。

#### ② `enrich_trace`（丰富过程与诊断记录）

保留完整丰富过程及规则版本溯源，供详情页展示和问题排障：

```json
{
  "enrich_status": "succeeded",
  "enriched_at": "2026-12-08T10:00:01.123456Z",
  "enrich_config_digest": "sha256:...",
  "enrich_policy_id": "enrich-demo-src",
  "enrich_policy_version": 3,
  "enrich_source_version": 5,
  "enrich_trace": {
    "reused_from_alert_id": "",
    "primary_severity": "critical",
    "processors": [
      {
        "name": "monitor-resource",
        "status": "succeeded",
        "changed_paths": ["model_id", "model_inst_id", "bk_biz_id"]
      }
    ],
    "rules": [
      {
        "rule_id": "r-cmdb-host",
        "stage": "cmdb",
        "status": "succeeded",
        "changed_paths": ["object", "extra_data.region"]
      },
      {
        "rule_id": "r-normal-fields",
        "stage": "normal",
        "status": "succeeded",
        "steps": [
          {
            "step_id": "s-replace",
            "type": "replace",
            "status": "succeeded",
            "target_path": "title",
            "before": "[TEST] MySQL 主库连接异常",
            "after": "MySQL 主库连接异常"
          }
        ]
      }
    ],
    "evaluation_overrides": {}
  }
}
```

*(注：`evaluation_overrides` 仅在多级别 Event 不同等级丰富结果存在差异时，按非主等级记录少量差分补丁，供 Lifecycle 逐等级精确求值；单等级或各等级丰富一致时为空对象。)*

---

## 3. Linkd `Event` & `Alert` ES Schema v4 完整 Mapping 与 Settings

沿用现有 composable index template（[template.go](../../../internal/store/elasticsearch/template.go)），`schema_version` 递增至 **`4`**，保留 `dynamic: "strict"` 防止脏字段动态污染 mapping，引入 KAC 同款 `split_by_whitespace_analyzer` 支持中英文模糊检索与组合表达式短语匹配。

### 3.1 `Event` 索引 Template（`<prefix>-events-*`）

```json
{
  "index_patterns": ["linkd-events-*"],
  "priority": 200,
  "version": 4,
  "_meta": {
    "managed_by": "linkd",
    "entity": "event",
    "schema_version": 4,
    "bucket_days": 7
  },
  "template": {
    "settings": {
      "index.refresh_interval": "5s",
      "index.translog.durability": "request",
      "index.mapping.total_fields.limit": 1000,
      "analysis": {
        "char_filter": {
          "split_by_whitespace_analyzer": {
            "type": "pattern_replace",
            "pattern": "(.+?)",
            "replacement": "$1 "
          }
        },
        "analyzer": {
          "split_by_whitespace_analyzer": {
            "type": "custom",
            "char_filter": ["split_by_whitespace_analyzer"],
            "tokenizer": "whitespace",
            "filter": ["lowercase"]
          }
        }
      }
    },
    "mappings": {
      "dynamic": "strict",
      "_meta": {
        "managed_by": "linkd",
        "entity": "event",
        "schema_version": 4,
        "bucket_days": 7
      },
      "properties": {
        "bk_tenant_id":          { "type": "keyword" },
        "bk_biz_id":             { "type": "long" },
        "event_id":              { "type": "keyword" },
        "event_source_id":       { "type": "keyword" },
        "event_source_version":  { "type": "long" },
        "source_name":           { "type": "keyword" },
        "fingerprint":           { "type": "keyword" },
        "related_alert_ids":     { "type": "keyword" },
        "source_event_id":       { "type": "keyword" },
        "source_alert_id":       { "type": "keyword" },
        "source_fact_digest":    { "type": "keyword" },

        "severity":              { "type": "keyword" },
        "action":                { "type": "keyword" },

        "title":                 { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },
        "content":               { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },
        "object":                { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },

        "subject_system":        { "type": "keyword" },
        "subject_type":          { "type": "keyword" },
        "subject_id":            { "type": "keyword" },
        "subject_name":          { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },

        "model_id":              { "type": "keyword" },
        "model_inst_id":         { "type": "keyword" },
        "model_name":            { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },

        "strategy_id":           { "type": "keyword" },
        "strategy_name":         { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },
        "item_id":               { "type": "keyword" },
        "item":                  { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },
        "metric_id":             { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },

        "dimensions":            { "type": "flattened", "ignore_above": 8191 },
        "dimension_info":        { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },
        "labels":                { "type": "flattened", "ignore_above": 8191 },
        "extra_data":            { "type": "flattened", "ignore_above": 8191 },

        "evaluations": {
          "type": "nested",
          "dynamic": "strict",
          "properties": {
            "severity":          { "type": "keyword" },
            "action":            { "type": "keyword" },
            "action_reason":     { "type": "keyword", "index": false, "doc_values": false }
          }
        },

        "occurred_at":           { "type": "date_nanos" },
        "produced_at":           { "type": "date_nanos" },
        "received_at":           { "type": "date_nanos" },
        "create_at":             { "type": "date_nanos" },

        "enrich_status":         { "type": "keyword" },
        "enriched_at":           { "type": "date_nanos" },
        "enrich_config_digest":  { "type": "keyword" },
        "enrich_policy_id":      { "type": "keyword" },
        "enrich_policy_version": { "type": "long" },
        "enrich_source_version": { "type": "long" },

        "raw_overrides":         { "type": "object", "enabled": false },
        "enrich_trace":          { "type": "object", "enabled": false },
        "values":                { "type": "object", "enabled": false },
        "source_raw_data":       { "type": "object", "enabled": false },

        "processing": {
          "type": "object",
          "dynamic": "strict",
          "properties": {
            "state":              { "type": "keyword" },
            "outcome":            { "type": "keyword" },
            "reason_code":        { "type": "keyword" },
            "processed_at":       { "type": "date_nanos" },
            "policy_decision":    { "type": "object", "enabled": false },
            "active_alert_limit": { "type": "object", "enabled": false },
            "evaluations":        { "type": "object", "enabled": false }
          }
        }
      }
    }
  }
}
```

> **相对 Schema v3 的显式清理项**：
> - 移除 `merge_origin`（旧 `alarm_merge` 合成父告警已下线）；
> - 移除原 `enrich` 顶层不透明对象，拆分为结构更清晰的 `raw_overrides`（差分原值）+ `enrich_trace`（过程与诊断）。

### 3.2 `Alert` 索引增量字段（`<prefix>-alerts-active-*` & `<prefix>-alert-history-*`）

`Alert`（Active 与 History 同构）**完整复用 3.1 中全部可检索公共字段**（`bk_tenant_id`、`bk_biz_id`、`event_source_id`、`source_name`、`fingerprint`、`severity`、`title`、`content`、`object`、`subject_*`、`model_*`、`strategy_*`、`item*`、`metric_id`、`dimensions`、`dimension_info`、`labels`、`extra_data`）以及 **`raw_overrides` / `enrich_trace`**（继承 opening Event，随后续同级 Event 按规则更新可变展示字段时同步刷新），并补充以下 Alert 专属可检索字段供 KAC 告警中心直查（无需经过 `alarm_event` 中转）：

```json
{
  "alert_id":              { "type": "keyword" },
  "revision":              { "type": "long" },
  "status":                { "type": "keyword" },
  "response_state":        { "type": "keyword" },
  "trigger_event_id":      { "type": "keyword" },
  "latest_event_id":       { "type": "keyword" },
  "begin_at":              { "type": "date_nanos" },
  "last_occurred_at":      { "type": "date_nanos" },
  "ingested_at":           { "type": "date_nanos" },
  "create_at":             { "type": "date_nanos" },
  "update_at":             { "type": "date_nanos" },
  "end_at":                { "type": "date_nanos" },
  "end_type":              { "type": "keyword" },
  "end_reason":            { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },
  "policy_tags":           { "type": "keyword" },

  "shield": {
    "type": "object",
    "dynamic": "strict",
    "properties": {
      "state":             { "type": "keyword" },
      "active":            { "type": "boolean" },
      "next_check_at":     { "type": "date_nanos" },
      "policy_id":         { "type": "keyword" },
      "reason":            { "type": "text", "analyzer": "split_by_whitespace_analyzer", "norms": false, "fields": { "keyword": { "type": "keyword", "ignore_above": 8191 } } },
      "bindings":          { "type": "object", "enabled": false }
    }
  },

  "convergence": {
    "type": "object",
    "dynamic": "strict",
    "properties": {
      "state":             { "type": "keyword" },
      "role":              { "type": "keyword" },
      "primary_alert_id":  { "type": "keyword" },
      "policy_id":         { "type": "keyword" },
      "scheme":            { "type": "keyword" },
      "child_count":       { "type": "integer" },
      "detail":            { "type": "object", "enabled": false }
    }
  },

  "disposal": {
    "type": "object",
    "dynamic": "strict",
    "properties": {
      "status":            { "type": "keyword" },
      "action":            { "type": "keyword" },
      "policy_id":         { "type": "keyword" },
      "assignees":         { "type": "keyword" },
      "responder":         { "type": "keyword" },
      "ticket_id":         { "type": "keyword" },
      "heal_task_id":      { "type": "keyword" },
      "notify_status":     { "type": "keyword" },
      "updated_at":        { "type": "date_nanos" },
      "summary":           { "type": "object", "enabled": false }
    }
  }
}
```

- **三维正交状态直查**：
  - 异常状态：`status`（`active` / `recovered` / `closed`）；
  - 响应分类：`response_state`（`active` / `masking` / `masked` / `converging` / `suppressed`），与 `shield.state` / `convergence.state` 一致；
  - 处置状态：`disposal.status`（`unassigned` / `waiting` / `manual` / `approval` / `healing` / `heal_failed` / `ticket` / `auto_closed` / `manual_closed` / `ticket_closed` / `heal_closed`），由 `linkd run handle` 按字段所有权写回 `Alert.disposal`，与 Lifecycle 互不覆盖。

---

## 4. 单表扩展字段（`extra_data`）检索与多租户隔离

采用 `extra_data: { type: "flattened", ignore_above: 8191 }` 配合单表字段目录（`kac_alert_field`），一次解决三大工程难题：

1. **零 Mapping 变更成本**：告警源接入声明、外部上报或丰富方案保存时，新增扩展字段自动登记至单表 `path = "extra_data.<field_name>"`；ES 物理索引与模板**无需热改 mapping** 即可立即支持写入与检索。
2. **彻底免疫跨租户同名异类型冲突**：不同租户（或不同业务）将同名扩展字段分别写为字符串、数字或布尔时，`flattened` 统一按 keyword 索引子键值并在 `_source` 保留原始 JSON 标量类型，绝不会触发 ES mapping type conflict。
3. **零字段数爆炸风险**：无论扩展字段数量如何增长，`extra_data` 始终只占用极少的 Lucene 字段槽位，严格受 `total_fields.limit: 1000` 保护。

### 覆盖前后检索口径验证（以 `extra_data.region` 为例）

| 来源原始上报 | Enrich 覆盖后 | Event 本体 `extra_data.region` | `raw_overrides` 记录 | 按「华东」检索 | 按「华南」检索 |
| --- | --- | --- | --- | --- | --- |
| `华南` | 无 | `华南` | 无此项 | 查不到 | **命中** |
| 无 | `华东` | `华东` | `{path:"extra_data.region", existed:false}` | **命中** | 查不到 |
| `华南` | `华东` | `华东` | `{path:"extra_data.region", existed:true, value:"华南"}` | **命中** | 查不到（详情可看到原值“华南”） |

> **查询能力边界**：`flattened` 支持 `term`、`terms`、`prefix`、`wildcard`、`regexp`、`exists` 及聚合统计；若后续个别数值/日期扩展字段明确需要 `range` 范围查询，可在不改动 `extra_data` 的前提下，通过单表类型标记按需增加受控强类型槽位。

---

## 5. 多级别 Event 与本体顶层展示字段口径

现行 `alarmd` 等来源允许单条 `Event` 在 `evaluations[]` 中携带多个等级的判定（如 `critical: resolved` + `warning: triggered`），但原始告警列表页面一条 Event 仅展示一行。

2.0 确定性主展示判定选择规则（写入顶层 `severity` / `action`，并以其丰富有效值覆盖本体顶层字段）：
1. **单等级来源**（绝大多数场景）：直接取唯一的 `evaluations[0]`；
2. **多等级来源**：
   - 若来源显式指定了主等级（如后续协议补传），优先取显式主等级；
   - 否则在 Lifecycle 裁决阶段：优先取**本次产生有效 Alert 变更的等级**（新建/升级/同级更新/匹配的恢复或关闭）；
   - 若均被抑制/孤儿或尚未裁决（Cleaner 初写）：按全局 `Severity` 优先级，优先取最高严重度的 `triggered`；无 `triggered` 时取最高严重度的 `resolved` / `closed`。
3. **非主等级丰富差异**：若同一 Event 的多个等级在丰富阶段产出了不同字段值，除主等级写入本体外，其余等级仅将与主等级不同的字段以差分补丁记入 `enrich_trace.evaluation_overrides[severity]`，确保 Lifecycle 逐等级裁决不丢失精度。

---

## 6. 写入合并、CAS 并发、重投幂等与 Dry-Run 还原

### 6.1 两阶段写入与合并写优化

```text
[阶段 1 · Cleaner]
  1. 标准化生成 Event（本体存来源原始值，计算不可变 source_fact_digest）
  2. ES _bulk?refresh=false create-only 写入 Event（enrich_status=pending, processing.state=unprocessed）
  3. 写入 Redis Mailbox + XADD Signal → ACK Kafka

[阶段 2 · Lifecycle (按 fingerprint lease 串行)]
  1. realtime GET 读取 Event（不依赖 ES refresh）
  2. 若 processing.state != unprocessed → 直接返回（已终态幂等）
  3. 若 enrich_status == pending：
       - 执行内置处理器 + AlertEnrichPolicy（允许显式配置 reuse_on_active 的处理器复用活跃 Alert 缓存补丁，但仍将结果写回本次 Event 本体与 raw_overrides/enrich_trace）
       - 产出覆写后的本体字段、raw_overrides、enrich_trace
  4. 执行去重 / 抑制 / Alert 生命周期 / 屏蔽 / 收敛裁决，先完成 Alert CAS 与副作用落盘
  5. 【单次合并 CAS 更新 Event】：用同一 _seq_no / _primary_term 一次性写入：
       覆写后的本体字段 + raw_overrides + enrich_trace + enrich_status + processing(终态) + related_alert_ids
  6. 【异常兜底保护】：若步骤 4 出现可重试临时错误（如 Alert 写冲突或下游暂不可达），在释放 lease 前先单独 CAS 冻结 Enrich 结果（覆写本体 + raw_overrides + enrich_trace + enrich_status != pending，保持 processing.state = unprocessed），避免下次重试重复调用外部 CMDB/依赖接口
```

### 6.2 关键一致性不变量

1. **Cleaner 重投幂等（彻底解耦丰富覆写）**：
   - Cleaner 遇到 `409 version_conflict_engine_exception`（同 `(bk_tenant_id, event_id)` 已存在）时，realtime GET 读回已有文档；
   - **不再**把新清洗的 `title` / `extra_data` 与可能已被丰富覆写的文档本体直接比对，而是**直接比对 `source_fact_digest` + 不可变系统锚点（`bk_tenant_id / event_source_id / fingerprint / occurred_at`）**：
     - 一致 → 视为合法重投，保留已有文档（含其丰富的本体、原值与 `processing.state`），仅当 `processing.state == unprocessed` 时补入 Mailbox；
     - 不一致 → 判为身份冲突错误并丢弃告警，防止覆盖历史事实。
2. **防乱序与防回退**：
   - 所有对 Event 的更新严格携带 ES `if_seq_no` & `if_primary_term` CAS；
   - `processing.state` 一旦离开 `unprocessed` 进入终态（`accepted / suppressed / orphaned / rejected`），禁止任何路径将其退回 `unprocessed` 或再次改写丰富结果。
3. **Dry-Run 预览与历史回放零失真**：
   - `POST /api/v2/policies/preview` 的 `enrich_debug` / `simulate` 模式读取历史 Event 后，先调用 `RestoreOriginal(event)`（基于本体 + `raw_overrides`）还原出丰富前原始事件，再用新草稿策略重新试算，保证与真实新事件输入完全一致。

---

## 7. 典型检索、排序、关联查询与关联归档

| 场景 | 查询目标与字段 | ES 查询约定 |
| --- | --- | --- |
| **汇总告警列表与三维状态筛选** | Alias `<prefix>-alerts`（`active` + `history`） | KAC 告警中心直查，无需经 `alarm_event` 中转；支持按 `status`、`response_state`、`disposal.status`、`disposal.assignees`、`policy_tags`、`title/content/object/metric_id`、`extra_data.*` 检索与聚合 |
| **原始告警列表与分页** | Alias `<prefix>-events` | 必带 `term(bk_tenant_id)` + 可选 `term(bk_biz_id)` + `range(occurred_at)`；按 `occurred_at DESC, event_id DESC` 稳定排序，深分页统一用 `search_after` |
| **名称 / 正文 / 指标模糊搜索** | `title` / `content` / `object` / `metric_id` | 走 `split_by_whitespace_analyzer` 文本字段（`match_phrase` 支持组合指标表达式内任意指标全名包含检索）；精确等值走 `.keyword` |
| **扩展字段筛选** | `extra_data.<key>` | 按单表字段 `path` 下推 `term` / `terms` / `prefix` / `wildcard` |
| **处理状态筛选** | `processing.state` | `term`：`unprocessed / accepted / suppressed / orphaned / rejected` |
| **汇总告警 → 关联原始告警** | `bk_tenant_id` + `related_alert_ids` | 跨时间桶精确 `term(bk_tenant_id)` + `term(related_alert_ids, alert_id)`，无需额外关联表 |
| **告警关联归档** | 按 `related_alert_ids` 跨桶检索 | 归档任务只读打包关联 Event，**不删除源分桶中仍被在线活跃告警引用的 Event**；物理分桶随 `received_at` 生命周期策略整体冷转/过期清理，彻底避免按单文档删除的碎片与可见性冲突 |

---

## 8. Schema 升版（v3 → v4）与性能预算

1. **Schema 升版策略（v3 → v4 平滑升级兼容）**：
   - 因 `title` / `content` / `subject_name` / `end_reason` 由 `storedString(index=false)` 改为 `text+.keyword`、`extra_data` 由 `object(enabled=false)` 改为 `flattened`、且新增顶层检索字段，属于**不兼容 mapping 变更**，`currentSchemaVersion` 由 `3` 递增至 **`4`**。
   - **前置校验**：`ReconcileSchemaAndActive` 在写任何 v4 `_index_template` 之前先校验已有 Active 索引归属与版本，遇到异主索引或非 v3/v4 版本直接拒绝退出，不提前覆盖模板。
   - **迁移窗口**：首次迁移前暂停活跃告警写入并等待在途请求完成，确认迁移成功后再恢复写入。切换后的 create-only 补差只能补入缺失文档，无法同步复制期间旧索引中已复制告警的更新或删除。
   - **Active Alert（蓝绿迁移 + 原子切换）**：新装环境仍使用 `<prefix>-alerts-active-000001`；存量 v3 环境自动创建 `<prefix>-alerts-active-v4-000001`，按 `alert_id` 升序有界分页复制活跃告警（v3 文档完全兼容 v4 strict mapping），单次原子 `_aliases` 切换 `alerts-write` / `alerts-active` / `alerts` 并摘除旧 Active，再执行一次 create-only 补差同步吸收滚动窗口新增文档（旧物理索引不自动删除，留作冷备份）。
   - **Event / AlertHistory 时间桶（双轨切写 + 只读保留）**：
     - 既有 v3 历史桶保留在读 Alias（`events` / `alert-history` / `alerts`）中只读可查，不做全量 Reindex；
     - `Event` 预创建窗口内的已有 v3 桶自动配对同周期 `<prefix>-events-YYYYMMDD-v4` 写入桶并切换 `events-write-YYYYMMDD`；
     - `AlertHistory` 读 Alias 下的全部既有 v3 桶均配对 `<prefix>-alert-history-YYYYMMDD-v4` 并切换 `alert-history-write-YYYYMMDD`，确保任意历史周创建的活跃告警关闭归档时落入 v4 桶；
     - 未来全新周桶仍使用标准名 `<prefix>-{events,alert-history}-YYYYMMDD`；按 ID / 时间范围查询在写桶未命中或同周扫描时自动兼容回退旧 v3 物理桶。
   - **AlertLog 时间桶**：v3 与 v4 mapping/settings 完全一致，直接复用既有 v3 桶不拆分。
   - **混合过渡期全文检索兼容**：`SearchEventsV2` / `SearchAlertsV2` 无关键词过滤时无缝返回 v3 + v4 全量数据；带关键词全文检索命中旧 v3 桶 `index=false` 字段报错时，自动按 `_mapping` 过滤仅在 `schema_version >= 4` 索引上重试，避免跨代搜索返回 400。
   - **幂等与就绪检查**：重复执行 `linkd storage migrate` / 控制面对账零重复搬运；数据面 `VerifyReady` 同时兼容新装标准名与升级后 `-v4` 物理写索引名。
2. **写入与存储性能预算控制**：
   - `title / content / object / metric_id` 等文本字段均关闭 `norms: false`（节省评分因子存储与内存）；
   - `raw_overrides`、`enrich_trace`、`values`、`source_raw_data`、`processing.{policy_decision, active_alert_limit, evaluations}` 全部 `enabled: false`，倒排索引零额外负担；
   - `refresh_interval` 维持 `5s`，Cleaner 与 Lifecycle 内部读取始终走 realtime GET，不触发强制 `_refresh`；
   - 单文档大小沿用现有硬上限保护（丰富与过程诊断总载荷仍受 1 MiB 预算约束），`total_fields.limit` 控制在 `1000` 以内。
