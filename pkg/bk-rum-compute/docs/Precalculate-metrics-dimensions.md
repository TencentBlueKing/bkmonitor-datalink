# 预计算指标维度对账

2026-12-15 · 对照[指标和维度定义](Precalculate-metrics.md)，PV 按开始计数，View 按结果计数。

**19 项已实现指标的分组字段与定义一致。实际可筛选维度取决于输入。** 完整字段样本的 43 个时序指标名、351 条 Remote Write 记录逐条通过标签校验。SDK 回放发现白屏缺少来源和类型、页面缺少加载阶段所需的导航时间点。小时和日 UV 按计划暂缓。

## 需要处理的差异

|优先级|维度|观察结果与影响|建议|
|---|---|---|---|
|高|`error_source`、`error_type`|回放中 2 次错误只有 1 次带来源和类型。`blank_screen.empty_viewport` 缺少 `error.source` 和主异常事件，错误总数包含它，按 `blank_screen` 筛选会漏掉它。|优先由 SDK 补来源，或确认是否按该 Span 名映射白屏。没有异常类型时不推造类型。|
|高|`load_phase`|模拟首次导航输出全部 9 个阶段。SDK 回放中 View 快照缺少 `timing.*`，包括 `page_stable` 在内的 9 个阶段均无样本。资源的时间点不能代替页面导航。|检查生产首次导航 View 的时间字段及清洗映射，补齐后按阶段对账。|
|待核实|服务、SDK、设备、浏览器|本地 M0 回放文件未携带 `resource` 对象，因此这 10 个维度均无法在该样本中验证实际覆盖率。模拟输入可正常写出。|抽查生产清洗后的消息是否保留 Resource，再按应用统计缺失率。|
|口径差异|`initiator_type`|两个脚本没有 `resource.initiator_type`，都回退到 `resource.type=script`。原始字段缺失和真实上报 script 无法区分。|确认是否接受回退。严格遵循原始来源时应保留缺失。|
|口径差异|`resource_type`|分类优先使用 `url.template`，再取 `url.path`、`url.full`、`http.url`。若模板抹掉后缀，fetch 获取的静态文件可能归为 API。|用线上模板和真实路径对照，确认分类时应优先使用哪一个。|

## 逐项核对

标签数包含 17 个公共维度，按字段齐全时计算。直方图的 `_sum`、`_count` 使用表内标签，`_bucket` 另加 `le`。不计协议字段 `__name__` 和可选的 `result_table_id`。SDK 列仅表示该指标在回放中是否出现，不能据此判断线上覆盖率。

|指标|专属维度|标签数|完整输入|SDK 回放|
|---|---|---:|---|---|
|`page_views`|`url_template`|18|通过|有样本|
|`minutely_unique_visitors`|`url_template`|18|通过|有样本|
|`view_count`|`url_template`、`code_type`|19|通过|有样本|
|`session_count`|`code_type`|18|通过|有样本|
|`error_count`|`error_type`、`error_source`、`url_template`|20|通过|有样本|
|`api_request_count`|`url_template`、`target_url_template`、`resource_type`、`http_method`、`code_type`、`code`|23|通过|有样本|
|`api_request_duration_seconds`|`url_template`、`target_url_template`、`resource_type`、`http_method`、`code_type`、`code`|23|通过|有样本|
|`api_response_size_bytes`|`url_template`、`target_url_template`、`resource_type`、`http_method`、`code_type`、`code`|23|通过|有样本|
|`api_transfer_size_bytes`|`url_template`、`target_url_template`、`resource_type`、`http_method`、`code_type`、`code`|23|通过|有样本|
|`asset_load_count`|`url_template`、`target_url_template`、`resource_type`、`code_type`、`code`、`initiator_type`|23|通过|有样本|
|`asset_load_duration_seconds`|`url_template`、`target_url_template`、`resource_type`、`code_type`、`code`、`initiator_type`|23|通过|有样本|
|`asset_response_size_bytes`|`url_template`、`target_url_template`、`resource_type`、`code_type`、`code`、`initiator_type`|23|通过|有样本|
|`asset_transfer_size_bytes`|`url_template`、`target_url_template`、`resource_type`、`code_type`、`code`、`initiator_type`|23|通过|有样本|
|`view_lcp_seconds`|`url_template`、`loading_type`|19|通过|无样本|
|`view_inp_seconds`|`url_template`、`loading_type`|19|通过|无样本|
|`view_cls`|`url_template`、`loading_type`|19|通过|有样本|
|`view_fcp_seconds`|`url_template`、`loading_type`|19|通过|有样本|
|`view_ttfb_seconds`|`url_template`、`loading_type`|19|通过|有样本|
|`view_load_phase_duration_seconds`|`url_template`、`loading_type`、`load_phase`|20|通过|无样本|

`hourly_unique_visitors` 和 `daily_unique_visitors` 均计划使用 17 个公共维度和 `url_template`，本次未实现、未验收。

## 17 个公共维度

完整输入中每个维度均单独赋值并核对输出。SDK 列表示至少一条回放记录包含该标签。业务 ID 和应用名由 M0 测试补入。

