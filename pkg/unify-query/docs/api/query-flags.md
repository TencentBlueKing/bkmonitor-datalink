# 请求级 Query Flags

所有公共查询、检查和 API 网关代理入口统一支持以下 Header，无需修改原有请求体：

```http
X-Bk-Query-Flags: {"metric_rollup_query":true,"doris_direct_query":false}
```

所有字段均为可选布尔值。未传 Header、空 Header、空对象或未传该字段时使用服务默认配置。显式 `true/false` 覆盖默认值。未知字段忽略，非法 JSON、非对象或已知字段类型错误返回 HTTP 400。字段值为 `null` 与未传相同。

```yaml
query:
  flags:
    vm_direct_query: false
    doris_direct_query: false
    metric_rollup_query: false
```

三个开关默认均为 `false`。有效值在公共 middleware 中固定，派生 context 和子查询继承，不受请求中途配置变化影响。内部调用可以使用 `metadata.WithQueryFlags` 固定有效值。

## VM 直查

`query.flags.vm_direct_query` 决定请求未指定该字段时的默认行为。实例默认关闭时，可用 `X-Bk-Query-Flags: {"vm_direct_query":true}` 单次尝试直查。实例开启后，未指定该字段的请求默认尝试直查，显式传入 `X-Bk-Query-Flags: {"vm_direct_query":false}` 可让本次查询走 BKBase。滚动会话按有效开关隔离。

范围、瞬时、series、labels 和 label values 复用已有 RT 与过滤条件。根据租户和集群名读取 Redis storage 的 `vm_query`。显式集群优先，否则优先请求业务，再按业务 ID 字符串升序，同业务或均无业务时使用首个 RT。显式集群使用 select_host，其余优先 common_select_host。策略来源可覆盖为 strategy_select_host，仅当请求带有 start 且距当前时间严格超过历史阈值时，非空的 history_select_host 才覆盖上述选择。一次查询只发送到一个入口。

灰度前请确认 `storage.source` 已设为 `redis`，且目标租户和集群的存储快照包含 `vm_query`。默认的 `consul` 来源不加载该字段，查询会继续走 BKBase。

当前直查通过 HTTP 访问 VM，使用存储配置中的用户名和密码进行 BasicAuth 认证。开启前请确认链路可信，且查询入口接受这组凭据。若入口仅支持 HTTPS，请勿开启直查。

灰度前将 unify-query 的 `VM_HISTORY_START_THRESHOLD` 与 BKBase QueryEngine 的实际部署值对齐。单位为秒，未设置或无法解析为有符号 64 位整数时使用 86400。QueryEngine Helm 默认通过 `vmHistoryStartThreshold` 注入 7200，使用该值时，恰好 7200 秒仍按常规或策略入口查询，7201 秒才切换至历史入口。

v1beta3 TimeGraph 关系和拓扑查询（含瞬时、范围及代理入口）沿用上述规则。监控侧控制访问权限，直查保留 RT 过滤条件和 VM 原生 `isPartial`。VM 不提供 BKBase 的逐 RT 错误，需要该诊断时请显式设置 `vm_direct_query` 为 `false`。

Metadata 可在同租户的 storage 快照中提供 `vm_query.coverage_by_host`，例如 `{"read.example.com":["s1","s2"],"history.example.com":["s1"]}`。同租户同域的存储列表由 Metadata 合并。直查仅按本次选中的 host 精确读取本地列表。如果请求涉及 s1 和 s2，选中 history.example.com 时会记录 `vm_storage_coverage_mismatch:s2`，TimeGraph 将其计入 partial，普通查询的 partial 仍取决于 VM 原生结果。

旧快照缺少覆盖字段、同步获取失败未提供列表、覆盖字段解析失败、host 未命中或列表为空时，按覆盖未知处理，不报告缺失。覆盖信息仅用于诊断，不额外访问远端，不改变选路，也不触发 BKBase 回退。旧快照若连 `vm_query` 都没有，仍按原逻辑走 BKBase。

缺失路由、入口或不能展开为限定 RT 的选择器时，记录 vm-fallback 并走 BKBase。原生 VM 请求发出后直接返回结果或错误。

## 指标汇总自动选表

对同一条时序查询，可分别发送以下请求头做灰度对账。

- 对照组使用 `X-Bk-Query-Flags: {"metric_rollup_query":false}`，跳过汇总候选，沿用原表查询。
- 灰度组使用 `X-Bk-Query-Flags: {"metric_rollup_query":true}`，按原表已发布的规则自动选择 VM 或 Doris 汇总表。指标、维度、聚合函数或时间范围不匹配时仍走原表。

该开关同时控制普通汇总与 Counter 增量汇总。不影响显式指定表的直接访问。已有自动分流的环境升级时，如需保留原行为，请设置 `query.flags.metric_rollup_query: true`，再按请求关闭进行对照。

注册候选不会自动打开查询开关。调用方可以在预计算运行一周并完成对账后再开启，无需更改路由。候选中的 `retention_days` 来自 Doris 表的静态保留天数，UQ 按 UTC+8 日分区判断历史范围。已命中 Doris 的查询即使返回空数据或报错，也不会重新查询 VM。

## Doris 后端选择

选中 Doris 表后，`doris_direct_query` 独立决定查询后端。

