# API 接口文档

TimeGraph 新旧关系接口选择、完整参数、双格式与失败合同见 [关系查询接入指南](timegraph.md)，资源字段见 [默认 Schema 目录](timegraph-schema.md)。

本文档详细说明 Unify-Query 提供的所有 HTTP API 接口。

## 目录

1. [通用说明](#1-通用说明)
2. [查询接口](#2-查询接口)
3. [元数据查询接口](#3-元数据查询接口)
4. [转换接口](#4-转换接口)
5. [校验接口](#5-校验接口)
6. [关系查询接口](#6-关系查询接口)
7. [工具接口](#7-工具接口)

---

## 1. 通用说明

### 1.1 基础信息

- **Base URL**: `http://localhost:10205`
- **Content-Type**: `application/json`
- **字符编码**: UTF-8

### 1.2 通用请求头

| 请求头                  | 类型   | 必填 | 说明                                       |
| ----------------------- | ------ | ---- | ------------------------------------------ |
| `Content-Type`          | string | 是   | 固定值：`application/json`                 |
| `traceparent`           | string | 否   | 追踪 ID，用于分布式追踪                    |
| `Bk-Query-Source`       | string | 否   | 查询来源，格式：`username:goodman`         |
| `X-Bk-Scope-Space-Uid`  | string | 是   | 空间 UID，用于多租户隔离（大部分接口必填） |
| `X-Bk-Scope-Skip-Space` | string | 否   | 是否跳过空间验证                           |
| `X-Bk-Query-Username` | string | 否 | 资源租户内已解析的 BKBase 查询执行账号 |

BKBase 用户鉴权查询优先使用调用方在 `X-Bk-Query-Username` 中提供的资源租户执行账号。UQ 用同一账号构造两个鉴权头和请求体，跳过 BKUser 查询。省略该字段或值为空时，UQ 沿用原有账号选择逻辑。Token 鉴权和独立存储沿用各自的鉴权方式。

`Bk-Query-Source` 记录查询来源，例如 `strategy:1,2`。调用方负责为该组策略选择执行账号。入口仍按现有 JWT 配置校验应用和空间权限，执行账号只适用于原请求的租户及空间范围。

成功为 BKBase 网关选定一次 user 鉴权账号时，计数器 `unify_query_bkbase_query_user_auth_total` 对应来源的值增加一次，同一查询 trace 的 `bkbase-query-user-source` 记录该来源。`source="caller"` 表示采用调用方账号，`source="legacy"` 表示采用既有账号选择逻辑。一次上层查询可能产生多次下游鉴权。Token 鉴权、独立存储及账号选择失败均不计数。

### 1.3 通用响应格式

**注意**：不同接口的响应格式可能不同，具体格式请参考各接口的说明。

#### 查询接口响应格式

时序查询接口（如 `/query/ts`、`/query/ts/promql`、`/query/ts/reference`）返回 `PromData` 格式：

```json
{
  "series": [...],
  "status": {...},
  "trace_id": "...",
  "is_partial": false,
  "result_table_id": ["system.cpu_summary"]
}
```

原始数据查询接口（如 `/query/ts/raw`、`/query/ts/raw_with_scroll`）返回 `ListData` 格式：

```json
{
  "total": 100,
  "list": [...],
  "done": true,
  "status": {...},
  "trace_id": "...",
  "result_table_options": {...},
  "result_table_id": ["system.cpu_summary"]
}
```

`result_table_id` 表示本次请求实际检索的结果表 ID 列表。该列表由 UQ 根据请求参数、空间、数据源和路由规则解析得到，不依赖最终返回的数据行；因此在无数据、分页、scroll、search-after 或聚合查询场景下也能反映完整检索范围。无可检索结果表时返回空数组 `[]`。

#### 多值结果表标签与分路查询

按空间选表时，`table_id_conditions` 只筛选结果表。标签值可以是字符串或字符串数组。同一 AND 组中同一标签的所有条件必须由同一个值满足，各组之间按 OR 匹配。例如标签为 `["A","B"]` 时，`!= A` 仍可命中 B，`!= A AND != B` 不命中。正则条件遵循相同规则。`tag = A AND tag = B` 要求同一个值同时等于 A 和 B，因此始终不命中，不能用来筛选同时具有两个标签值的表。

同一 `reference_name` 下的多条查询会合并结果。对于同一非空引用下仅用 `table_id_conditions` 选表的分支，只要有一路命中表，即使没有返回行，也不会上报缺表。全部未命中时只上报一次。显式指定表或未填写引用名的查询仍逐条判断缺表。

需要分路时，调用方应保证选表范围互斥，并通过 `conditions` 下发行级过滤。比如用单值标签标识混表，普通路排除该标记，混表路只选有该标记的表并限制目标行。两路同时选中同一张表时，该表会被查询两次，混表路的行级条件不会应用到另一条查询。

分路查询还需注意以下限制。

- `/query/ts/raw` 的双路 `query_list` 不支持 `exact_total: true`。精确计数要求只有一条查询且 `metric_merge` 为空。
- `/query/ts` 只用同一 `reference_name` 下的第一条查询构建表达式，两路的聚合方法、分组维度和时间聚合配置应保持一致。

启用数组标签前需完成全量读端升级。回滚到仅支持单值的版本前，应先停止数组写入，恢复 Redis 中的单值路由并刷新或重建本地路由缓存。

#### 错误响应格式

所有接口的错误响应统一格式：

```json
{
  "trace_id": "...",
  "error": "错误信息"
}
```

### 1.4 HTTP 状态码

- `200 OK`: 请求成功
- `400 Bad Request`: 请求参数错误
- `404 Not Found`: 资源不存在
- `500 Internal Server Error`: 服务器内部错误
- `502 Bad Gateway`: 查询的存储后端失败，与请求内容无关，可以重试
- `504 Gateway Timeout`: 查询超时，包括存储后端只有部分分片超时

---

## 2. 查询接口

### 2.1 结构体查询

**接口**: `POST /query/ts`

**描述**: 使用结构化的查询 JSON 查询监控数据。

**注意**: `space_uid` 必须通过请求头 `X-Bk-Scope-Space-Uid` 传递，不要放在请求体中。

**请求头**:

| 请求头                 | 类型   | 必填 | 说明     |
| ---------------------- | ------ | ---- | -------- |
| `X-Bk-Scope-Space-Uid` | string | 是   | 空间 UID |

**请求体**:

```json
{
  "query_list": [
    {
      "table_id": "system.cpu_summary",
      "field_name": "usage",
      "function": [
        {
          "method": "avg",
          "without": false,
          "dimensions": []
        }
      ],
      "time_aggregation": {
        "function": "avg_over_time",
        "window": "60s"
      },
      "reference_name": "a",
      "dimensions": [],
      "conditions": {
        "field_list": [],
        "condition_list": []
      }
    }
  ],
  "metric_merge": "a",
  "start_time": "1629810830",
  "end_time": "1629811070",
  "step": "60s"
}
```

**请求参数说明**:

| 参数                | 类型   | 必填 | 说明                                                                                                                                                                                                                                  |
| ------------------- | ------ | ---- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `query_list`        | array  | 是   | 查询列表                                                                                                                                                                                                                              |
| `start_time`        | string | 是   | 开始时间（Unix 时间戳）                                                                                                                                                                                                               |
| `end_time`          | string | 是   | 结束时间（Unix 时间戳）                                                                                                                                                                                                               |
| `step`              | string | 否   | 查询步长，如 `60s`、`5m`。为空时自动补充 `1m`                                                                                                                                                                                         |
| `metric_merge`      | string | 条件 | PromQL 语法表达式，用于合并多个查询结果。`named_outputs/v1` 下必填；未启用命名多输出时沿用旧行为。表达式中的指标引用 `query_list` 中的 `reference_name`，例如：`a + b`、`a / b * 100`。如果 `query_list` 中只有一个查询项且 `reference_name` 为 `a`，旧请求可将 `metric_merge` 设置为 `a` 或不设置 |
| `response_contract` | string | 否   | 响应契约。省略时保持旧 `PromData`；当前仅支持 `named_outputs/v1`                                                                                                                                                                       |
| `legacy_output_ref` | string | 条件 | `named_outputs/v1` 必填，指向与 `metric_merge` 等价的兼容输出                                                                                                                                                                         |
| `output_list`       | array  | 条件 | `named_outputs/v1` 必填，按响应顺序声明命名输出；每项包含 `reference_name` 和 `expression`                                                                                                                                             |
| `limit`             | int    | 否   | 结果数量限制                                                                                                                                                                                                                          |
| `offset`            | string | 否   | 时间偏移，如 `5m`                                                                                                                                                                                                                     |
| `down_sample_range` | string | 否   | 降采样范围，大于 `step` 才能生效，如 `5m`                                                                                                                                                                                             |
| `timezone`          | string | 否   | 时区，如 `Asia/Shanghai`                                                                                                                                                                                                              |
| `look_back_delta`   | string | 否   | 偏移量                                                                                                                                                                                                                                |
| `instant`           | bool   | 否   | 是否为瞬时查询                                                                                                                                                                                                                        |
| `reference`         | bool   | 否   | 查询开始时间是否需要对齐                                                                                                                                                                                                              |
| `not_time_align`    | bool   | 否   | 查询开始时间和聚合是否需要对齐                                                                                                                                                                                                        |
| `from`              | int    | 否   | 翻页起始位置；Doris `is_search_after` 在缺少稳定游标字段时会自动使用该值进行 offset 分页                                                                                                                                                 |
| `tsdb_map`          | object | 否   | 已不再支持，携带时返回错误                                                                                                                                                                                                            |
| `order_by`          | array  | 否   | 排序字段列表，按顺序排序，负数代表倒序，如 `["_time", "-_value"]`                                                                                                                                                                     |
| `result_columns`    | array  | 否   | 指定保留返回字段值（内部使用）                                                                                                                                                                                                        |
| `scroll`            | string | 否   | 滚动查询窗口超时时间，如 `3m`（用于 Elasticsearch 滚动查询）                                                                                                                                                                          |
| `slice_max`         | int    | 否   | 最大切片数量（用于滚动查询）                                                                                                                                                                                                          |
| `is_multi_from`     | bool   | 否   | 是否启用 MultiFrom 查询（用于 Elasticsearch）                                                                                                                                                                                         |
| `is_search_after`   | bool   | 否   | 仅用于 `/query/raw` 原始查询。Elasticsearch 使用原生游标；Doris 对非聚合、非 DISTINCT 查询优先使用 `__unique_key__`，缺少时尝试 `dtEventTimeStamp + gseIndex + iterationIndex` 组合游标，再缺少时降级为 `from + limit`。不能与 `scroll` 同时使用；`TSpider` 不在 Doris SearchAfter 支持范围内 |
| `clear_cache`       | bool   | 否   | 是否强制清理已存在的缓存会话（用于滚动查询）                                                                                                                                                                                          |
| `highlight`         | object | 否   | 高亮配置（用于 Elasticsearch 查询）                                                                                                                                                                                                   |
| `dry_run`           | bool   | 否   | 是否启用 DryRun（仅验证查询，不执行）                                                                                                                                                                                                 |
| `is_merge_db`       | bool   | 否   | 是否启用合并 db 特性                                                                                                                                                                                                                  |
| `is_es_batch`       | bool   | 否   | 是否为 `/query/ts/raw` 显式启用 ES 批量查询；缺省或 `false` 保持逐结果表查询，不兼容的成员仍自动回退单查                                                                                                                               |

**查询项参数** (`query_list` 中的元素):

| 参数               | 类型   | 必填 | 说明                                            |
| ------------------ | ------ | ---- | ----------------------------------------------- |
| `table_id`         | string | 是   | 表 ID                                           |
| `field_name`       | string | 是   | 字段名，支持正则（需设置 `is_regexp: true`）    |
| `is_regexp`        | bool   | 否   | 是否使用正则表达式                              |
| `field_list`       | array  | 否   | 字段列表（仅供 exemplar 查询 trace 指标时使用） |
| `function`         | array  | 否   | 聚合函数列表                                    |
| `time_aggregation` | object | 否   | 时间聚合函数                                    |
| `reference_name`   | string | 是   | 查询引用名称，用于 `metric_merge` 表达式中引用  |
| `dimensions`       | array  | 否   | 维度列表                                        |
| `conditions`       | object | 否   | 过滤条件                                        |
| `limit`            | int    | 否   | 结果数量限制                                    |
| `slimit`           | int    | 否   | Series 数量限制                                 |
| `from`             | int    | 否   | 翻页起始位置                                    |
| `offset`           | string | 否   | 偏移量，如 `5m`                                 |
| `offset_forward`   | bool   | 否   | 偏移方向，默认 `false` 为向前偏移               |
| `query_string`     | string | 否   | 关键字查询（用于 Elasticsearch 等存储）         |
| `sql`              | string | 否   | Doris SQL 查询语句                              |
| `is_prefix`        | bool   | 否   | 是否启用前缀匹配（用于关键字查询）              |
| `collapse`         | object | 否   | 折叠配置（用于 Elasticsearch 查询）             |

**响应示例**:

```json
{
  "series": [
    {
      "name": "_result0",
      "metric_name": "",
      "columns": ["_time", "_value"],
      "types": ["float", "float"],
      "group_keys": [],
      "group_values": [],
      "values": [
        [1629810800000, 60.2],
        [1629810860000, 60.2]
      ]
    }
  ],
  "status": null,
  "trace_id": "...",
  "is_partial": false,
  "result_table_id": ["system.cpu_summary"]
}
```

**响应字段说明**:

| 字段 | 类型 | 说明 |
| ---- | ---- | ---- |
| `series` | array | 查询结果序列 |
| `status` | object | 查询状态信息 |
| `trace_id` | string | 链路追踪 ID |
| `is_partial` | bool | 是否为部分成功 |
| `result_table_id` | string[] | 本次请求实际检索的结果表 ID 列表；成功响应默认返回，无可检索结果表时为空数组 |
| `truncated_dimensions` | string[] | 分组没有全部返回的维度，没有截断时不返回该字段，见下 |

`truncated_dimensions` 说明 ES 查询里哪些维度的分组超出了单次查询上限（配置项 `elasticsearch.max_size`），排在上限之后的分组没有返回：

```json
"truncated_dimensions": ["host"]
```

- 列的是请求里写的维度名，和返回的 `group_keys` 写法一致，不是别名对应的 ES 字段名。
- 截断不是查询失败，不改变 `status` 和 `is_partial`。结果只含返回的分组：在它们之上再聚合（如 `sum(a)`、不分组的合计）会偏小。
- 一个查询读多个存储时，每个存储各自截断：返回的分组可能缺了某个存储里的那部分数据，数值也不完整。
- 分组远多于上限时，ES 各分片先各自取前几组再合并，返回的分组的数值是近似值。
- 请求自己指定了小于上限的返回条数时，只返回前几组是请求的结果，不返回该字段。
- `named_outputs/v1` 响应在 `outputs[]` 的各输出里返回，顶层不返回。

#### `named_outputs/v1` 命名多输出

当一次策略评估既需要保留原 `metric_merge` 结果，又需要返回参与计算的查询引用值时，可显式请求 `named_outputs/v1`。该契约要求提供 `metric_merge`，并由 `legacy_output_ref` 指向与其等价的输出。未提供 `response_contract` 的请求完全沿用上面的旧请求和 `PromData` 响应结构。

请求示例：

```json
{
  "query_list": [
    {
      "table_id": "system.http_requests",
      "field_name": "error_count",
      "reference_name": "A"
    },
    {
      "table_id": "system.http_requests",
      "field_name": "request_count",
      "reference_name": "B"
    }
  ],
  "metric_merge": "A / B * 100",
  "response_contract": "named_outputs/v1",
  "legacy_output_ref": "C",
  "output_list": [
    {"reference_name": "A", "expression": "A"},
    {"reference_name": "B", "expression": "B"},
    {"reference_name": "C", "expression": "A / B * 100"}
  ],
  "start_time": "1724490000",
  "end_time": "1724490060",
  "step": "60s"
}
```

响应示例：

```json
{
  "contract_version": "named_outputs/v1",
  "outputs": [
    {
      "reference_name": "A",
      "state": "SUCCESS",
      "series": [
        {
          "name": "_result0",
          "metric_name": "",
          "columns": ["_time", "_value"],
          "types": ["float", "float"],
          "group_keys": ["service"],
          "group_values": ["order"],
          "values": [[1724490000000, 42]]
        }
      ],
      "is_partial": false,
      "invalid_points": 0
    },
    {
      "reference_name": "B",
      "state": "SUCCESS_EMPTY",
      "series": [],
      "is_partial": false,
      "invalid_points": 0
    },
    {
      "reference_name": "C",
      "state": "PARTIAL",
      "series": [],
      "status": {"code": "QUERY_TS_PARTIAL", "message": "partial result"},
      "is_partial": true,
      "invalid_points": 0
    }
  ],
  "status": {"code": "QUERY_TS_PARTIAL", "message": "partial result"},
  "is_partial": true,
  "result_table_id": ["system.http_requests"],
  "trace_id": "..."
}
```

响应规则：

- 服务内部优先执行 `legacy_output_ref`，避免可选引用先耗尽总预算；`outputs` 仍按请求中的 `output_list` 顺序返回。
- `state` 取值为 `SUCCESS`、`SUCCESS_EMPTY`、`PARTIAL` 或 `ERROR`。`SUCCESS_EMPTY` 表示查询执行成功但没有 Series，仍属于成功输出。任一输出为 `PARTIAL/ERROR` 时，顶层 `is_partial=true`；至少一个输出有可用结果时仍返回 HTTP 200，全部输出失败时返回查询错误。
- range 和 instant 结果中的 NaN/Inf 会被过滤，并累计到各输出的 `invalid_points`。
- UQ 线协议使用 `outputs[].reference_name` 表示引用，不返回 `ref_values` 字段；调用方可按自身数据模型把 `outputs` 转换为引用值映射。

校验规则：

- 只提供 `legacy_output_ref` 或 `output_list` 而未提供 `response_contract` 时拒绝请求；未知契约版本同样拒绝。
- `legacy_output_ref` 必须存在于 `output_list`，且其表达式必须与规范化后的 `metric_merge` 等价。
- `output_list.reference_name` 必须是唯一的合法标识符。除 legacy 输出外，v1 只允许引用 `query_list.reference_name` 的 identity 表达式，不允许派生表达式、`offset` 或 `@` 修饰。
- 参数、表达式或契约校验失败返回 HTTP 400；错误响应沿用 `ErrResponse`。

所有输出共享同一请求预算，不会为每个输出重新计算一份上限。默认限制为：最多 4 个输出、总截止时间 30 秒、最多 10000 个 Series、1000000 个点、64 MiB 请求级 selector 缓存和 16 MiB 响应；部署方可以通过服务配置调整这些值。输出数超过上限会在查询 I/O 前按校验错误拒绝；selector 缓存、Series、点数或响应大小超限时，整次请求直接返回查询错误，不收敛为 partial。总截止时间耗尽时服务停止后续工作；若此前已有至少一个非 `ERROR` 的已完成输出，则保留已有结果、将剩余输出标记为 `ERROR` 并返回 HTTP 200 partial，否则返回查询错误。

### 2.2 PromQL 查询

**接口**: `POST /query/ts/promql`

**描述**: 通过 PromQL 语句查询监控数据。

**注意**: `space_uid` 必须通过请求头 `X-Bk-Scope-Space-Uid` 传递。

**请求体**:

```json
{
  "promql": "rate(cpu_usage[5m])",
  "start": "1629810830",
  "end": "1629811070",
  "step": "30s",
  "instant": false
}
```

**请求头**:

| 请求头                 | 类型   | 必填 | 说明     |
| ---------------------- | ------ | ---- | -------- |
| `X-Bk-Scope-Space-Uid` | string | 是   | 空间 UID |

**请求参数说明**:

| 参数                    | 类型   | 必填 | 说明                             |
| ----------------------- | ------ | ---- | -------------------------------- |
| `promql`                | string | 是   | PromQL 查询语句                  |
| `start`                 | string | 是   | 开始时间（Unix 时间戳）          |
| `end`                   | string | 是   | 结束时间（Unix 时间戳）          |
| `step`                  | string | 否   | 查询步长。为空时自动补充 `1m`    |
| `instant`               | bool   | 是   | 是否为即时查询                   |
| `down_sample_range`     | string | 否   | 降采样范围，大于 `step` 才能生效 |
| `timezone`              | string | 否   | 时区，如 `Asia/Shanghai`         |
| `look_back_delta`       | string | 否   | 偏移量                           |
| `reference`             | bool   | 否   | 查询开始时间是否需要对齐         |
| `not_time_align`        | bool   | 否   | 查询开始时间和聚合是否需要对齐   |
| `bk_biz_ids`            | array  | 否   | 业务 ID 列表（用于过滤）         |
| `max_source_resolution` | string | 否   | 最大源分辨率                     |
| `not_align_influxdb`    | bool   | 否   | 不与 InfluxDB 对齐               |
| `slimit`                | int    | 否   | Series 数量限制                  |
| `match`                 | string | 否   | 匹配条件                         |
| `is_verify_dimensions`  | bool   | 否   | 是否验证维度                     |

**响应格式**: 同结构体查询（返回 `PromData` 格式，包含 `result_table_id`）

#### PromQL 命名多输出（可选）

告警策略需要在通知中同时展示判定结果和参与计算的 PromQL 值时，可在原请求上增加 `response_contract`、`legacy_output_ref`、`output_list`。每个 `output_list[].expression` 都是完整 PromQL，使用同一组时间、步长及其他查询参数；`legacy_output_ref` 指向的表达式必须与顶层 `promql` 等价。未添加这些字段时，响应仍是原来的单输出 `PromData`。

```json
{
  "promql": "(sum(rate(error_count[5m])) / sum(rate(request_count[5m]))) * 100",
  "response_contract": "named_outputs/v1",
  "legacy_output_ref": "C",
  "output_list": [
    {"reference_name": "A", "expression": "sum(rate(error_count[5m]))"},
    {"reference_name": "B", "expression": "sum(rate(request_count[5m]))"},
    {"reference_name": "C", "expression": "(sum(rate(error_count[5m])) / sum(rate(request_count[5m]))) * 100"}
  ],
  "start": "1724490000",
  "end": "1724490060",
  "step": "60s"
}
```

响应沿用上述 `named_outputs/v1` 的 `contract_version`、`outputs[].reference_name/state/series`、`is_partial` 和 `result_table_id` 结构；不直接返回 `ref_values`。最多 4 个输出，所有输出共享截止时间、Selector 缓存、Series/点数和响应大小预算；Selector 缓存仅在路由和选择器键相同时复用，不保证不同 PromQL 之间命中。服务先执行判定值 `C`，再执行其他输出，响应仍按 `output_list` 顺序排列。单个输出失败时遵循同一 partial 规则。一个 HTTP 请求不保证只发生一次底层存储读取。

`response_contract` 缺失但带有其他命名输出字段、未知契约、重复或非法引用名、错误的 PromQL、`C` 与顶层 `promql` 不等价，均在查询前拒绝。部署旧版 UQ 时，旧服务可能忽略新增字段并返回原 `PromData`；调用方应检查响应中的 `contract_version` 后再读取 `outputs`。

### 2.3 引用查询

**接口**: `POST /query/ts/reference`

**描述**: 使用查询引用进行查询。

**请求头**: 同结构体查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同结构体查询

`allow_partial_es_results` 是请求体顶层布尔值，默认 `false`。开启时，ES 查询可以返回未超时且有实际成功分片的部分聚合结果，响应携带 `is_partial=true` 和 `status.code = "QUERY_TS_PARTIAL"`，零聚合桶也保留该状态。最终采用的 ES 响应为 `timed_out=true` 时该子查询失败。此选项的 ES 原生参数与完整性条件同原始查询。

跨存储路由、无时间分桶的 `avg` 由各路由的 `sum` 和 `count` 合并计算。若某个 ES 路由的任一查询存在分片失败，该路由不参与合并；其他成功路由的结果仍可返回并标记不完整，所有路由均失败时返回错误。

**响应格式**: 同结构体查询（返回 `PromData` 格式，包含 `result_table_id`）

### 2.4 原始查询

**接口**: `POST /query/ts/raw`

**描述**: 执行原始查询，返回原始数据列表（用于 Elasticsearch、Doris 等存储）。`is_search_after` 仅在此接口生效；Doris 查询不能包含聚合、`DISTINCT` 或自定义 SQL。结果表存在 `__unique_key__` 时使用稳定 keyset 游标；缺少时尝试兼容组合游标，仍缺少时降级为 offset 分页。

**请求头**: 同结构体查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同结构体查询

`allow_partial_es_results` 是请求体顶层布尔值，默认 `false`。设为 `true` 时，普通查询、`search_after` 和 ES 批量查询向 ES 传递 `allow_partial_search_results=true`，接纳未超时且至少一个实际执行分片成功的部分分片结果。此时响应携带 `status.code = "QUERY_RAW_PARTIAL"`，`list` 和 `total` 只反映本次可用的结果，零命中也保留该状态。最终采用的 ES 响应为 `timed_out=true` 时该子查询失败，无论失败分片数是否为零。已有受限 missing-mapping fallback 在完整证明空索引并重试成功后，按最终响应确定完整性。该选项与 `exact_total=true` 或 Scroll 互斥。

`search_after` 的 `QUERY_RAW_PARTIAL` 只描述当前页。即使失败的分片在后续页恢复，游标之前缺失的记录也不会自动补回。调用方需要保留跨页的不完整状态；需要完整结果时，应从头重试查询。

`query_list[].exact_total`（bool，默认 `false`）：请求 Elasticsearch 返回精确命中总数（`track_total_hits`）。仅对单个、非聚合、全部路由到 ES 的原始查询生效（不含 `sql`、`scroll`、`collapse`、多查询合并），其他情况直接报错而不是返回看似精确的总数；ES 响应超时、分片失败或 `total.relation` 不为 `eq` 时报错；任一 ES 路由缺少索引前缀时报错（不请求时仍按原逻辑跳过该路由）。满足时响应带 `"total_exact": true`。不设置时请求体与响应与之前一致。

**响应格式**: 返回 `ListData` 格式

**响应示例**:

```json
{
  "total": 100,
  "list": [
    {
      "field1": "value1",
      "field2": "value2"
    }
  ],
  "done": true,
  "trace_id": "...",
  "status": null,
  "result_table_options": null,
  "result_table_id": ["system.cpu_summary"]
}
```

**响应字段说明**:

| 字段 | 类型 | 说明 |
| ---- | ---- | ---- |
| `total` | int | 总条数 |
| `list` | array | 原始数据列表 |
| `done` | bool | 是否已完成全部分页或滚动查询 |
| `trace_id` | string | 链路追踪 ID |
| `status` | object | 查询状态信息 |
| `result_table_options` | object | 分页、scroll、search-after 等查询状态 |
| `result_table_id` | string[] | 本次请求实际检索的结果表 ID 列表；不随分页、scroll、search-after 或已返回数据行变化 |

### 2.5 原始查询（带滚动）

**接口**: `POST /query/ts/raw_with_scroll`

**描述**: 执行原始查询，支持滚动查询（用于大数据量分页查询，如 Elasticsearch）。

**请求头**: 同结构体查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同结构体查询，需要设置 `scroll` 参数（滚动窗口超时时间，如 `3m`）

**响应格式**: 返回 `ListData` 格式，包含 `done` 字段表示是否还有更多数据

**响应示例**:

```json
{
  "total": 10000,
  "list": [...],
  "done": false,
  "trace_id": "...",
  "status": null,
  "result_table_options": {...},
  "result_table_id": ["system.cpu_summary"]
}
```

**响应格式**: 同原始查询（返回 `ListData` 格式，包含 `result_table_id`）

### 2.6 集群指标查询

**接口**: `POST /query/ts/cluster_metrics`

**描述**: 查询集群指标数据。请求体中的 `tsdb_map` 会被忽略。

**请求头**: 同结构体查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同结构体查询

**响应格式**: 同结构体查询（返回 `PromData` 格式）

### 2.7 Exemplar 查询

**接口**: `POST /query/ts/exemplar`

**描述**: 查询时序 exemplar 数据（用于追踪关联）。

**请求头**: 同结构体查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同结构体查询

**响应格式**: 同结构体查询（返回 `PromData` 格式）

---

## 3. 元数据查询接口

### 3.1 查询字段列表

**接口**: `POST /query/ts/info/field_keys`

**描述**: 查询指定表的字段（指标）列表。

**请求头**:

| 请求头                 | 类型   | 必填 | 说明     |
| ---------------------- | ------ | ---- | -------- |
| `X-Bk-Scope-Space-Uid` | string | 是   | 空间 UID |

**请求体**:

```json
{
  "table_id": "system.cpu_summary",
  "data_source": "",
  "start_time": "1629810830",
  "end_time": "1629811070"
}
```

**请求参数说明**:

| 参数          | 类型   | 必填 | 说明                         |
| ------------- | ------ | ---- | ---------------------------- |
| `table_id`    | string | 是   | 表 ID                        |
| `data_source` | string | 否   | 数据源                       |
| `start_time`  | string | 是   | 开始时间（Unix 时间戳）      |
| `end_time`    | string | 是   | 结束时间（Unix 时间戳）      |
| `metric_name` | string | 否   | 指标名称（支持正则）         |
| `is_regexp`   | bool   | 否   | 是否使用正则                 |
| `conditions`  | object | 否   | 过滤条件                     |
| `tsdb_map`    | object | 否   | 本接口收到此字段时返回 400，包括空对象和 `null` |
| `limit`       | int    | 否   | 结果数量限制                 |
| `slimit`      | int    | 否   | Series 数量限制              |
| `timezone`    | string | 否   | 时区，如 `Asia/Shanghai`     |

**响应示例**:

```json
["usage", "idle", "iowait"]
```

### 3.2 查询标签列表

**接口**: `POST /query/ts/info/tag_keys`

**描述**: 查询指定表的标签（维度）列表。

**请求头**: 同字段列表查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同字段列表查询

**响应格式**: 同字段列表查询（返回字符串数组）

### 3.3 查询标签值

**接口**: `POST /query/ts/info/tag_values`

**描述**: 查询指定标签的值列表。

**请求头**:

| 请求头                 | 类型   | 必填 | 说明     |
| ---------------------- | ------ | ---- | -------- |
| `X-Bk-Scope-Space-Uid` | string | 是   | 空间 UID |

**请求体**:

```json
{
  "table_id": "system.cpu_summary",
  "keys": ["host", "instance"],
  "start_time": "1629810830",
  "end_time": "1629811070",
  "conditions": {
    "field_list": [
      {
        "field_name": "host",
        "value": ["server1"],
        "op": "eq"
      }
    ]
  }
}
```

**请求参数说明**:

| 参数     | 类型  | 必填 | 说明               |
| -------- | ----- | ---- | ------------------ |
| `keys`   | array | 是   | 要查询的标签名列表 |
| 其他参数 | -     | -    | 同字段列表查询     |

**响应示例**:

```json
{
  "values": {
    "host": ["server1", "server2"],
    "instance": ["instance1", "instance2"]
  },
  "trace_id": "..."
}
```

### 3.4 查询 Series

**接口**: `POST /query/ts/info/series`

**描述**: 查询 Series 列表。

**请求头**: 同字段列表查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同字段列表查询

**响应示例**:

```json
{
  "measurement": "system.cpu_summary",
  "keys": ["host", "instance"],
  "series": [
    ["server1", "instance1"],
    ["server2", "instance2"]
  ],
  "trace_id": "..."
}
```

### 3.5 查询时间序列

**接口**: `POST /query/ts/info/time_series`

**描述**: 查询时间序列信息。请求体中的 `tsdb_map` 会被忽略。

**请求头**: 同字段列表查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同字段列表查询

**响应格式**: 返回 `InfoData` 格式

**响应示例**:

```json
{
  "series": [
    {
      "name": "_result0",
      "metric_name": "",
      "columns": ["_time", "_value"],
      "types": ["float", "float"],
      "group_keys": [],
      "group_values": [],
      "values": []
    }
  ]
}
```

### 3.6 查询字段映射

**接口**: `POST /query/ts/info/field_map`

**描述**: 查询字段映射关系（主要用于 Elasticsearch 等存储的字段信息）。

**请求头**: 同字段列表查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 通常按 `data_source` 和 `table_id` 查询。迁移期间，日志平台新建索引集时可以用 `tsdb_map` 指定 ES 索引。当前存储条目及其 `storage_cluster_records` 中出现 `physical_tables` 时返回 400，包括值为 `null` 的情况。

**响应示例**:

```json
{
  "data": [
    {
      "alias_name": "",
      "field_name": "__ext.container_id",
      "field_type": "keyword",
      "origin_field": "__ext",
      "is_agg": true,
      "is_analyzed": false,
      "is_case_sensitive": false,
      "tokenize_on_chars": []
    }
  ],
  "trace_id": "..."
}
```

### 3.7 根据标签名查询标签值

**接口**: `GET /query/ts/label/{label_name}/values`

**描述**: 根据标签名查询标签值（Prometheus 兼容接口）。

**请求头**:

| 请求头                 | 类型   | 必填 | 说明     |
| ---------------------- | ------ | ---- | -------- |
| `X-Bk-Scope-Space-Uid` | string | 是   | 空间 UID |

**请求参数**:

| 参数         | 类型   | 位置  | 必填 | 说明                                   |
| ------------ | ------ | ----- | ---- | -------------------------------------- |
| `label_name` | string | path  | 是   | 标签名                                 |
| `start`      | string | query | 否   | 开始时间（Unix 时间戳）                |
| `end`        | string | query | 否   | 结束时间（Unix 时间戳）                |
| `match[]`    | string | query | 是   | 匹配条件（PromQL 语句），只支持 1 个值 |
| `limit`      | string | query | 否   | 结果数量限制                           |

**响应示例**:

```json
{
  "values": {
    "container": ["POD", "kube-proxy"]
  },
  "trace_id": "..."
}
```

---

## 4. 转换接口

### 4.1 结构体转 PromQL

**接口**: `POST /query/ts/struct_to_promql`

**描述**: 将查询结构体转换为 PromQL 语句。请求体中的 `tsdb_map` 会被忽略。

**请求头**: 同结构体查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**: 同结构体查询

**响应示例**:

```json
{
  "promql": "avg(avg_over_time(cpu_usage[1m]))",
  "start": "1629810830",
  "end": "1629811070",
  "step": "60s",
  "instant": false
}
```

### 4.2 PromQL 转结构体

**接口**: `POST /query/ts/promql_to_struct`

**描述**: 将 PromQL 语句转换为查询结构体。

**请求头**:

| 请求头                 | 类型   | 必填 | 说明     |
| ---------------------- | ------ | ---- | -------- |
| `X-Bk-Scope-Space-Uid` | string | 是   | 空间 UID |

**请求体**:

```json
{
  "promql": "avg(avg_over_time(cpu_usage[1m]))",
  "start": "1629810830",
  "end": "1629811070",
  "step": "60s"
}
```

**响应示例**:

```json
{
  "data": {
    "query_list": [
      {
        "table_id": "system.cpu_summary",
        "field_name": "usage",
        "function": [
          {
            "method": "avg"
          }
        ],
        "time_aggregation": {
          "function": "avg_over_time",
          "window": "60s"
        },
        "reference_name": "a"
      }
    ],
    "start_time": "1629810830",
    "end_time": "1629811070",
    "step": "60s"
  }
}
```

**注意**: 响应格式为 `{"data": {...}}`，其中 `data` 字段包含转换后的查询结构体。

---

## 5. 校验接口（Check）

**说明**：接口返回 **JSON**（`Content-Type: application/json`），**不下发**真实 TSDB/VM 查询。直查 VictoriaMetrics 时返回 MetricQL 预览；非直查存储若支持预览体，则返回对应预览请求体。即使没有可预览请求体，只要 UQ 已解析出路由范围，也会返回 `route_info` 便于预检和排障。

**成功（HTTP 200）**：`CheckQueryTsDataResponse`

| 字段 | 类型 | 说明 |
|------|------|------|
| `data` | array | 每项为某子查询的预览请求体；直查 VM 时常为 **单元素**，形态见下表 `VmQueryCheckBody`。**可为空数组**：当各存储未实现预览体时，若 `route_info` 非空仍返回 **HTTP 200**（仅路由预览，不调 TSDB） |
| `route_info` | array | UQ 根据请求参数、空间、数据源和路由规则解析出的路由摘要（`table_id`、`db`、`data_label`、`storage_type` 等），用于预检和排障。与 `data` 是否为空无关 |
| `trace_id` | string | 链路追踪 ID |

**失败（HTTP 400）**：`ErrResponse`，含 `error`（及可选 `trace_id`）。当 **`route_info` 与 `data` 皆为空**（无任何子查询路由）时仍为 400。

### 5.1 直查 VM 时 `data[]` 元素形态（`VmQueryCheckBody`）

| 字段 | 类型 | 说明 |
|------|------|------|
| `storage_type` | string | 如 `victoria_metrics` |
| `metricql` | string | 直查 VM 的 MetricQL 预览，便于调用方在执行前确认实际检索条件。该字段不是 BKSQL 网关返回的 `data.sql` |
| `result_table_id` | string[] | 该 VM 预览涉及的结果表 ID 列表 |

### 5.2 非直查

非直查存储若支持预览体，则在 `data` 中返回对应预览请求体；不支持预览体的存储不会产生 `data` 元素。若最终 `data` 为空但 UQ 已解析出路由范围，则 `route_info` 非空，接口仍返回 **200** 且 `data` 为空数组，便于路由排障；仅当 **`route_info` 与 `data` 皆空** 时返回 **400**（「未解析到可路由的查询」）。

### 5.3 校验结构体查询

**接口**: `POST /check/query/ts`

**请求头**: 同 [2.1 结构体查询](#21-结构体查询)（需 `X-Bk-Scope-Space-Uid` 等）

**请求体**: 与 `POST /query/ts` 相同，为 `QueryTs` JSON（`query_list`、`metric_merge`、`start_time` / `end_time`、`step` 等），并复用正式查询的参数约束（如 `query_list` 数量上限）。

**响应示例（直查 VM 成功，示意）**:

```json
{
  "data": [
    {
      "storage_type": "victoria_metrics",
      "metricql": "avg by (ip) (avg_over_time({bk_biz_id=\"2\", result_table_id=\"rt1\", __name__=\"usage_value\"}[1m]))",
      "result_table_id": ["rt1"]
    }
  ],
  "trace_id": "..."
}
```

### 5.4 校验 PromQL 查询

**接口**: `POST /check/query/ts/promql`

**请求头**: 同 PromQL 查询接口

**请求体**: 与 `POST /query/ts/promql` 相同（`promql`、`start`、`end`、`step` 等）

**处理流程**: 先将 PromQL 反解为 `QueryTs`，再与 **5.3** 共用校验逻辑，响应格式相同。

---

## 6. 关系查询接口

### 6.1 多资源关系查询

**接口**: `POST /api/v1/relation/multi_resource`

**描述**: 通过关键维度，查询对应目标资源的关联维度信息（批量）。

**请求头**:

| 请求头                 | 类型   | 必填 | 说明     |
| ---------------------- | ------ | ---- | -------- |
| `X-Bk-Scope-Space-Uid` | string | 是   | 空间 UID |

**请求体**:

```json
{
  "query_list": [
    {
      "timestamp": 1693217460,
      "target_type": "system",
      "source_info": {
        "bcs_cluster_id": "BCS-K8S-00000",
        "namespace": "blueking",
        "pod": "bk-applog-bkapp-filebeat-stdout-gnknx"
      }
    },
    {
      "timestamp": 1693217460,
      "target_type": "system",
      "source_info": {
        "bcs_cluster_id": "BCS-K8S-00000",
        "node": "node-127-0-0-1"
      }
    }
  ]
}
```

**请求参数说明**:

| 参数                              | 类型   | 必填 | 说明                                                                                                    |
| --------------------------------- | ------ | ---- | ------------------------------------------------------------------------------------------------------- |
| `query_list`                      | array  | 是   | 查询列表                                                                                                |
| `query_list[].timestamp`          | int    | 是   | 时间戳（Unix 时间戳，秒级）                                                                             |
| `query_list[].source_type`        | string | 否   | 源资源类型，如 `pod`、`node`                                                                            |
| `query_list[].source_info`        | object | 是   | 源资源信息（维度映射），如 `{"bcs_cluster_id": "BCS-K8S-00000", "namespace": "blueking", "pod": "xxx"}` |
| `query_list[].source_expand_info` | object | 否   | 源资源扩展信息（维度映射）                                                                              |
| `query_list[].target_type`        | string | 是   | 目标资源类型，如 `system`                                                                               |
| `query_list[].target_info_show`   | bool   | 否   | 是否显示目标资源信息                                                                                    |
| `query_list[].path_resource`      | array  | 否   | 关联路径资源类型列表                                                                                    |
| `query_list[].look_back_delta`    | string | 否   | 回看窗口，如 `5m`；省略时用查询引擎的默认回看（内置 `5m`）                                              |

**响应示例**:

```json
{
  "trace_id": "...",
  "data": [
    {
      "code": 200,
      "source_type": "pod",
      "source_info": {
        "bcs_cluster_id": "BCS-K8S-00000",
        "namespace": "blueking",
        "pod": "bk-applog-bkapp-filebeat-stdout-gnknx"
      },
      "target_type": "system",
      "target_list": [
        {
          "bk_target_ip": "127.0.0.1"
        }
      ]
    },
    {
      "code": 200,
      "source_type": "node",
      "source_info": {
        "bcs_cluster_id": "BCS-K8S-00000",
        "node": "node-127-0-0-1"
      },
      "target_type": "system",
      "target_list": [
        {
          "bk_target_ip": "127.0.0.1"
        }
      ]
    },
    {
      "code": 400,
      "message": "错误信息"
    }
  ]
}
```

### 6.2 多资源关系范围查询

**接口**: `POST /api/v1/relation/multi_resource_range`

**描述**: 多资源关系查询的范围查询版本，支持时间范围查询。

**请求头**: 同多资源关系查询（需要 `X-Bk-Scope-Space-Uid`）

**请求体**:

```json
{
  "query_list": [
    {
      "start_time": 1693217460,
      "end_time": 1693218060,
      "step": "60s",
      "target_type": "system",
      "source_info": {
        "bcs_cluster_id": "BCS-K8S-00000",
        "namespace": "blueking",
        "pod": "bk-applog-bkapp-filebeat-stdout-gnknx"
      }
    }
  ]
}
```

**请求参数说明**:

| 参数                              | 类型   | 必填 | 说明                          |
| --------------------------------- | ------ | ---- | ----------------------------- |
| `query_list`                      | array  | 是   | 查询列表                      |
| `query_list[].start_time`         | int    | 是   | 开始时间（Unix 时间戳，秒级） |
| `query_list[].end_time`           | int    | 是   | 结束时间（Unix 时间戳，秒级） |
| `query_list[].step`               | string | 是   | 查询步长，如 `60s`            |
| `query_list[].source_type`        | string | 否   | 源资源类型                    |
| `query_list[].source_info`        | object | 是   | 源资源信息（维度映射）        |
| `query_list[].source_expand_info` | object | 否   | 源资源扩展信息（维度映射）    |
| `query_list[].target_type`        | string | 是   | 目标资源类型                  |
| `query_list[].target_info_show`   | bool   | 否   | 是否显示目标资源信息          |
| `query_list[].path_resource`      | array  | 否   | 关联路径资源类型列表          |
| `query_list[].look_back_delta`    | string | 否   | 只校验格式；每个时间桶按 `step` 观测 |

**响应示例**:

```json
{
  "trace_id": "...",
  "data": [
    {
      "code": 200,
      "source_type": "pod",
      "source_info": {
        "bcs_cluster_id": "BCS-K8S-00000",
        "namespace": "blueking",
        "pod": "bk-applog-bkapp-filebeat-stdout-gnknx"
      },
      "target_type": "system",
      "target_list": [
        {
          "timestamp": 1693217460,
          "items": [
            {
              "bk_target_ip": "127.0.0.1"
            }
          ]
        },
        {
          "timestamp": 1693217520,
          "items": [
            {
              "bk_target_ip": "127.0.0.1"
            }
          ]
        }
      ],
      "path": []
    }
  ]
}
```

---

## 7. 工具接口

### 7.1 健康检查

**接口**: `HEAD /`

**描述**: 健康检查接口。

**响应**: HTTP 200 表示服务正常

### 7.2 旧路由诊断兼容入口

**接口**: `GET /print`

**描述**: 旧 Consul 表属性和 DataID 路由缓存已退出，此接口保留兼容入口，不再加载或打印旧缓存。

**响应**: HTTP 200，文本说明旧诊断已退出，并返回当前配置的空间、Storage 和 InfluxDB 路由诊断地址；默认分别为 `/space_print`、`/tsdb_print` 和 `/influxdb_print`。

### 7.3 打印 InfluxDB 信息

**接口**: `GET /influxdb_print`

**描述**: 打印 InfluxDB 相关信息（用于调试）。

**响应**: 文本格式的 InfluxDB 信息

### 7.4 打印空间信息

**接口**: `GET /space_print`

**描述**: 打印空间路由信息。

**查询参数**:

| 参数       | 类型   | 必填 | 说明         |
| ---------- | ------ | ---- | ------------ |
| `type_key` | string | 否   | 类型键       |
| `refresh`  | bool   | 否   | 是否刷新     |
| `content`  | bool   | 否   | 是否显示内容 |

**响应**: 文本格式的空间路由信息

### 7.5 打印空间键信息

**接口**: `GET /space_key_print`

**描述**: 打印指定空间键的详细信息。

**查询参数**:

| 参数       | 类型   | 必填 | 说明         |
| ---------- | ------ | ---- | ------------ |
| `type_key` | string | 否   | 类型键       |
| `hash_key` | string | 否   | 哈希键       |
| `cached`   | bool   | 否   | 是否使用缓存 |
| `refresh`  | bool   | 否   | 是否刷新     |
| `content`  | bool   | 否   | 是否显示内容 |

**响应**: 文本格式的空间键信息

### 7.6 打印 TSDB 信息

**接口**: `GET /tsdb_print`

**描述**: 打印 TSDB 相关信息。

**查询参数**:

| 参数         | 类型   | 必填 | 说明    |
| ------------ | ------ | ---- | ------- |
| `space_id`   | string | 否   | 空间 ID |
| `table_id`   | string | 否   | 表 ID   |
| `field_name` | string | 否   | 字段名  |

**响应**: 文本格式的 TSDB 信息

### 7.7 打印关联关系定义来源

**接口**: `GET /relation_schema_print`

**描述**: 只读，打印关联关系定义在指定 namespace 下的生效结果、每条定义的来源和 Redis 覆盖层状态，不触发重载。内置定义作 `__all__` 的底层，Redis 里的定义作覆盖层，查找顺序为业务 namespace（Redis）→ `__all__`（Redis）→ 内置，同名整条覆盖。Redis 不可用时只有内置一层。

**查询参数**:

| 参数        | 类型   | 必填 | 说明                                         |
| ----------- | ------ | ---- | -------------------------------------------- |
| `namespace` | string | 否   | 空间 UID，默认 `__all__`                     |
| `content`   | bool   | 否   | 是否附带每条定义的内容，默认 `false`         |
| `format`    | string | 否   | `text`（默认）或 `json`，其他取值返回 400    |

**文本响应**:

- 前几行依次是 provider、namespace、查找顺序、覆盖层状态，以及两类定义按来源的计数。
- 覆盖层状态那一行格式为 `overlay: loaded|unavailable last_success=… last_failure=… last_reason=… failures: client_missing=… read_failed=… decode_failed=…`。
- 之后每条定义一行：`名称<TAB>来源<TAB>builtin=same|differs|none`。

**JSON 响应**（`format=json`）：

```json
{
  "provider": "redis",
  "namespace": "bkcc__2",
  "lookup": ["bkcc__2", "__all__", "builtin"],
  "overlay": {
    "state": "loaded",
    "last_success": "2026-01-01T00:00:00Z",
    "failures": {"client_missing": 0, "read_failed": 0, "decode_failed": 0}
  },
  "resources": [{"name": "pod", "source": "override", "has_builtin": true, "matches_builtin": true}],
  "relations": [{"name": "node_with_pod", "source": "builtin", "has_builtin": true, "matches_builtin": true}]
}
```

- `overlay.last_failure`、`last_reason`、`last_error` 只在出现过失败时返回；`last_error` 是错误原文，只用于诊断。
- `content=true` 时，每条定义附带 `definition` 字段。

**来源取值**:

| 来源        | 含义                                         |
| ----------- | -------------------------------------------- |
| `builtin`   | 内置定义，Redis 没有同名定义                 |
| `override`  | Redis `__all__` 的同名定义整条覆盖内置       |
| `extension` | Redis `__all__` 新增，内置没有同名定义       |
| `namespace` | 业务 namespace 在 Redis 里的定义             |

**与内置是否一致**：`builtin=same`（JSON 里 `matches_builtin=true`）表示与同名内置定义在读方用到的字段上一致，删掉这条 Redis 定义不改变查询；`differs` 表示删掉后会回到内置内容。比较的字段如下：
- 资源：字段名、是否主键与顺序，缺类型时按内置补齐；
- 关系：两端、类别、方向、从属标记和 `metric_name`。

**覆盖层状态**：
- `loaded` 表示至少完成过一次全量加载。之后读取失败时沿用上次快照，并累计失败次数。
- `unavailable` 表示还没有加载成功过，只有内置一层。
- 失败原因取值：`client_missing`（没有 Redis 客户端）、`read_failed`（读取失败）、`decode_failed`（某个 namespace 或某条定义无法解码，该 namespace 沿用上次快照）。

**对应指标**（抓取时读当前状态）：

| 指标 | 说明 |
| --- | --- |
| `unify_query_relation_schema_definitions{kind,source}` | `__all__` 的生效定义与全部业务 namespace 的定义条数 |
| `unify_query_relation_schema_overlay_loaded` | 覆盖层已加载为 1，否则为 0 |
| `unify_query_relation_schema_overlay_last_success_timestamp_seconds` | 最近一次全量加载成功的时间，从未成功为 0 |
| `unify_query_relation_schema_overlay_failures_total{reason}` | 按原因累计的读取失败次数，Provider 重建时归零 |

### 7.8 特性开关

**接口**: `GET /ff`

**描述**: 查看或刷新特性开关配置信息（用于调试）。

**查询参数**:

| 参数 | 类型   | 必填 | 说明                             |
| ---- | ------ | ---- | -------------------------------- |
| `r`  | string | 否   | 不为空时强制刷新特性开关配置     |
| `c`  | string | 否   | 特性开关键名                     |
| `t`  | string | 否   | 特性开关类型，默认为 `string`    |
| `k`  | string | 否   | 用户属性键名（用于测试特性开关） |
| `v`  | string | 否   | 用户属性值（用于测试特性开关）   |

**响应**: 文本格式的特性开关信息

### 7.9 代理接口

**接口**: `POST /proxy`

**描述**: 代理接口，用于 API 网关统一调用其他接口。

**请求体**:

```json
{
  "path": "/query/ts",
  "data": {
    "query_list": [...],
    "start_time": "1629810830",
    "end_time": "1629811070",
    "step": "60s"
  }
}
```

**请求参数说明**:

| 参数   | 类型   | 必填 | 说明                     |
| ------ | ------ | ---- | ------------------------ |
| `path` | string | 是   | 要代理的接口路径         |
| `data` | object | 是   | 要代理的接口的请求体数据 |

**响应格式**: 统一格式

```json
{
  "result": true,
  "data": {...},
  "message": "success"
}
```

**错误响应**:

```json
{
  "result": false,
  "data": null,
  "message": "错误信息"
}
```

### 7.10 Prometheus 指标

**接口**: `GET /metrics`

**描述**: 暴露 Prometheus 格式的指标（如果启用）。

**响应**: Prometheus 格式的指标数据

### 7.11 能力查询

**接口**: `GET /capabilities`

**描述**: 报告本实例支持的、会改变查询结果的能力，不鉴权。开启某项写入侧能力的一方（例如给某张表开盐）先逐个实例读它：没有这个接口（404）表示版本过旧。

**参数**:

| 参数 | 说明 |
|------|------|
| `table_id` | 可选。给出时响应多一个 `salt_table` |
| `bk_tenant_id` | 可选。多租户部署下 `table_id` 所属的租户 |

`table_id` 只接受字母、数字和 `_.:-`，长度 1-256；`bk_tenant_id` 只接受字母、数字和 `_-`，长度不超过 128。其余返回 400。

**响应示例**:

```json
{
  "capabilities": {"bk_salt_system_label": "per_table"},
  "instance": "unify-query-0",
  "version": "3.9.x",
  "commit_id": "abcdef0",
  "salt_table": [1765000000, 1766000000]
}
```

- `bk_salt_system_label`：`per_table` 表示按表判断是否处理 `bk_salt` 系统标签（开关开）；`disabled` 表示开关关，任何请求都不处理。更早的版本报 `enabled`，表示对所有请求都去除 `bk_salt`。
- `salt_table`：本实例经查询路径（路由本地存储和内存缓存，与查询使用的是同一次查找）解析到的这张表全部盐值切换区间的 `from`（Unix 秒）。没有切换区间或本实例不路由这张表时为空列表。开盐一侧在写入切换区间并推送路由后逐实例读取，每个实例都列出这次的 `from` 才继续。

---

## 8. 数据格式说明

### 8.1 时间格式

- **Unix 时间戳**: 秒级时间戳，如 `1629810830`
- **时间字符串**: 支持 `2006-01-02T15:04:05Z` 格式
- **时间偏移**: 支持 `5m`、`1h`、`1d` 等格式

### 8.2 步长格式

支持 Prometheus 时间格式：
- `s`: 秒
- `m`: 分钟
- `h`: 小时
- `d`: 天
- `w`: 周

示例: `60s`、`5m`、`1h`

### 8.3 聚合函数

支持的聚合函数：
- `sum`: 求和
- `avg`: 平均值（PromQL 标准语法）
- `min`: 最小值
- `max`: 最大值
- `count`: 计数
- `stddev`: 标准差
- `quantile`: 分位数（需要 `vargs_list` 参数）
- `topk`: 前 k 个最大值（需要 `vargs_list` 参数）
- `bottomk`: 前 k 个最小值（需要 `vargs_list` 参数）
- `group`: 分组
- `stdvar`: 标准方差
- `count_values`: 计数相同值（需要 `vargs_list` 参数）

**注意**：虽然代码中也支持 `mean`（兼容性），但建议使用 PromQL 标准语法 `avg`。

**聚合函数参数** (`function` 数组中的元素):

| 参数           | 类型   | 必填 | 说明                                                                |
| -------------- | ------ | ---- | ------------------------------------------------------------------- |
| `method`       | string | 是   | 聚合方法名称                                                        |
| `field`        | string | 否   | 聚合字段，默认为指标字段，指定则会进行覆盖                          |
| `without`      | bool   | 否   | 是否使用 `without` 语法（与 `dimensions` 互斥）                     |
| `dimensions`   | array  | 否   | 聚合维度列表，如 `["bk_target_ip", "bk_target_cloud_id"]`           |
| `window`       | string | 否   | 聚合周期（用于时间窗口聚合），如 `60s`                              |
| `is_sub_query` | bool   | 否   | 判断是否为子查询                                                    |
| `step`         | string | 否   | 子查询区间 step（用于子查询）                                       |
| `vargs_list`   | array  | 否   | 函数参数列表，用于 `topk`、`bottomk`、`quantile`、`count_values` 等 |
| `position`     | int    | 否   | 函数参数位置，结合 `vargs_list` 一起使用（内部使用）                |

### 8.4 时间聚合函数

支持的时间聚合函数：
- `avg_over_time`: 时间窗口平均值
- `min_over_time`: 时间窗口最小值
- `max_over_time`: 时间窗口最大值
- `sum_over_time`: 时间窗口求和
- `count_over_time`: 时间窗口计数
- `rate`: 增长率
- `irate`: 瞬时增长率
- `increase`: 增长量
- `delta`: 差值
- `idelta`: 瞬时差值
- `deriv`: 导数
- `predict_linear`: 线性预测
- `holt_winters`: 霍尔特-温特斯预测

**时间聚合函数参数** (`time_aggregation` 对象):

| 参数           | 类型   | 必填 | 说明                                                 |
| -------------- | ------ | ---- | ---------------------------------------------------- |
| `function`     | string | 是   | 时间聚合方法名称                                     |
| `window`       | string | 是   | 聚合周期，如 `60s`、`5m`                             |
| `node_index`   | int    | 否   | 聚合函数的位置，用于还原 promql 的定位（内部使用）   |
| `is_sub_query` | bool   | 否   | 判断是否为子查询                                     |
| `step`         | string | 否   | 子查询区间 step（用于子查询）                        |
| `vargs_list`   | array  | 否   | 函数参数列表，用于需要额外参数的函数                 |
| `position`     | int    | 否   | 函数参数位置，结合 `vargs_list` 一起使用（内部使用） |

### 8.5 过滤条件

过滤条件格式：

```json
{
  "field_list": [
    {
      "field_name": "host",
      "value": ["server1", "server2"],
      "op": "eq"
    },
    {
      "field_name": "cpu",
      "value": ["80"],
      "op": "gt"
    }
  ],
  "condition_list": ["and"]
}
```

**重要说明**：
- `condition_list` 的长度必须等于 `len(field_list) - 1`
- `condition_list[i]` 表示 `field_list[i]` 和 `field_list[i+1]` 之间的逻辑关系
- 例如：如果有 2 个字段，需要 1 个条件（"and" 或 "or"）；如果有 3 个字段，需要 2 个条件

**示例**：
- 1 个字段：`field_list` 长度为 1，`condition_list` 为空数组 `[]`
- 2 个字段：`field_list` 长度为 2，`condition_list` 为 `["and"]` 或 `["or"]`
- 3 个字段：`field_list` 长度为 3，`condition_list` 为 `["and", "or"]`（表示：field1 AND field2 OR field3）

**操作符**:
- `eq`: 等于
- `ne`: 不等于
- `gt`: 大于
- `gte`: 大于等于
- `lt`: 小于
- `lte`: 小于等于
- `req`: 正则匹配
- `nreq`: 非正则匹配
- `contains`: 包含（多值匹配，转换为正则表达式 `^(value1|value2|...)$`）
- `ncontains`: 不包含（多值匹配，转换为非正则表达式）
- `in`、`notin`: 在 VictoriaMetrics、InfluxDB 和 PromQL 上分别等同 `contains`、`ncontains`
- `existed`: 存在（字段存在）
- `nexisted`: 不存在（字段不存在）
- `exact`: 精确匹配（等同于 `eq`）

---

## 9. 错误码说明

### 9.1 业务错误码

| 错误码 | 说明           |
| ------ | -------------- |
| `200`  | 成功           |
| `400`  | 请求参数错误   |
| `404`  | 资源不存在     |
| `500`  | 服务器内部错误 |
| `504`  | 查询超时       |

### 9.2 错误信息格式

错误信息包含：
- 错误码
- 错误消息
- 错误详情（可选）

---

## 10. 使用示例

### 10.1 查询 CPU 使用率

```bash
curl -X POST http://localhost:10205/query/ts \
  -H "Content-Type: application/json" \
  -H "X-Bk-Scope-Space-Uid: bkcc__2" \
  -d '{
    "query_list": [
      {
        "table_id": "system.cpu_summary",
        "field_name": "usage",
        "reference_name": "cpu_usage",
        "time_aggregation": {
          "function": "avg_over_time",
          "window": "60s"
        }
      }
    ],
    "start_time": "1629810830",
    "end_time": "1629811070",
    "step": "60s"
  }'
```

### 10.2 使用 PromQL 查询

```bash
curl -X POST http://localhost:10205/query/ts/promql \
  -H "Content-Type: application/json" \
  -H "X-Bk-Scope-Space-Uid: bkcc__2" \
  -d '{
    "promql": "rate(cpu_usage[5m])",
    "start": "1629810830",
    "end": "1629811070",
    "step": "30s",
    "instant": false
  }'
```

### 10.3 查询字段列表

```bash
curl -X POST http://localhost:10205/query/ts/info/field_keys \
  -H "Content-Type: application/json" \
  -H "X-Bk-Scope-Space-Uid: bkcc__2" \
  -d '{
    "table_id": "system.cpu_summary",
    "start_time": "1629810830",
    "end_time": "1629811070"
  }'
```

### 10.4 使用 metric_merge 合并多个查询

```bash
curl -X POST http://localhost:10205/query/ts \
  -H "Content-Type: application/json" \
  -H "X-Bk-Scope-Space-Uid: bkcc__2" \
  -d '{
    "query_list": [
      {
        "table_id": "system.cpu_summary",
        "field_name": "usage",
        "reference_name": "a",
        "time_aggregation": {
          "function": "avg_over_time",
          "window": "60s"
        }
      },
      {
        "table_id": "system.mem_summary",
        "field_name": "usage",
        "reference_name": "b",
        "time_aggregation": {
          "function": "avg_over_time",
          "window": "60s"
        }
      }
    ],
    "metric_merge": "a + b",
    "start_time": "1629810830",
    "end_time": "1629811070",
    "step": "60s"
  }'
```

**说明**：
- `reference_name` 为 `a` 和 `b` 分别对应两个查询结果
- `metric_merge` 为 `a + b` 表示将两个查询结果相加
- 支持所有 PromQL 语法，如 `a * 100`、`(a - b) / b * 100` 等

---

## 附录

### A. 相关文档

- 关系查询接口详见本文档第 6 节
- [PromQL 文档](../promql/promql.md)
- [Swagger 文档](../swagger.yaml)

### B. 更多示例

更多使用示例请参考项目根目录的 `README.md`。
