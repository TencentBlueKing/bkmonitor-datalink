# RUM 预计算指标

[目标清单](#目标指标清单)共 **7 组、21 项**，包括 9 个 Gauge 和 12 个 Histogram。[当前实现](#当前实现)已输出其中 19 项，直方图展开后共 43 个时序指标名。

## 目标指标清单

每项指标包含表中专属维度和 17 个公共维度，字段来源见[维度字典](#维度字典)。单位 `1` 表示计数或无量纲，`s` 表示秒，`bytes` 表示字节。备注中的桶名对应[目标直方图桶上界](#目标直方图桶上界)。

|指标组|指标名|中文名|指标类型|计算方式|专属维度|单位|聚合周期|备注|
|---|---|---|---|---|---|---|---|---|
|访问|`page_views`|页面浏览量|Gauge|按页面访问开始时间计入自然分钟，每条 start 均计一次，含重传。|`url_template`|1|1m|可跨分钟求和|
|访问|`minutely_unique_visitors`|分钟独立访客数|Gauge|对该自然分钟内开始的页面访问，按非空用户 ID 去重。|`url_template`|1|1m|跨窗口须按所选时段的访问明细重新去重|
|访问|`hourly_unique_visitors`|小时独立访客数|Gauge|对该自然小时内开始的页面访问，按非空用户 ID 去重。|`url_template`|1|1h|暂缓，当前不计算|
|访问|`daily_unique_visitors`|日独立访客数|Gauge|对该自然日内开始的页面访问，按非空用户 ID 去重。|`url_template`|1|1d|暂缓，当前不计算|
|View 计数|`view_count`|按结果统计的页面访问数|Gauge|首次收到有效 Error Span 时计一次异常，否则在正常结束或超时关窗时计一次成功。|`url_template`、`code_type`|1|1m|每个 View 窗口只计一次|
|Session 计数|`session_count`|按结果统计的会话数|Gauge|首次收到有效 Error Span 时计一次异常，否则在会话结束或超时关窗时计一次成功。|`code_type`|1|1m|同一会话窗口跨页面只计一次|
|JS 异常|`error_count`|错误次数|Gauge|每个自然分钟按错误来源统计 Error Span 数，同一 Span 重传只计一次。|`error_type`、`error_source`、`url_template`|1|1m|—|
|API 请求|`api_request_count`|API 请求次数|Gauge|按请求开始时间归入自然分钟，每个 API 请求计一次。|`url_template`、`target_url_template`、`resource_type`、`http_method`、`code_type`、`code`|1|1m|失败量筛选 `code_type="exception"`|
|API 请求|`api_request_duration_seconds`|API 请求耗时|Histogram|`(span.end_time - span.start_time) / 1000000`|`url_template`、`target_url_template`、`resource_type`、`http_method`、`code_type`、`code`|s|1m|请求与加载耗时|
|API 请求|`api_response_size_bytes`|API 响应体大小（解压后）|Histogram|`attributes.resource.size`|`url_template`、`target_url_template`、`resource_type`、`http_method`、`code_type`、`code`|bytes|1m|API 大小|
|API 请求|`api_transfer_size_bytes`|API 传输大小|Histogram|每次有 `attributes.resource.transfer_size` 的请求记录一个样本。|`url_template`、`target_url_template`、`resource_type`、`http_method`、`code_type`、`code`|bytes|1m|API 大小|
|静态资源|`asset_load_count`|加载次数|Gauge|每个自然分钟统计静态资源加载尝试次数，包含失败的加载。|`url_template`、`target_url_template`、`resource_type`、`code_type`、`code`、`initiator_type`|1|1m|—|
|静态资源|`asset_load_duration_seconds`|加载耗时|Histogram|`(span.end_time - span.start_time) / 1000000`|`url_template`、`target_url_template`、`resource_type`、`code_type`、`code`、`initiator_type`|s|1m|请求与加载耗时|
|静态资源|`asset_response_size_bytes`|资源响应体大小（解压后）|Histogram|`attributes.resource.size`|`url_template`、`target_url_template`、`resource_type`、`code_type`、`code`、`initiator_type`|bytes|1m|静态资源大小|
|静态资源|`asset_transfer_size_bytes`|资源传输大小|Histogram|每次有 `attributes.resource.transfer_size` 的加载记录一个样本。|`url_template`、`target_url_template`、`resource_type`、`code_type`、`code`、`initiator_type`|bytes|1m|静态资源大小|
|页面体验|`view_lcp_seconds`|最大内容绘制（LCP）|Histogram|`web_vitals.lcp / 1000`，同一 `view.id` 取有效样本的最大值。|`url_template`、`loading_type`|s|1m|LCP / FCP|
|页面体验|`view_inp_seconds`|交互到下一帧绘制（INP）|Histogram|`web_vitals.inp / 1000`，同一 `view.id` 取有效样本的最大值。|`url_template`、`loading_type`|s|1m|INP|
|页面体验|`view_cls`|累积布局偏移（CLS）|Histogram|`web_vitals.cls`，同一 `view.id` 取有效样本的最大值。|`url_template`、`loading_type`|1|1m|CLS|
|页面体验|`view_fcp_seconds`|首次内容绘制（FCP）|Histogram|`web_vitals.fcp / 1000`，同一 `view.id` 取有效样本的最大值。|`url_template`、`loading_type`|s|1m|LCP / FCP|
|页面体验|`view_ttfb_seconds`|首字节时间（TTFB）|Histogram|`web_vitals.ttfb / 1000`，同一 `view.id` 取有效样本的最大值。|`url_template`、`loading_type`|s|1m|TTFB|
|页面体验|`view_load_phase_duration_seconds`|页面加载阶段耗时|Histogram|`phase_duration_ms[load_phase] / 1000`|`url_template`、`loading_type`、`load_phase`|s|1m|加载阶段耗时|

### 维度字典

所有指标共享 17 个公共维度。跨组维度和专属维度按指标清单选用。例如 `view_count` 包含页面路径，`session_count` 不包含。两组同名的 `code_type` 分别按访问结果和请求结果判定。来源字段为“—”表示预留字段或由计算得出。

#### 公共维度

|分组|维度字段|中文名|类型|取值说明|来源字段|
|---|---|---|---|---|---|
|公共|`bk_biz_id`|业务 ID|string|—|`bk_biz_id`|
|公共|`app_name`|应用名称|string|—|`app_name`|
|公共|`service_name`|服务名称|string|—|`resource.service.name`|
|公共|`service_version`|应用版本|string|—|`resource.service.version`|
|公共|`env_name`|部署环境|string|—|`resource.deployment.environment.name`|
|公共|`sdk_name`|SDK 名称|string|—|`resource.telemetry.sdk.name`|
|公共|`sdk_version`|SDK 版本|string|—|`resource.telemetry.sdk.version`|
|公共|`sdk_language`|SDK 语言|enum|—|`resource.telemetry.sdk.language`|
|公共|`device_type`|设备类型|enum|—|`resource.device.type`|
|公共|`user_agent_name`|浏览器|string|—|`resource.user_agent.name`|
|公共|`user_agent_version`|浏览器版本|string|—|`resource.user_agent.version`|
|公共|`user_agent_os_name`|操作系统|string|—|`resource.user_agent.os.name`|
|公共|`network_connection_type`|网络连接类型|enum|—|`attributes.network.connection.type`，其次 `attributes.network.connection_type`|
|公共|`network_effective_type`|有效网络质量|string|—|`attributes.network.effective_type`，其次 `attributes.network.effective.type`|
|公共|`user_ext1`|预留扩展维度|string|主字段为空时读取兼容字段|`attributes.user.ext1`，其次 `attributes.user_ext1`|
|公共|`user_ext2`|预留扩展维度|string|主字段为空时读取兼容字段|`attributes.user.ext2`，其次 `attributes.user_ext2`|
|公共|`user_ext3`|预留扩展维度|string|主字段为空时读取兼容字段|`attributes.user.ext3`，其次 `attributes.user_ext3`|

#### 跨组与专属维度

|分组|维度字段|中文名|类型|取值说明|来源字段|
|---|---|---|---|---|---|
|跨组|`url_template`|页面路径|string|访问所在页面的路径模板|`attributes.view.url_template`，其次 `attributes.url_template`|
|View 计数|`code_type`|页面结果|enum|`exception` 表示首次收到有效 Error Span，`success` 表示关窗时无异常。|—|
|Session 计数|`code_type`|会话结果|enum|`exception` 表示首次收到有效 Error Span，计入该事件所在分钟。<br>`success` 表示无 Error Span，计入正常结束或超时关闭的分钟。|—|
|JS 异常|`error_type`|异常类型|string|取主异常事件（`events[].name = exception`）的异常类型。|`events[].attributes.exception.type`|
|JS 异常|`error_source`|错误来源|enum|`window.error` 为 JS 执行错误<br>`unhandledrejection` 为 Promise 错误<br>`resource` 为资源加载错误<br>`console` 为控制台错误，默认关闭采集<br>`custom` 为业务主动上报的错误<br>`csp` 为违反内容安全策略<br>`blank_screen` 为检测到白屏|`attributes.error.source`|
|API 请求、静态资源|`target_url_template`|接口路径|string|请求目标的路径模板|`attributes.url.template`|
|API 请求、静态资源|`resource_type`|资源类型|enum|仅处理 resource Span。`fetch`、`xhr` 且 URL 路径未命中静态后缀时归入 `api`，包括 .json、无后缀或 URL 缺失。其余归入 `static`。只检查路径末段的扩展名，忽略大小写、查询参数和片段。详见[静态后缀清单](#api-与静态资源如何区分)。|`attributes.resource.type`|
|API 请求|`http_method`|HTTP 方法|string|—|`attributes.http.request.method`|
|API 请求、静态资源|`code_type`|返回码类型|enum|`success` 表示 HTTP 状态码为 100–399 且请求正常完成。<br>`exception` 表示状态码为 400–599、客户端无法解析状态码，或因网络错误、超时等未完成请求。<br>`timeout` 为保留值，当前不产生样本。|—|
|API 请求、静态资源|`code`|返回码|string|—|`attributes.http.response.status_code`|
|静态资源|`initiator_type`|发起类型|string|—|`attributes.resource.initiator_type`，其次 `attributes.resource.type`|
|页面体验|`loading_type`|加载类型|string|首次加载或路由切换。|`attributes.view.loading_type`|
|页面体验|`load_phase`|页面加载阶段|enum|仅首次导航，每个阶段每个 View 最多计一次。详见[页面加载阶段](#页面加载阶段)。|`attributes.timing`、`attributes.view`|

#### 页面加载阶段

`view_load_phase_duration_seconds` 仅统计 `loading_type="initial_load"`。下表中 `t` 代表 `attributes.timing`，`v` 代表 `attributes.view`。公式结果为毫秒，除以 1000 后以秒写入直方图。

|load_phase|中文名|耗时公式（ms）|
|---|---|---|
|`prepare`|发起前等待|`t.domain_lookup_start - t.start_time`|
|`dns`|DNS 解析|`t.domain_lookup_end - t.domain_lookup_start`|
|`tcp`|TCP 连接|`t.secure_connection_start - t.connect_start`|
|`tls`|TLS 握手|`t.connect_end - t.secure_connection_start`|
|`first_byte`|等待首字节|`t.response_start - t.request_start`|
|`download`|内容传输|`t.response_end - t.response_start`|
|`dom_parse`|DOM 解析|`t.dom_interactive - t.response_end`|
|`resource_load`|资源加载|`t.load_event_end - t.dom_interactive`|
|`page_stable`|load 事件结束后的稳定耗时|`max(0, v.loading_time - t.load_event_end)`|

- 时间点缺失或倒序时跳过对应阶段。
- 复用连接时，TCP 和 TLS 耗时均为 0。无 TLS 时，连接耗时 `t.connect_end - t.connect_start` 全部计入 TCP。
- `page_stable` 仅限 `loading_type=initial_load`、自动计时（`v.loading_time_source=auto`）、`t.load_event_end > 0` 和 `v.loading_time > 0`。两者均以初始 View 起点为相对基准；`v.loading_time <= t.load_event_end` 时保留 0 耗时样本。该口径不依赖 `t.load_event_start`、`view.started_at` 或 `v.load_event`。缺少必需字段时跳过。每个 View 只取首次有效值。
- 字段口径依据 SDK 文档站当前版本 **0.1.11**：[AI 接入页](https://bk-rum-wiki.vercel.app/ai-setup)、[页面加载时序](https://bk-rum-wiki.vercel.app/reference/span-protocol)、[遥测字段字典](https://bk-rum-wiki.vercel.app/reference/telemetry)。该版本 View 开始时间以 `view.phase=start` Span 时间表达，不上报 `view.started_at`。

### 目标直方图桶上界

每个桶包含等于上界的样本。`+Inf` 覆盖全部有效样本。大小桶中 1 KiB = 1024 B，1 MiB = 1024 KiB。

8 套内置桶统一在 [HistogramBuckets.java](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/HistogramBuckets.java) 维护。调整共享桶会影响引用它的所有指标。若只调整一个指标，需单独定义桶并在 [MetricWindowFunctions.java](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricWindowFunctions.java) 中为该指标选用。上界必须有限且严格递增，`+Inf` 自动补齐。修改时同步更新下表。

|代码常量|桶名|单位|默认上界|
|---|---|---|---|
|`DURATION_SECONDS`|请求与加载耗时|s|0, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, +Inf|
|`API_SIZE_BYTES`|API 大小|bytes|0, 256 B, 512 B, 1 KiB, 2 KiB, 4 KiB, 8 KiB, 16 KiB, 32 KiB, 64 KiB, 128 KiB, 512 KiB, 2 MiB, 8 MiB, 32 MiB, +Inf|
|`ASSET_SIZE_BYTES`|静态资源大小|bytes|0, 1 KiB, 2 KiB, 4 KiB, 8 KiB, 16 KiB, 32 KiB, 64 KiB, 128 KiB, 256 KiB, 512 KiB, 2 MiB, 8 MiB, 32 MiB, 128 MiB, +Inf|
|`PAINT_SECONDS`|LCP / FCP|s|0, 0.5, 1, 1.5, 1.8, 2, 2.5, 3, 3.5, 4, 5, 10, 15, 30, +Inf|
|`INP_SECONDS`|INP|s|0, 0.05, 0.1, 0.15, 0.2, 0.25, 0.3, 0.4, 0.5, 0.75, 1, 2, 5, 10, +Inf|
|`CLS`|CLS|1|0, 0.01, 0.025, 0.05, 0.075, 0.1, 0.15, 0.2, 0.25, 0.3, 0.5, 1, 2, 5, +Inf|
|`TTFB_SECONDS`|TTFB|s|0, 0.05, 0.1, 0.2, 0.3, 0.5, 0.8, 1, 1.5, 1.8, 3, 5, 10, 30, +Inf|
|`LOAD_PHASE_SECONDS`|加载阶段耗时|s|0, 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, +Inf|

## 当前实现

除小时 UV 和日 UV 外，其余 19 项均已输出。ES 快照见[预计算索引字段](Precalculate-index-fields.md)。

### 旧查询切换

- 将 API 查询中的 `http_request_method` 筛选和分组改为 `http_method`。旧数据保留原标签。
- 新旧版本的耗时和传输大小桶边界不同。灰度时使用独立的 `sink.vm.result-table-id` 并按 `result_table_id` 筛选，或写入独立存储。确认新版本已覆盖完整查询区间后再切换分位数查询，避免合并不同桶或重复统计。
- 每个完整资源标签组合、每分钟最多输出 54 个样本（次数 1、耗时 17、响应体大小 18、传输大小 18）。缺失整组有效值时省略该组。

### 已输出的时序指标

每行对应一分钟内同一组标签的统计结果。直方图的三个名称分别表示总和、有效样本数和累计桶。

|统计项|实际指标名|统计口径|
|---|---|---|
|页面浏览量|`page_views`|按页面开始事件统计，单位为次|
|分钟独立访客数|`minutely_unique_visitors`|对同一分钟、同一组 PV 标签下的非空用户 ID 精确去重|
|页面访问结果|`view_count`|按页面和结果分组，计入首个收到的错误或成功关窗所在分钟|
|按结果统计的会话数|`session_count`|每个 Session 窗口一次，按访问结果分组，不带页面路径|
|错误次数|`error_count`|按 Error Span 统计，单位为次|
|API 请求次数|`api_request_count`|所有 API 事件数，含异常|
|API 请求耗时|`api_request_duration_seconds_sum`、`api_request_duration_seconds_count`、`api_request_duration_seconds_bucket`|请求耗时，秒|
|API 响应体大小|`api_response_size_bytes_sum`、`api_response_size_bytes_count`、`api_response_size_bytes_bucket`|解压后大小，字节|
|API 传输大小|`api_transfer_size_bytes_sum`、`api_transfer_size_bytes_count`、`api_transfer_size_bytes_bucket`|传输大小，字节|
|静态资源加载次数|`asset_load_count`|所有静态资源事件数，含异常|
|静态资源加载耗时|`asset_load_duration_seconds_sum`、`asset_load_duration_seconds_count`、`asset_load_duration_seconds_bucket`|加载耗时，秒|
|静态资源响应体大小|`asset_response_size_bytes_sum`、`asset_response_size_bytes_count`、`asset_response_size_bytes_bucket`|解压后大小，字节|
|静态资源传输大小|`asset_transfer_size_bytes_sum`、`asset_transfer_size_bytes_count`、`asset_transfer_size_bytes_bucket`|传输大小，字节|
|最大内容绘制|`view_lcp_seconds_sum`、`view_lcp_seconds_count`、`view_lcp_seconds_bucket`|秒|
|交互到下一帧绘制|`view_inp_seconds_sum`、`view_inp_seconds_count`、`view_inp_seconds_bucket`|秒|
|累积布局偏移|`view_cls_sum`、`view_cls_count`、`view_cls_bucket`|无量纲|
|首次内容绘制|`view_fcp_seconds_sum`、`view_fcp_seconds_count`、`view_fcp_seconds_bucket`|秒|
|首字节时间|`view_ttfb_seconds_sum`、`view_ttfb_seconds_count`、`view_ttfb_seconds_bucket`|秒|
|页面加载阶段耗时|`view_load_phase_duration_seconds_sum`、`view_load_phase_duration_seconds_count`、`view_load_phase_duration_seconds_bucket`|秒，每个 View 每阶段一次|

### 哪些事件会被计入

事件时间必须大于 0，Span 和 `bk_biz_id` 必须存在，`app_name` 去掉首尾空白后不能为空。优先取事件的 `spanType`，为空时读取属性 `span_type`。同一业务和应用内，UV、错误和资源在自然分钟内去重。页面体验先按 View 跨分钟聚合，再归入开始分钟。

|指标|纳入条件|去重范围或键|缺失身份处理|
|---|---|---|---|
|页面访问结果|带有效 `view.id` 的事件|每个 View 窗口一次|跳过缺失或空白的 View ID|
|会话访问结果|带有效 Session ID 的事件|每个 Session 窗口一次|跳过缺失或空白的 Session ID|
|页面浏览量|`view` 且 `view.phase=start`|不去重|跳过缺失或空白的 View ID|
|分钟独立访客数|有效的页面开始事件|`attributes.user.id`|缺失或全空白时只计 PV|
|错误次数|`error`|`trace_id + span_id`|逐条计数，增加 `metrics.error_missing_identity`|
|API 和静态资源|`resource`，仅类型缺失时回退到名称包含 resource|`trace_id + span_id`|逐条计数，增加 `metrics.resource_missing_identity`|

PV 取 start Span 的事件时间和页面维度。后续 update、end 即使跨分钟也不再计数。只收到更新或结束快照时不补算 PV。同一分钟内重复收到 start 也会重复计数。

分钟 UV 和 PV 共用同一个窗口。用户 ID 去掉首尾空白后在分钟窗口内精确去重（`PvUvAggregate`），不截断，也不写入指标标签。分组内只有匿名访问时 UV 为 0，没有访问时不输出样本。

例如同一分钟内，用户 A 两次访问首页、一次访问详情页，另有一次匿名首页访问。首页 PV 为 3、UV 为 1，详情页 PV 和 UV 均为 1。两页合计只有 1 名已识别访客。**跨页面、版本、设备或分钟的 UV 不能直接相加**，须按所选范围从访问明细重新去重。

错误按首个 `name=exception` 事件的 `exception.type` 和 Span 的 `error.source` 分组。支持属性映射和 OTLP KeyValue 列表。缺失字段按空值聚合，写入时省略空标签。一个 Span 含多个异常事件只计一次。类型为 error 的 `browser.resource_error` 只计错误，失败的 resource Span 仍计入资源指标。

不同 Span ID 的真实请求重试分别计数。上述去重无法消除 Sink 重试造成的重复写入。

#### 访问结果的时间归属与可见延迟

每个访问窗口只计一次结果。业务和应用相同的事件，再按以下字段区分。

|指标|分组身份|维度优先来源|结束事件|
|---|---|---|---|
|`view_count`|View ID|页面 start，包含页面路径|`view.phase=end`|
|`session_count`|Session ID，无需 View ID|会话 start 或 rotate，不含页面路径|`session.phase=end`|

判定前未收到开始事件时，取当前事件时间最早的记录。页面开始重传可增加 PV，不重复计访问结果。页面结束不关闭会话。

- **异常**：首次收到有效 Error Span 时立即判为 `exception`，归入该错误的事件分钟。单独的 HTTP 失败不算 Error Span。
- **成功**：无错误时，水位线确认结束或超时后计 `success`。超时取最后活动加 15 分钟与窗口时长上限（默认 4 小时）中较早者。同一 ID 重开窗口后独立计数。

结果按自然分钟汇总，不额外等待迟到宽限期。事件时间不晚于水位线的输入跳过，已输出的结果不再修正。切换旧查询时可按 `code_type` 排除无此标签的历史序列。

例如同一会话的两个页面分别在 10:02 和 10:04 报错。两个页面各计一次异常，会话只在 10:02 计一次异常，样本时间戳为 10:03。

#### 页面体验的时间归属与可见延迟

**聚合粒度为 1 分钟；收到 `view.phase=end` 后等待 1 分钟宽限即输出并清理状态，未收到 `end` 时按 15 分钟空闲超时、最长 30 分钟上限兜底。** 例如 10:00:40 开始、10:00:55 结束的页面，体验样本时间戳为 10:01，水位线推进至 10:02 即可查到结果。PV、分钟 UV、错误和资源照常出数。

- 仅处理带有效 `view.id` 的 view 和 vital Span。按业务、应用和 View ID 隔离。优先使用 `view.phase=start` 开始快照的维度和事件时间；未收到开始快照时，用已观察到的最早归属分钟。
- 同一 View 分别取五项指标的有限非负最大值，支持 SDK 的 `vital.metric`、`vital.value` 和属性中的 `web_vitals.*`。CLS 保留原值，其他指标从毫秒转为秒。缺失项不生成样本。
- [页面加载阶段](#页面加载阶段)按上表读取 View 快照中的 `timing.*` 和 `view.*` 属性。每阶段保留第一个有效结果。连接起止相等表示复用，显式 `secure_connection_start=0` 表示无 TLS，无法区分时跳过。
- 收到 `view.phase=end` 后保留 1 分钟乱序宽限（容忍同批最后到达的 `vital`），到期一次性输出最终样本并清理状态；未收到 `end` 时在最后事件后空闲 15 分钟或距开始分钟满 30 分钟时输出并清理状态，避免长驻 RocksDB 囤积全量 PV 状态。状态清理后不会重写历史状态，超出清理期且不带开始快照的孤立 vital 仍可能按新的分钟计入。
- SDK 0.0.34 本地回放得到 TTFB、FCP、CLS。View 快照缺少导航 `timing.*`，9 个加载阶段均未输出。之后新版 SDK 字段形状的确定性样本经本地 Docker 回放，旧口径得到 `page_stable=0.1 s`；按当前口径期望为 `0.05 s`，尚未用新公式重跑 Docker。单测覆盖了两公式结果不同的情况。没有时间点时不补零；生产接入前须核对字段覆盖率、时间基准和历史写入限制。

#### API 与静态资源如何区分

|原始 `resource.type`|URL 路径|输出 `resource_type`|示例|
|---|---|---|---|
|`fetch` 或 `xhr`|未命中静态后缀，含 URL 缺失|`api`|`/orders/42`、`/config.json`|
|`fetch` 或 `xhr`|命中静态后缀|`static`|`/app.JS?v=2`|
|其他或缺失|任意|`static`|`img` 加载无后缀图片|

分类依次取 `url.template`、`url.path`、`url.full`、`http.url` 中首个非空值，只检查路径末段，忽略大小写、查询参数和片段。静态后缀如下。

```text
js mjs css png jpg jpeg gif svg webp avif ico woff woff2 ttf otf eot mp3 mp4 webm ogg wasm
```

#### 成功与异常如何区分

`code` 取 `http.response.status_code`，`code_type` 按以下顺序判定，两类资源共用。

1. OTel 状态码为 2，或 `outcome.type` 为 `error`、`timeout`，记为 `exception`。OTel 状态码优先取事件状态，缺失时取 Span 状态。
2. 其余事件中，HTTP 状态码能解析为 100～399 的整数，记为 `success`。
3. 其他情况均记为 `exception`，包括状态码缺失或无法解析。

因此 HTTP 200 且上报超时也算异常。仅筛选 HTTP 4xx、5xx 会漏掉这部分事件。

### 聚合维度

PV 和分钟 UV 按 17 个公共标签和页面路径分组。错误增加 2 个错误标签，资源指标增加 5 个资源标签。请求次数可以跨方法、状态码、版本等维度相加。

|范围|标签|
|---|---|
|业务和应用|`bk_biz_id`、`app_name`|
|服务和环境|`service_name`、`service_version`、`env_name`|
|SDK|`sdk_name`、`sdk_version`、`sdk_language`|
|设备和浏览器|`device_type`、`user_agent_name`、`user_agent_version`、`user_agent_os_name`|
|网络|`network_connection_type`、`network_effective_type`|
|用户扩展|`user_ext1`、`user_ext2`、`user_ext3`|
|页面|`url_template`，取 `view.url_template`，其次取 `url_template`|
|页面体验|`loading_type`，仅加载阶段另有 `load_phase`|
|页面结果|`url_template`、`code_type`|
|会话结果|`code_type`，不带页面路径|
|仅错误|`error_type`、`error_source`|
|两类资源共有|`target_url_template`、`resource_type`、`code_type`、`code`|
|仅 API|`http_method`，取 `http.request.method`|
|仅静态资源|`initiator_type`，取 `resource.initiator_type`，其次取 `resource.type`|

按页面看请求用 `url_template`，按接口或资源看用 `target_url_template`。后者只取 `url.template`。即使通过 `url.path` 识别出 API，也可能没有目标模板标签。

拍平时字符串默认截断至 512 字符（`session.max.string.chars`），应用名在此阶段不截断。写入时省略空标签，标签值再受 `sink.vm.max-tag-length` 限制（默认 512）。配置 `sink.vm.result-table-id` 后会附加 `result_table_id`。只有桶带 `le` 标签。

### 时间窗口与样本

- 事件时间从微秒转为毫秒，按自然分钟划分左闭右开窗口。例如 `[10:00:00, 10:01:00)` 的结果标记为 `10:01:00`，恰好在 10:01:00 的事件归下一分钟。
- 水位线推进后输出。默认允许乱序 30 秒（`watermark.out-of-orderness.seconds`），可由 `metrics.watermark.out-of-orderness.seconds` 单独覆盖。窗口关闭后到达的记录不会修正已输出的指标。
- `sink.type=es` 时指标经 Prometheus Remote Write 写入 VictoriaMetrics，时间戳为毫秒。stdout 模式打印样本。没有事件的分组不会补零。

#### 直方图计算

|样本|取值规则|累计桶上界 `le`|
|---|---|---|
|耗时（秒）|优先取 Span 的 `(endTime - startTime) / 1_000_000`，起始时间无效或结束早于开始时回退到事件的 `(endTime - eventTime) / 1_000_000`，仍无效则跳过|[请求与加载耗时](#目标直方图桶上界)|
|响应体大小（字节）|`resource.size` 可解析为有限非负数，含 0|按资源类型选用 [API 大小或静态资源大小](#目标直方图桶上界)|
|传输大小（字节）|`resource.transfer_size` 可解析为有限非负数，含 0|按资源类型选用 [API 大小或静态资源大小](#目标直方图桶上界)|

`_sum` 为有效值之和，`_count` 为有效值数量，`_bucket{le="上界"}` 统计小于等于上界的样本数。桶在同一分钟内按上界累加，`+Inf` 等于该直方图的 `_count`。某项没有有效值时，整组直方图都不输出，事件次数仍保留。

例如同一分钟、同一组标签收到 3 次 API 请求，耗时分别为 50、200、800 毫秒，传输大小分别为 1024 字节、0 字节、缺失。

|结果|值|
|---|---|
|`api_request_count`|3|
|耗时总和、有效数、平均值|1.05 秒、3 次、350 毫秒|
|耗时桶 `le="0.05"`、`le="0.25"`、`le="1"`|1、2、3|
|传输总量、有效数、平均值|1024 字节、2 次、512 字节|

### 查询示例

**每个点都是独立的一分钟统计值。** 跨分钟用 `sum_over_time`，直接使用 `rate` 或 `increase` 会把分钟之间的下降当成计数器重置。以下 PromQL 按业务和应用分组，查询时间应对齐已完成的窗口。

最近 5 分钟 API 请求总数，除以 300 可得该时段平均每秒请求数。

```promql
sum by (bk_biz_id, app_name) (sum_over_time(api_request_count[5m]))
```

最近 5 分钟 API 异常率（%）。有请求但没有异常序列时按 0 计算。

```promql
100 * (
  sum by (bk_biz_id, app_name) (sum_over_time(api_request_count{code_type="exception"}[5m]))
  or
  0 * sum by (bk_biz_id, app_name) (sum_over_time(api_request_count[5m]))
)
/
sum by (bk_biz_id, app_name) (sum_over_time(api_request_count[5m]))
```

最近 5 分钟 API 平均耗时（毫秒）。先合并总耗时和有效样本数，再相除。

```promql
1000 * sum by (bk_biz_id, app_name) (sum_over_time(api_request_duration_seconds_sum[5m]))
/
sum by (bk_biz_id, app_name) (sum_over_time(api_request_duration_seconds_count[5m]))
```

最近 5 分钟静态资源加载 P95（秒）。合并时保留 `le`，分位数由桶估算，超过 60 秒的样本无法进一步区分。

```promql
histogram_quantile(
  0.95,
  sum by (bk_biz_id, app_name, le) (sum_over_time(asset_load_duration_seconds_bucket[5m]))
)
```

### 实现入口

- [作业分支与时间戳](../src/main/java/com/tencent/bk/bkmonitor/rum/RumJobTopology.java)
- [资源识别、分类与样本取值](../src/main/java/com/tencent/bk/bkmonitor/rum/model/MetricInputEvent.java)
- [指标流水线与前置去重](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricsPipeline.java)
- [1 分钟窗口聚合与直方图展开](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/MetricWindowFunctions.java)
- [页面体验聚合与阶段计算](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/ViewExperienceFunction.java)
- [View 和 Session 结果判定](../src/main/java/com/tencent/bk/bkmonitor/rum/metrics/VisitOutcomeFunction.java)
- [VictoriaMetrics 写入](../src/main/java/com/tencent/bk/bkmonitor/rum/sink/victoriametrics/VictoriaMetricsSink.java)