| 目标配置 | true | false |
|---|---|---|
| 物理表与 BKBase table ID 都存在 | Doris | BKBase |
| 只有物理表 | Doris | Doris |
| 只有 BKBase table ID | BKBase | BKBase |
| 都不存在 | 配置缺失错误 | 配置缺失错误 |

`metadata.SelectDorisQueryBackend` 实现上述规则。该 flag 只影响 Doris 查询偏好，不影响 ES、VM、InfluxDB 或 BKBase 的其他存储。执行失败不能作为缺少配置自动换后端。

## 物理表路由

在 Redis 的 result_table_detail 或 storage_cluster_records 上配置，不能通过请求体 tsdb_map 指定：

```json
{
  "storage_id": "101",
  "storage_type": "bk_sql",
  "cluster_name": "doris-a",
  "db": "1001_logs",
  "measurement": "doris",
  "physical_tables": {
    "main": {
      "database": "logs",
      "table": "app_log_v2",
      "analyzed_fields": ["log"]
    }
  }
}
```

当前表和历史记录中的 `physical_tables.main` 均接受 `"logs.events"` 字符串，也接受上例中的对象。字符串只提供库名和表名。

Redis 原始路由的 storage_id 保持原来的整数类型；上面的示例是查询侧 TsDBV2 格式。db 继续保存 BKBase table ID，不能改成物理表名。历史记录各自携带当时的 physical_tables；没有历史物理配置时不会借用当前表，继续走该记录的 BKBase ID。同集群换表通过真实库表区分，不再只按 BKBase RT 去重。

直查对每张物理表执行 `DESC` 后，在同一连接上执行一次 `SHOW INDEX FROM`。只有倒排索引配置了非空且非 `none` 的 `parser`，对应字段才标记为分词。列名按完整名称匹配，忽略大小写。VARIANT 容器上的索引只标记容器本身，展开的子列不会继承该标记。查询成功但没有分词索引时，以物理表为准。

账号需能查看索引属性。trace 中的 `doris-index-duration-ms` 记录索引查询耗时。索引查询失败或结果不提供 `Properties` 列时，回退到该物理表路由中的 `analyzed_fields`，并在 trace 标记 `doris-index-fallback=true`。未配置该列表时按非分词处理。

storage_id 对应现有存储配置中的 address、username、password。address 支持 `host:9030` 和配置下发的 `http://host:9030`，两者均使用 Doris FE 的 MySQL 协议端口，账号需要查询及字段描述权限。客户端按集群复用连接池；配置变化时替换旧连接池，凭据不进入路由或 trace。会话时区按现有平台默认口径使用 `+08:00`。

## 实现与兼容范围

公共查询计划根据 flag 和目标配置记录 QueryBackend，实例工厂仅创建已选定的执行器。未传 Header 时默认 false，两种配置都存在则仍走 BKBase；只有物理表配置时按配置回退规则走 Doris。执行失败不会自动重试 BKBase。

Doris 执行器通过 MySQL 协议执行，复用 bksql.Instance 的过滤、聚合、SQL parser、UNION ALL、字段别名、明细和时序结果格式化。原生路径使用分别引用的 database/table 和同连接的 `SET describe_extend_variant_column = true; DESC ...`，并适配结果类型、列顺序和 schema。minuteN 虚拟字段转换为 BKBase 同口径的 FROM_UNIXTIME 表达式；物理表缺少平台日期辅助列时不追加这些条件。JSON/VARIANT 保持字符串中间表示，NULL 保持 nil，BIGINT 不先转换成 float64。

现有日期、分段边界和跨集群执行逻辑保持不变；本次没有实现新的跨集群 DISTINCT、分位数归并，也没有把写入切换时间重新定义为事件时间覆盖范围。

## 分页与检查

SearchAfter 返回的 ResultTableOption 记录所选后端，后续页沿用该后端；物理库表仍从授权路由读取，不接受客户端游标携带任意物理目标。直查的 TableUUID 包含物理库表，隔离同集群历史表游标；BKBase 路径的普通单表与已合并查询保持原有 TableUUID 不变，仅当最终查询计划中同一基础键对应多个独立 BKBase 目标（或续页已携带隔离键）时追加 DB 隔离游标，有歧义的旧游标明确报错。继续分页应完整回传 result_table_options。 跨 RT 合并查询在分组前恢复主表游标对应的成员后端，因此切换 Header 不会拆分原合并查询；没有后端标记的旧游标按 BKBase 处理。

滚动下载的会话标识在有效 flag 为 true 时加入标记，默认 false 保留旧标识；切换 Header 会启动另一会话，不混用两种后端的已有偏移。连续下载需保持 Header 和目标路由不变。路由变化期间的跨请求快照一致性不在本阶段保证范围内。

检查接口返回直查的 query_backend 与物理目标；已有非 VM 请求体预览能力仍按原实现返回，不新增一次真实数据执行。字段和标签接口通过公共计划复用相同选路规则。

## 验证

单元与集成测试覆盖默认 BKBase、Header 开启、物理配置缺失回退、同集群历史表区分与 UNION、历史段不继承当前物理表、SearchAfter 后端延续、msgpack 路由往返、原生 SQL 生成、类型/schema 转换及失败传播。数据库执行使用 sqlmock 验证；尚需在部署环境使用真实 Doris 完成连接、版本与字段展开能力的验收。
