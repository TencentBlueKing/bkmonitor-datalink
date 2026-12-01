# RUM Span 协议新版梳理与旧 SDK 文档对照（草稿）

## 目的与范围

本文对照归档的 [v1 SDK 字段文档](archive/RUM-SDK-Fields-v1.md) 与线上 [RUM 语义约定](https://bk-rum-wiki.vercel.app/reference/span-protocol)，梳理字段语义、兼容变化和后端派生字段。

两份文档的职责不同：旧 SDK 文档记录字段和条件；线上语义约定定义前后端要共同遵循的稳定语义。SDK 当前实际上报什么，应以线上[遥测字段字典](https://bk-rum-wiki.vercel.app/reference/telemetry)为准。字段出现在旧文档或当前代码中，不自动代表它是长期稳定契约。

对照基线：`archive/RUM-SDK-Fields-v1.md` 内容与 `flink-rum` 仓库 2026-09-18 的版本一致。另核对了 2026-11-26 从 npm 获取的 `@blueking/open-telemetry@0.0.34` 发布源码快照（[源码说明](../sdk-source/open-telemetry-0.0.34/README.md)）。本文是协议梳理草稿，不代表新版协议已经发布，也不代表 SDK 已完成迁移。

## 主要结论

1. 新版应拆开描述 **SDK 传输协议** 和 **后端归一后的 Span 模型**。SDK 仍通过 OTLP/HTTP JSON Trace 上报；语义页中的 `trace_id`、`span_name`、`start_time`、`end_time` 等是后端模型字段，其中起止时间转为微秒。`elapsed_time` 由后端计算，不是 SDK Attribute。
2. 新版应表达稳定语义与实际产出的区别，并给字段标明稳定、待废弃、新增/迁移、后端生成等状态。
3. 发布源码确认 `telemetry.sdk.name` 已为 `blueking`，但 `view.dom_interactive` / `view.dom_complete` 仍在 `view.*` 命名空间，且 Session、View、Action、Long Task、Vital 仍带 `outcome.type`。这些实现与语义页的迁移/废弃要求尚未对齐。

## 0.0.34 发布源码核对

- [core/config.ts](../sdk-source/open-telemetry-0.0.34/src/core/config.ts) 将 `telemetry.sdk.name` 写为 `blueking`，并将采样率放在 `session.sample_rate`。
- [schema/attributes.ts](../sdk-source/open-telemetry-0.0.34/src/schema/attributes.ts) 仍定义 `view.dom_interactive` 和 `view.dom_complete`；[plugins/page-view.ts](../sdk-source/open-telemetry-0.0.34/src/plugins/page-view.ts) 使用这些字段，并按 `start`、`update`、`end` 发 View Span、递增 `view.version`。
- [schema/span.ts](../sdk-source/open-telemetry-0.0.34/src/schema/span.ts) 的通用属性构造器会写 `outcome.type`，默认值为 `success`；Session、View、Action、Long Task、Vital 插件均调用该构造器。
- [plugins/web-vitals.ts](../sdk-source/open-telemetry-0.0.34/src/plugins/web-vitals.ts) 用 Web Vitals 内部的 `metric.rating` 计算 `outcome.type`，但输出的 Attribute 包含 `vital.metric`、`vital.value`、`vital.id` 和归因数据，不包含 `vital.rating`。
- 对还原出的 30 个 SDK TypeScript 文件检索，未发现 `session.start_time`、`session.lifecycle.reason`、`session.previous_id`、`device.memory_gib` 或 `outcome.reason` 的定义/写入。此结论只覆盖该 npm 发布包中的 SDK 源码。

## 字段级变更清单

标记以“新版语义约定相对旧版 SDK 文档”的差异为准：**[删除]** 表示新契约不再要求该字段，不代表 0.0.34 已停止上报；**[更新]** 表示字段名、含义或适用范围改变；**[新增]** 表示新契约新增字段或覆盖范围。当前发布源码是否已迁移见最后一列。

| 变更标记 | 字段 | 旧版文档 | 新语义约定 | 0.0.34 源码状态 |
|---|---|---|---|---|
| **[更新]** | `telemetry.sdk.name` | `@blueking/open-telemetry` | 固定为 `blueking` | 已是 `blueking`。 |
| **[更新]** | `view.dom_interactive` | View 字段 | 改为 `timing.dom_interactive` | 仍写旧字段。 |
| **[更新]** | `view.dom_complete` | View 字段 | 改为 `timing.dom_complete` | 仍写旧字段。 |
| **[更新]** | `resource.timing.*` | 旧 SDK 源码以此命名 Resource 原始时序 | 原始时序归入共享 `timing.*`；其中 `resource.timing.worker_matched_router_source`、`resource.timing.worker_final_router_source` 明确迁移到对应 `timing.*` | 仍写 `resource.timing.*`，待迁移。 |
| **[更新]** | `action.id` → `action.ids` | 旧文档公共字段表写 `string[]`，Action 表写 `string` | 改为 `action.ids`，表示可关联的多个 Action ID | 仍写字符串 `action.id`；重叠时只暴露最近一个。 |
| **[更新/删除]** | `action.name` | 自动点击和手动 Action 都有 | 自动点击删除该字段，Span 名由 `click` 与 `action.target.name` 生成；手动 Action 保留业务名 | 自动 click 仍写 `action.name`。 |
| **[更新/删除]** | `long_task.name` | 长任务字段 | LoAF（`long-animation-frame`）删除；Legacy Long Tasks API 保留 | 仍对 LoAF 和 legacy 都写 `long_task.name`。 |
| **[更新/删除]** | `outcome.type` | 所有 RUM Span 都有 | Session、View、Action、Long Task、Vital 删除；Resource、Error、Custom、WebSocket 保留。Vital 结果由 `vital.rating` 推导 | 仍给上述类型写 `outcome.type`；内部 rating 未作为 Attribute 上报。 |
| **[删除]** | `outcome.reason` | 列出 network、HTTP 状态、blank screen、CSP 等原因 | 新稳定语义未定义 | 发布源码未发现该字段写入。 |
| **[删除]** | `session.start_time`、`session.lifecycle.reason`、`session.previous_id` | Session 字段 | 新语义未列为稳定字段 | 发布源码未发现写入。 |
| **[删除]** | `device.memory_gib` | Resource 字段 | 新语义未列为稳定字段 | 发布源码未发现写入。 |
| **[更新]** | `http.request.method` | 文档限定 Fetch/XHR | 静态资源不再使用 Resource Timing 猜测的 `GET`；保留 Fetch/XHR 实际方法 | 仍给静态 Resource 写 `GET`。 |
| **[更新/删除]** | `server.address`、`server.port` | Resource 和 WebSocket 可按 URL 解析 | Resource 删除，可从 `url.full` 解析；WebSocket 保留 | Resource 与 WebSocket 当前都写入。 |
| **[更新/删除]** | `url.scheme`、`network.protocol.name` | WebSocket 有 `url.scheme`，`network.protocol.name=websocket` | WebSocket 删除 `url.scheme`；协议字段固定为 `websocket` | WebSocket 仍写两个字段。 |
| **[新增]** | WebSocket 的 `url.template` | 旧文档仅列 Resource 的 Fetch/XHR | WebSocket 也上报 `url.template` | WebSocket 尚未写入 `url.template`。 |
| **[更新/删除/新增]** | `vital.cls.largest_shift_target/value`、`vital.cls.target_selector` | 旧文档列前两个归因字段 | 前两个删除；新语义定义 `vital.cls.target_selector` | 未找到 `target_selector` 写入；`vital.cls.load_state` 仍有条件写入路径。 |
| **[删除]** | `vital.lcp.time_to_first_byte` | 列为 LCP 归因字段 | 当前 SDK 不上报 | 未找到该字段写入。 |
| **[更新]** | `vital.rating` | 旧版已列为必有，并用于映射 `outcome.type` | Vital 后端推导结果所需字段；应保留并明确枚举 | 0.0.34 仅使用内部 `metric.rating`，没有序列化该 Attribute。 |
| **[新增到规范]** | `blank_screen.reason`、`blank_screen.empty_ratio`、`blank_screen.empty_sample_count` | 旧 SDK 字段文档未列出 | 新语义约定这些白屏字段 | 0.0.34 已写出这三个字段。 |

新语义页将 Resource 与初始导航的原始时序集中到 `timing.*`：`start_time`、`redirect_start`、`redirect_end`、`fetch_start`、`worker_start`、`worker_router_evaluation_start`、`worker_cache_lookup_start`、`domain_lookup_start`、`domain_lookup_end`、`connect_start`、`secure_connection_start`、`connect_end`、`request_start`、`response_start`、`final_response_headers_start`、`response_end`、`unload_event_start/end`、`dom_content_loaded_event_start/end`、`load_event_start/end`、`activation_start`、`dom_interactive`、`dom_complete`、`worker_matched_router_source`、`worker_final_router_source`、`incomplete`。这组字段在文档中标为 **[更新]**（旧 `resource.timing.*` 归并到 `timing.*`）；0.0.34 源码仍使用旧命名空间，导航专属字段也未全部从旧 View 字段中拆出。

以下字段名变化属于**后端归一模型**，不是 SDK OTLP wire 字段改名：`traceId` → `trace_id`、`spanId` → `span_id`、`parentSpanId` → `parent_span_id`、OTLP `name` → `span_name`、`startTimeUnixNano` / `endTimeUnixNano` → 微秒 `start_time` / `end_time`。`elapsed_time`、`time`、`app_name`、`bk_biz_id` 等也应放在后端模型章节说明。

## 旧文档与新语义约定对照

| 主题 | 旧 SDK 文档 | 新语义约定 | 新版文档建议 |
|---|---|---|---|
| 文档职责 | 汇总 SDK Span Envelope、Resource、Attribute 和各类 Span 字段，部分字段标成“当前 SDK 不会产生”。 | 明确区分 SDK 实际字段字典与前后端稳定语义契约。 | 保留字段字典作为实现参考；单独维护协议语义及字段状态。 |
| 传输与归一模型 | 顶层列 `traceId`、`spanId`、`name`、`startTimeUnixNano`、`endTimeUnixNano` 等 OTLP 字段。 | 仍以 OTLP/HTTP JSON Trace 传输；同时列出后端归一模型，如 `trace_id`、`span_name`、`start_time`、`end_time`。后端时间单位为微秒，传输时间是纳秒十进制字符串。 | 分成“线上传输结构”和“后端归一字段”两节，写明转换边界和单位，避免把后端字段误当 SDK wire 字段。 |
| Span 名称 | 旧文档以 SDK Span 名称（如 `browser.view`、`browser.resource`）为主。 | 增加低基数 `span_name` 生成规则；名称不得包含 ID、完整 URL、错误消息、时间戳或数值。 | 明确区分 OTLP `name` 与后端 `span_name`；给出各 `span_type` 的稳定命名规则。 |
| SDK 身份 | `telemetry.sdk.name` 固定为 `@blueking/open-telemetry`。 | 当前浏览器 SDK 的 `resource.telemetry.sdk.name` 固定为 `blueking`，明确不使用 npm 包名。 | 以 `blueking` 作为当前契约值；旧值作为历史兼容值说明。 |
| View 时间字段 | `view.dom_interactive`、`view.dom_complete` 位于 View 字段组。 | 两字段迁移到 `timing.dom_interactive`、`timing.dom_complete`；仅初始加载 View 上报。 | 给出旧名到新名的映射、适用 View 阶段及历史数据读取策略。 |
| View 路径模板 | 列出 `view.url_template`，但没有说明数字 ID、UUID 等路径段的默认归一规则。 | 默认将数字 ID、UUID、长十六进制段归一为 `:id`，并允许 `tracking.view.getUrlTemplate` 自定义。 | 补充低基数目标、默认规则、定制入口和 URL 脱敏边界。 |
| Action 名称 | 将 `action.name` 作为可读动作名称。 | 自动点击的名称由 `click` 和 `action.target.name` 生成；`action.name` 仅保留手动 Action 的业务名。 | 区分自动与手动 Action，注明自动 Action 的旧字段兼容和废弃规则。 |
| 通用结果字段 | `outcome.type` 覆盖所有 SDK 原生 RUM Span；另列 `outcome.reason` 及其取值。 | `outcome.type` 标为 Session、View、Action、Long Task、Vital 待废弃，保留给 Resource、Error、Custom、WebSocket；Vital 可按 `vital.rating` 由后端推导结果；`outcome.reason` 未列入稳定字段。 | 明确 Vital 的 `vital.rating` 是 SDK 上报字段并规定枚举；`outcome.reason` 不应继续列为稳定 SDK 字段，除非实现方确认恢复。 |
| Session 与设备字段 | 列出 `session.start_time`、`session.lifecycle.reason`、`session.previous_id`、`device.memory_gib`。 | 新语义页未将这些字段列入稳定字段；当前遥测字段字典将它们列为 SDK 不产生。 | 将其标为旧字段/非当前 SDK 输出；区分历史数据保留与新数据停止写入。 |
| 后端派生字段 | 说明 `session.duration`、`view.duration` 和各类计数由后端计算。 | 明确 `elapsed_time`、会话/视图聚合及计数属于后端生成或聚合。 | 单独列“后端派生字段”，给出来源公式，不放入 SDK 上报字段表。 |
| Link 与 Event | 旧文档列出 Link 的 `format`、`injected`、原始 Header 名及 ID/flags，并列出 Exception、Long Task Events。 | 新语义页要求异常 Event 名固定为 `exception`，Link 重点说明关联 Trace/Span ID。 | 明确稳定契约覆盖的 Link 字段和 Event 名；额外调试元数据是否保留为非稳定字段需确认。 |

## 建议的新文档结构

1. **协议目标与版本**：适用 SDK、协议版本、稳定性状态和兼容原则。
2. **数据流边界**：OTLP/HTTP JSON 线上结构、网关接收结构、后端归一模型及单位转换。
3. **公共字段**：Span ID、Resource、Status、Event、Link、Attribute；每个字段注明来源、类型、条件、单位和状态。
4. **Span 类型与生命周期**：Session、View、Resource、Error、Vital、Action、Long Task、WebSocket、Custom 的生成时机和字段约束。
5. **字段迁移表**：旧字段、新字段、生效版本、读兼容期、停写版本和历史数据处理方式。
6. **后端派生字段**：派生公式、更新时间点和是否可从原始 Span 重算。
7. **隐私与扩展字段**：脱敏、低基数、保留字段、第三方 Instrumentation 和自定义 Attribute 限制。

建议字段状态至少区分：稳定契约、当前实现但未承诺、待废弃、已迁移/新增、后端派生。状态表示语义承诺，不能只由“某版本 SDK 曾经上报”推断。

## 发布前待确认

### 1. Vital 后端推导依赖字段

这两条规则可以并存：Vital 不上报 `outcome.type`，后端从 `vital.rating` 推导结果。需要保证新协议中的 `vital.rating` 确实由 SDK 作为 Attribute 上报，并定义其枚举和值缺失时的处理方式。0.0.34 源码目前用内部 `metric.rating` 计算并上报 `outcome.type`，没有序列化 `vital.rating`，因此这是新版 SDK 与后端之间的迁移依赖。

### 2. 线上模型与 OTLP wire 的边界

`start_time` / `end_time` 是后端微秒字段；SDK 传输仍是 `startTimeUnixNano` / `endTimeUnixNano`。新版需说明归一发生在哪一层，以及消费者应依赖哪个模型。`elapsed_time` 同样应标为后端派生字段。

### 3. 旧字段的停止写入与历史兼容

旧文档列出的 `session.start_time`、`session.lifecycle.reason`、`session.previous_id`、`device.memory_gib` 和 `outcome.reason`，与当前线上遥测字典及 0.0.34 发布源码不一致。需要确认何时从旧文档删除、是否仍允许历史数据读取、后端是否继续接受这些字段。

### 4. Link 的稳定字段范围

旧文档列出 `format`、`injected` 和原始 Header 名；新语义页主要承诺 Link 的 Trace/Span 关联字段。需要决定 Link Attributes 是稳定协议的一部分、仅为诊断扩展，还是应从 SDK 当前字典中移除。

## 参考

- [线上 RUM 语义约定](https://bk-rum-wiki.vercel.app/reference/span-protocol)
- [线上遥测字段字典](https://bk-rum-wiki.vercel.app/reference/telemetry)（当前 SDK 实现参考；页面显示最后更新于 2026-10-22）
- [0.0.34 发布源码快照](../sdk-source/open-telemetry-0.0.34/README.md)（由 npm 包 source map 还原，不含 Git 历史和测试目录）
- 仓库旧版基线：[RUM-SDK-Fields-v1.md](archive/RUM-SDK-Fields-v1.md)