|维度|来源及优先顺序|模拟写入值|SDK 回放|
|---|---|---|---|
|`bk_biz_id`|`bk_biz_id`|`42`|测试补入|
|`app_name`|`app_name`|`demo`|测试补入|
|`service_name`|`resource.service.name`|`svc`|未见|
|`service_version`|`resource.service.version`|`v1`|未见|
|`env_name`|`resource.deployment.environment.name`|`prod`|未见|
|`sdk_name`|`resource.telemetry.sdk.name`|`sdk`|未见|
|`sdk_version`|`resource.telemetry.sdk.version`|`v2`|未见|
|`sdk_language`|`resource.telemetry.sdk.language`|`javascript`|未见|
|`device_type`|`resource.device.type`|`desktop`|未见|
|`user_agent_name`|`resource.user_agent.name`|`Chrome`|未见|
|`user_agent_version`|`resource.user_agent.version`|`v3`|未见|
|`user_agent_os_name`|`resource.user_agent.os.name`|`Linux`|未见|
|`network_connection_type`|`attributes.network.connection.type`，其次 `attributes.network.connection_type`|`wifi`|未见|
|`network_effective_type`|`attributes.network.effective_type`，其次 `attributes.network.effective.type`|`4g`|有值|
|`user_ext1`|预留，实际读取 `attributes.user.ext1`，其次 `attributes.user_ext1`|`x`|未见|
|`user_ext2`|预留，实际读取 `attributes.user.ext2`，其次 `attributes.user_ext2`|`y`|未见|
|`user_ext3`|预留，实际读取 `attributes.user.ext3`，其次 `attributes.user_ext3`|`z`|未见|

## 专属维度的取值与边界

|维度|实现与核对结果|
|---|---|
|`url_template`|优先取 `attributes.view.url_template`，其次取 `attributes.url_template`。Session 不带页面路径。|
|`code_type`（页面）|首次收到错误计 `exception`，否则关窗计 `success`。SDK 回放分别得到 1 次异常和 1 次成功。|
|`code_type`（会话）|首次 Error Span 对应 `exception`，否则按显式结束或超时计 `success`。公共维度优先取判定前首次收到的 session start 或 rotate，缺失时取当前最早事件。|
|`error_type`|取首个名为 `exception` 的事件的 `exception.type`，兼容映射和 OTLP 列表。|
|`error_source`|直接取 `attributes.error.source`，不校验枚举或按 Span 名推断。模拟输入验证了 `window.error`。|
|`target_url_template`|只取 `attributes.url.template`，不从原始 URL 推造。分类时忽略查询串，标签仍保留模板原值。|
|`resource_type`|输出 `api` 或 `static`。验证了 fetch 请求和 xhr 获取大写 .JS 带查询串的分类。静态后缀集合与清单一致。|
|`http_method`|仅 API 取 `attributes.http.request.method`，静态资源即使有值也不分组。|
|`code_type`（资源）|HTTP 100–399 且无 OTel 错误、无 error/timeout 结果时为 success，其余为 exception。无单独 timeout 样本。|
|`code`|取 `attributes.http.response.status_code`，写出字符串。模拟输入核对 200 和 404。|
|`initiator_type`|仅静态资源使用。模拟输入同时给出 xhr 和 script，优先使用发起类型 script。|
|`loading_type`|取 `attributes.view.loading_type`，优先使用开始快照的非空值。页面体验按 View 聚合，公共维度优先取开始快照。|
|`load_phase`|仅 initial_load。已核对 prepare、dns、tcp、tls、first_byte、download、dom_parse、resource_load、page_stable 全部名称。阶段计算条件见[阶段定义](Precalculate-metrics.md#页面加载阶段)。|

同一分钟同一组标签内，`page_views` 逐条计有效 start，含重传。`view_count` 每个 View 窗口只计一次。两者均要求非空 `view.id`。`minutely_unique_visitors` 按非空用户 ID 去重。用户 ID 和 View ID 都不作为输出维度。

## 验证范围

- 本地构造会话开始、页面开始、API、静态资源、错误各一条，经过反序列化、Flink SQL 和 VM Remote Write 编码，解码后按指标清单逐条比对标签集合、公共字段值及专属字段值。桶只核对标签名，阶段核对名称集合。未穷举所有枚举和组合。
- 另回放 [M0 的 18 条输入](Precalculate-metrics-m0.md)。Sink 跳过空值，缺失标签的记录仍可能计入总量。过长值会截断。没有连接生产 Kafka 或 VM，未验证线上入库。
- 代码入口为 [字段提取](../src/main/java/com/tencent/bk/bkmonitor/rum/model/RumMetricEvent.java)、[分组规则](../src/main/java/com/tencent/bk/bkmonitor/rum/process/sql/SqlMetricRule.java)、[体验阶段](../src/main/java/com/tencent/bk/bkmonitor/rum/model/ViewExperience.java)、[页面与会话归属](../src/main/java/com/tencent/bk/bkmonitor/rum/process/sql/VisitOutcome.java)和[写入编码](../src/main/java/com/tencent/bk/bkmonitor/rum/sink/vm/VictoriaMetricsSink.java)。
