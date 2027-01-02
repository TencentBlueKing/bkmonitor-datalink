# 预计算索引字段说明

## 索引概览

| 数据类型 | Index pattern | Document ID | 说明 |
| --- | --- | --- | --- |
| View | `write_*_rum_global_view_precalculate_auto_*` | `SHA-256(租户与 View 身份):window_id` | 同一窗口的增量、最终快照与修正覆盖同一文档，重开窗口独立保存 |
| Session | `write_*_rum_global_session_precalculate_auto_*` | `SHA-256(租户与 Session 身份):window_id` | 同一窗口的增量、最终快照与修正覆盖同一文档，重开窗口独立保存 |

### 类型约定

- 时间戳和耗时字段统一使用 `long`，数值单位为微秒（µs）；`date` 字段使用 `yyyy-MM-dd`。
- 公共计数映射为 `integer`，上限为 2,147,483,647。
- `close_reason` 在空闲关闭时为 `idle_timeout`，活动快照为空。历史数据可能包含其他关闭原因。
- `date` 在窗口首次事件创建状态时确定，后续乱序事件不会改变物理索引路由。
- 同一实体可有多个窗口文档，按时间范围和 `window_id` 区分。生成规则见[文档 ID](index-naming.md#文档-id)。
- View 的 `end_reason` 保留 SDK 上报的原始 `view.end_reason`；Session 没有对应的原始字段，只写入 `close_reason`。

## View 和 Session 公共字段

以下字段在两个索引中使用相同的字段名和类型。

三个扩展维度独立取窗口内首个非空值，按接收顺序取值，去掉首尾空白并沿用展示字段长度限制。窗口合并时保留目标窗口已有值，缺失时从另一窗口补齐。扩展维度不参与窗口分组或文档 ID 计算。若开始事件缺值而后续事件补齐，快照可能比开始时的指标多出标签。

两个模板均设置 `dynamic: false`。上线前需更新模板，并为已有写入索引补齐三个字段的 `keyword` 映射。更新模板不会回填历史文档。

| 字段 | 类型 | 描述 |
| --- | --- | --- |
| `time` | `long` | 预计算文档写入时间，由公共 Emitter 统一补充，单位 µs。 |
| `bk_biz_id` | `integer` | 蓝鲸业务 ID。 |
| `app_name` | `keyword` | RUM 应用名称。 |
| `window_id` | `keyword` | 窗口实例 ID，参与 ES `_id`；从包含该窗口的 Checkpoint 恢复时保留原值。 |
| `attributes.session.id` | `keyword` | Session ID，用于关联同一 Session 下的事件和 View。 |
| `attributes.user.id` | `keyword` | 用户 ID。 |
|`user_ext1`|`keyword`|预留扩展维度 1，优先取 `attributes.user.ext1`，空白或缺失时取 `attributes.user_ext1`。|
|`user_ext2`|`keyword`|预留扩展维度 2，优先取 `attributes.user.ext2`，空白或缺失时取 `attributes.user_ext2`。|
|`user_ext3`|`keyword`|预留扩展维度 3，优先取 `attributes.user.ext3`，空白或缺失时取 `attributes.user_ext3`。|
| `attributes.session.has_replay` | `boolean` | Session 是否包含回放；当前协议固定为 `false`。 |
| `resource.service.name` | `keyword` | 服务名称。 |
| `resource.service.version` | `keyword` | 服务版本。 |
| `resource.deployment.environment.name` | `keyword` | 部署环境，如 `development`、`production`。 |
| `resource.telemetry.sdk.name` | `keyword` | Telemetry SDK 名称。 |
| `resource.telemetry.sdk.language` | `keyword` | Telemetry SDK 语言。 |
| `resource.telemetry.sdk.version` | `keyword` | Telemetry SDK 版本。 |
| `resource.user_agent.name` | `keyword` | 浏览器名称。 |
| `resource.user_agent.version` | `keyword` | 浏览器版本。 |
| `resource.user_agent.os.name` | `keyword` | 操作系统名称。 |
| `resource.device.type` | `keyword` | 设备类型，如 `desktop`、`mobile`、`tablet`。 |
| `attributes.network.effective_type` | `keyword` | 有效网络质量，如 `slow-2g`、`2g`、`3g`、`4g`。 |
| `action_count` | `integer` | Action / Click 事件数量。 |
| `resource_count` | `integer` | Resource 事件总数。 |
| `error_count` | `integer` | 错误类事件数量。 |
| `request_count` | `integer` | XHR / Fetch 请求数量，即 `resource.type` 为 `xhr` 或 `fetch` 的数量。 |
| `request_error_count` | `integer` | XHR / Fetch 的错误或超时数量（含 `span_type=error`、`span_name` 含 `error`、`outcome.type` 为 `error`/`timeout` 或 OTel `status.code=2`）。 |
| `long_task_count` | `integer` | Long Task 事件数量。 |
| `frustration_count` | `integer` | 挫败行为数量。 |
| `trace_count` | `integer` | Span Link 数量，不去重。 |
| `min_start_time` | `long` | 开始时间，单位 µs；View 取 `view.phase=start` Span 时间（未收到 start 时为 `null`）；Session 取会话内最早事件时间。 |
| `max_end_time` | `long` | 聚合对象内最晚事件时间，单位 µs。 |
| `date` | `date` | 窗口首次事件确定的稳定 UTC 索引日期，格式 `yyyy-MM-dd`；乱序事件可以更新 `min_start_time`，但不会把已输出文档迁移到另一物理索引。 |
| `duration` | `long` | `max(0, max(end_time) - min(start_time))`，单位 µs；View 缺失 `min_start_time` 时为 `0`。 |
| `updated_at_ts` | `long` | 本次快照更新时间，单位 µs。 |
| `close_time` | `long` | 窗口关闭时间；增量快照为 `0`，单位 µs。 |
| `closed` | `boolean` | 是否为窗口最终快照；View 和 Session 均输出。 |
| `is_active` | `boolean` | 是否仍处于活动窗口；由 `closed` 派生。 |
| `window_status` | `keyword` | 窗口状态；活动快照为 `OPEN`，最终快照为 `CLOSED`，由 `closed` 派生。 |
| `close_reason` | `keyword` | 空闲关闭时为 `idle_timeout`；活动快照为 null。 |
| `attributes.view.loading_time` | `long` | View 加载耗时，单位 µs；Session 中表示会话内平均 View 加载耗时。 |
| `web_vitals.lcp` | `long` | LCP 指标，单位 µs；View 与 Session 均取窗口内最大值，缺省为 `0`。 |
| `web_vitals.inp` | `long` | INP 指标，单位 µs；View 与 Session 均取窗口内最大值，缺省为 `0`。 |
| `web_vitals.cls` | `double` | CLS 指标；View 与 Session 均取窗口内最大值，缺省为 `0`。 |

## View 专属字段

| 字段 | 类型 | 描述 |
| --- | --- | --- |
| `attributes.view.id` | `keyword` | 原始 View 业务 ID；与业务、应用组合关联不同 `window_id` 的文档。 |
| `attributes.view.name` | `keyword` | View 名称。 |
| `attributes.view.url_template` | `keyword` | 当前 View 的 URL 路径模板；默认按 `session.max.string.chars`（512）截断，ES 模板 `ignore_above` 为 2048。 |
| `attributes.view.loading_type` | `keyword` | View 加载类型，如首次加载或路由切换。 |
| `attributes.view.previous_url_template` | `keyword` | 前一个 View 的 URL 路径模板；默认按 `session.max.string.chars`（512）截断，ES 模板 `ignore_above` 为 2048。 |
| `view_loading_time_source` | `keyword` | View 加载耗时来源。 |
| `end_reason` | `keyword` | SDK 原始 `view.end_reason`，保留上游语义。 |
| `version` | `long` | View 事件版本号。 |
| `web_vitals.fcp` | `long` | FCP 指标，单位 µs；取首个非负值，缺省为 `null`。 |
| `web_vitals.ttfb` | `long` | TTFB 指标，单位 µs；取首个非负值，缺省为 `null`。 |

## Session 专属字段

| 字段 | 类型 | 描述 |
| --- | --- | --- |
| `view_count` | `integer` | Session 内不同 `view.id` 的近似数量，哈希碰撞可能导致低估。 |
| `enter_url_template` | `keyword` | Session 入口 View 的 URL 模板；默认按 `session.max.string.chars`（512）截断，ES 模板 `ignore_above` 为 2048。 |
| `exit_url_template` | `keyword` | Session 退出 View 的 URL 模板；默认按 `session.max.string.chars`（512）截断，ES 模板 `ignore_above` 为 2048。 |

对应模板文件：

- [`rum-view-precalculate-auto-template.json`](elasticsearch/rum-view-precalculate-auto-template.json)
- [`rum-session-precalculate-auto-template.json`](elasticsearch/rum-session-precalculate-auto-template.json)
