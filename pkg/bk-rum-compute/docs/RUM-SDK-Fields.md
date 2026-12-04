# RUM Span 字段参考（新版协议草稿）

本文按新版 [RUM 语义约定](https://bk-rum-wiki.vercel.app/reference/span-protocol)整理字段变化，取代原有 SDK 字段清单。旧版原文保存在[归档基线](archive/RUM-SDK-Fields-v1.md)，逐项对照见[新版协议对照](RUM-Span-Protocol-Comparison.md)。

新版语义页是稳定契约的依据；SDK 当前实际上报什么，以[线上遥测字段字典](https://bk-rum-wiki.vercel.app/reference/telemetry)和发布源码为准。没有在语义页标为稳定的字段，不因旧版曾经列出就自动成为新契约。

## 标记说明

- **[更新]**：字段名、含义或适用范围发生变化。
- **[删除]**：新契约不再要求该字段；不代表已发布 SDK 已停止上报。
- **[新增]**：新契约新增字段或新增适用范围。
- **[未迁移]**：`@blueking/open-telemetry@0.0.34` 发布源码仍按旧字段行为上报。

## 协议边界

SDK 线上仍使用 OTLP/HTTP JSON Trace。`traceId`、`spanId`、`parentSpanId`、`name`、`startTimeUnixNano` 和 `endTimeUnixNano` 属于传输字段。

语义页中的 `trace_id`、`span_id`、`parent_span_id`、`span_name`、`start_time` 和 `end_time` 属于后端归一模型；起止时间单位为微秒。`elapsed_time`、`time`、`app_name`、`bk_biz_id` 等属于后端字段或派生字段，不应写进 SDK Attribute 清单。

## 字段变更

| 标记 | 字段 | 新版约定 | 0.0.34 发布源码 |
|---|---|---|---|
| **[更新]** | `telemetry.sdk.name` | Resource 固定为 `blueking`，不使用 npm 包名。 | 已是 `blueking`。 |
| **[更新/删除]** | `outcome.type` | Session、View、Action、Long Task、Vital 删除；Resource、Error、Custom、WebSocket 保留。 | 仍给这些 Span 写 `outcome.type`。 |
| **[更新]** | `vital.rating` | Vital 结果由该字段供后端推导；沿用 `good`、`needs-improvement`、`poor` 取值。 | 只用内部 `metric.rating` 计算 `outcome.type`，没有序列化 `vital.rating`。 |
| **[删除]** | `outcome.reason` | 不属于新版稳定字段。 | 未发现写入。 |
| **[更新]** | `view.dom_interactive` → `timing.dom_interactive` | 初始加载 View 的导航时序归入 `timing.*`。 | 仍写 `view.dom_interactive`。 |
| **[更新]** | `view.dom_complete` → `timing.dom_complete` | 初始加载 View 的导航时序归入 `timing.*`。 | 仍写 `view.dom_complete`。 |
| **[更新]** | `resource.timing.*` → `timing.*` | Resource 与初始导航共享原始时序命名空间，包括 `worker_matched_router_source`、`worker_final_router_source`。 | Resource 原始时序仍写在 `resource.timing.*`。 |
| **[更新]** | `action.id` → `action.ids` | `action.ids` 表示可关联的多个 Action ID；Resource、Error、Long Task 可携带关联 ID。 | 仍写字符串 `action.id`；重叠 Action 只暴露最近一个。 |
| **[更新/删除]** | `action.name` | 自动点击不再上报；Span 名由 `click` 和 `action.target.name` 生成。手动 Action 保留业务名称。 | 自动点击仍写 `action.name`。 |
| **[更新/删除]** | `long_task.name` | LoAF（`long-animation-frame`）删除该字段；Legacy Long Tasks API 保留。 | LoAF 和 legacy 都写 `long_task.name`。 |
| **[更新/删除]** | `http.request.method` | Fetch/XHR 使用实际请求方法；静态资源不再猜测 `GET`。 | 静态 Resource 仍写 `GET`。 |
| **[更新/删除]** | `server.address`、`server.port` | Resource 不再写，可从 `url.full` 解析；WebSocket 保留。 | Resource 与 WebSocket 都写入。 |
| **[更新/删除]** | WebSocket `url.scheme` | 删除；`network.protocol.name` 固定为 `websocket`。 | 仍同时写 `url.scheme` 和 `network.protocol.name`。 |
| **[新增]** | WebSocket `url.template` | WebSocket 也上报低基数 URL 模板。 | 尚未写入。 |
| **[更新/删除/新增]** | `vital.cls.largest_shift_target`、`vital.cls.largest_shift_value` → `vital.cls.target_selector` | 删除前两个归因字段；新版使用 `target_selector`。 | 未找到 `target_selector` 写入；`vital.cls.load_state` 仍有条件写入路径。 |
| **[删除]** | `vital.lcp.time_to_first_byte` | 当前 SDK 不上报。 | 未发现写入。 |
| **[新增到规范]** | `blank_screen.reason`、`blank_screen.empty_ratio`、`blank_screen.empty_sample_count` | 纳入稳定字段约定。 | 已上报这三个字段；旧版本地文档未列出。 |

新版还把 Resource Timing 和初始导航时序集中到 `timing.*`，包括 `start_time`、`redirect_start/end`、`fetch_start`、`worker_*`、`domain_lookup_start/end`、`connect_*`、`request_start`、`response_start`、`final_response_headers_start`、`response_end`、`unload_event_start/end`、`dom_content_loaded_event_start/end`、`load_event_start/end`、`activation_start`、`dom_interactive`、`dom_complete` 和 `incomplete`。完整条件、单位与字段含义以线上语义页为准。

## 不再列入新版契约的旧字段

以下字段在旧版本地文档中出现，但新版语义页未列为稳定字段，当前遥测字典/0.0.34 发布源码也不支持其作为当前 SDK 输出：

- `session.start_time`
- `session.lifecycle.reason`
- `session.previous_id`
- `device.memory_gib`
- `outcome.reason`

历史数据如仍包含这些字段，应作为历史兼容处理，不应描述为新版 SDK 的必有字段。

## 参考

- [RUM 语义约定](https://bk-rum-wiki.vercel.app/reference/span-protocol)
- [遥测字段字典](https://bk-rum-wiki.vercel.app/reference/telemetry)
- [0.0.34 发布源码快照](../sdk-source/open-telemetry-0.0.34/README.md)
- [v1 旧文档归档](archive/RUM-SDK-Fields-v1.md)
- [新旧字段对照与待确认项](RUM-Span-Protocol-Comparison.md)
