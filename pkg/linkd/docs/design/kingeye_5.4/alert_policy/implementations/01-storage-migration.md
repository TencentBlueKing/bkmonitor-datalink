---
title: KAC 声明式策略存储与 5.3 升级
module: kac
updated: 2026-12-01
---

# KAC 声明式策略存储与 5.3 升级

5.4 建议把五类策略放进一张 KAC 主表 `kac_alert_policy`，每行的完整 `document` 是可编辑正文。管理页面查租户、空间、名称、启停和修改记录时走索引；告警到达时，Linkd 直接用已加载的 Release 裁决。单表会影响配置列表、历史查询和发布的成本，告警吞吐不等于 KAC 表的查询量。

| 页面要管的策略 | 5.3 真正写到哪里 | 5.4 放哪一类，Linkd 如何选择 |
| --- | --- | --- |
| 丰富 | `alarm_collect_alarmenrich`，由 `alarm_collect_alarmsource.alarm_enrich_id` 关联 | AlertEnrichPolicy 按租户、来源选一份；先 CMDB，再常规，同组按配置顺序叠加 |
| 抑制 | `alarm_converge_alarmconvergence.scheme` 的 clip | AlertSuppressionPolicy 在去重后按策略更新时间倒序，只执行首条命中 |
| 屏蔽 | `alarm_shield_alarmshield` 的 time_shield | AlertShieldPolicy 按策略更新时间倒序，只执行首条命中 |
| 收敛 | 旧屏蔽的 rely_shield 与旧抑制的 aggregation（注：5.3 已下掉告警合并入口，物理表 `alarm_merge` 仅做空表核对后直接退役） | AlertConvergencePolicy 按更新时间倒序，同时间依次比较自定义依赖、CMDB 依赖、关联聚合，再按策略 ID 升序；已匹配却未能绑定主告警时继续尝试，直至收敛成功 |
| 处理 | `alarm_execute_alarmexecute`，另有分派对象、通知场景模板两张关系表 | AlertHandlePolicy 按 priority 小值优先，同值依次选择自动关闭、自愈、转工单、分派。同权同动作沿用已有更新时间倒序；再并列及同策略多条规则的取舍见[处置仲裁](05-handle.md) |

已确认升级迁移以**配置无损迁移**为主、接受 5.3 → 5.4 的已知产品语义变化。时间屏蔽的有效时段/原因/标签、抑制防抖（已对齐 `1..10000` 与 `<= 30 天`）、自定义依赖模板拼接及 CMDB 多关系均有直接等价去向；仍待产品确认的差异主要是旧依赖屏蔽的前后双窗口与原因/标签去向（见 [08-decisions.md](08-decisions.md) D08），另有丰富的多跳查询与处理策略的多级升级/场景模板需按实际配置核对。详见[逐表逐字段去向](01-legacy-mapping.md)。

## 哪些字段放正文，哪些建列

| 物理存法 | 完整策略如何读写 | 代价与决策 |
| --- | --- | --- |
| **本设计：完整 document + 索引列** | 一次读出即可导出完整 AST、生成快照及编译发布。只让 Policy Service 写正文；可用普通列保存 name、scope 等投影，与正文同事务生成；也可把固定 JSON 路径做成可索引的数据库生成列 | 普通投影列要防止独立 UPDATE 导致漂移，逐行可重算对账。生成列由数据库直接从正文得出，省掉同步逻辑，但要实测数据库/Django 版本、JSON 解包类型、排序规则、联合索引及 DDL 成本。并非所有字段都重复：租户、审计时间、软删除、数据库行键和发布状态不属于业务 AST |
| **备选：顶层字段归列 + 仅规则/嵌套配置存 JSON** | name、enabled、scope 等只在列里存一次，写入路径清楚。导出、快照、哈希、复现均需同一组装器按 schema 拼回完整 Envelope，保留可选字段缺省与显式空值 | 列更新及按列过滤自然，也可维持一个逻辑真源；代价是新的顶层规范字段会牵连 DDL、组装器与旧快照解码。它改变了“完整 AST JSONField 为唯一配置真源”的已定约束，须先修改该决策才可采用 |

也可以逐个顶层字段建五列：`api_version`、`kind` 两列存标量，`metadata`、`scope`、`spec` 三列用原生 `models.JSONField`。这样 `kind` 只存一次，`metadata` 中新增可选键通常也无需改表；按 ID 精确查、按名称或空间过滤，仍要给对应 JSON 路径建索引或建立投影。历史、导出和发布共用一个按 schema 拼回五个字段的函数，就能避免生成三种不同的文档。这种建表法在技术上可行。

**已拍板结论**：本版锁定采用**完整 `document`（`models.JSONField`）+ 同事务派生的外层索引列**（禁止绕过 `document` 单独改写外层索引列），使保存、快照、导出、回滚和编译消费同一份完整 AST。普通投影列与数据库生成列属于具体实现优化选择，待实测常用查询后决定。

## 主表与写事务

下表是拟建的 Django 模型 `AlertPolicy`（`kac_alert_policy`），仓库尚未建表。五种 kind 共表。源归属与空间归属二选一。受管代码从规范化正文提取索引值，页面、导入、批量启停、模板改绑都经同一个 Policy Service。查询列不接受单独修改。事务内根据旧 revision 加锁比较，生成新 document 和投影，同步写修订。迁移使用历史模型或无信号的受控写入，避免触发旧快照、IAM 授权、缓存重建或通知。

| 字段 | Django 类型 | 数据与使用约定 |
| --- | --- | --- |
| id | BigAutoField，PK | 内部行键，分页及本地关联使用。HTTP/IAM、运行及审计引用使用业务身份 |
| bk_tenant_id | CharField(128)，必填 | 从可信 Web 请求取得，后台显式传递。写入、查询和恢复都使用同一租户 |
| kind、policy_id | CharField、CharField | 正文 kind 和 metadata.id 的精确值。业务唯一键为三元组 (bk_tenant_id, kind, policy_id)，软删除后也保留身份。policy_id 索引应容纳旧 CharField(80)、UUID/ULID 和契约允许的 slug。与旧 80 字符外部引用、索引字节及实际 slug 合同核对物理列宽，不按某个内部列长度另加业务限制 |
| document | **models.JSONField**，非空 | 存规范化的 apiVersion、kind、metadata、scope、spec（含有序 rules）。不存 UI 编号、tests、编译路径、在线计数或外部执行结果 |
| name、enabled | CharField、BooleanField | 对应 metadata.name、metadata.enabled。按 kind 应用 L1 名称规则。旧名超长、去空白后重名先列差异，不裁剪 |
| space_code、source_id | CharField(128, null=True)、CharField(null=True) | 空间类填 scope.space；丰富类填 scope.source（KAC 来源标识，旧表 ID 长 80）。来源父空间从同租户来源/接入资产取，源转属后按真实归属鉴权 |
| priority、action | SmallIntegerField(null=True)、CharField(null=True) | 仅处理策略取 spec.priority、主动作 then.action。索引/列表展示可直接读取；其他 kind 留 SQL NULL |
| revision | PositiveBigIntegerField | 本地修订从 1 单调增加。上线导入若 document 与基线均相同则不再增版。停用、启用、删除、恢复发布旧内容均留下新修订 |
| created_at/by、updated_at/by | DateTimeField / CharField | 使用本模块 TimeInfo / MaintainerInfo 的语义。配置排序沿用源 updated_at 含时区与实际精度，迁入时间单独记入迁移账目；发布、重试和回执不刷新业务修改时间 |
| deleted_at、deleted_by | DateTimeField(null=True)、CharField(null=True) | 有效性以 deleted_at 判定。软删除保存最后正文和删除修订。普通列表隐藏删除项；历史查询根据请求租户和可见资源范围判断，见下文 |
| live | 可空 SmallIntegerField，事务内派生 | 未删除为 1，软删除为 SQL NULL。用于 MySQL 可空唯一键；同名策略在软删除后可重建，旧业务身份仍不可复用。实现可用等价可索引生成列 |

**索引设计。** 建立唯一键 `(bk_tenant_id, kind, policy_id)`。对丰富用 `(bk_tenant_id, source_id, live)` 唯一键，同源至多一份有效定义，包括停用的定义。空间类 source_id 为 NULL。名称限定归属：空间类建议按 `(bk_tenant_id, kind, space_code, name, live)` 唯一；各子规格分别描述本类名称，是否要求跨 kind 也唯一需产品确认，若要求，移除该键中的 kind 并提前盘点同名项。丰富规则名按同一策略规范化后校验。数据库排序规则、名称大小写、slug 大小写按存量值和契约对齐，确认后建对应唯一键。不可只用 `unique(..., deleted_at)`，多个 SQL NULL 允许并存。

现有屏蔽、抑制、处理管理列表的 sort 未传或为空时，保留 created_at DESC、原业务 id DESC；新表对应 policy_id DESC。显式 sort 保留请求方向，追加 policy_id DESC 处理同值，create_record/update_record 仍映射审计时间。建议默认管理查询索引 `(bk_tenant_id, kind, live, created_at, policy_id)`，限定空间且按修改排序可用 `(bk_tenant_id, kind, space_code, live, updated_at, policy_id)`；来源回显走来源唯一键。合并旧列表保留其独立 ordering 约定。按选定排序的复合游标翻页。KAC 发布对账读取某租户某类的有效集，可评估 `(bk_tenant_id, kind, live, enabled, policy_id)` 游标索引；增量事件只读对应主键。IAM 按创建人过滤量大时再评估 `(bk_tenant_id, kind, created_by, live, policy_id)`。运行时先后顺序见上表，不能把 MySQL 管理列表的 ORDER BY 用作处置决定。

**怎样判断单表是否划算。** 控制面按实际租户统计各 kind 数量、启用比例、每份 document 的字节与规则数、每策略历史版数、常查空间和 IAM 过滤后的基数。默认列表只 select 索引与展示列，一页只取该页行；同一筛选的 count 另外计时。详情按三元唯一键命中一行后才解码正文；指定策略的历史列表仅取每版摘要；模板引用反查没有索引时成本随本租户处理策略数、正文字节线性增加。名称包含搜索、跨多个有权空间的排序不一定能利用一个 B-tree 消除扫描，按查询形态分别测。Linkd 的开销另按已装载的本租户候选数、每条规则的字段、目标与窗口成本测。

本次没有生产行数、查询延时或执行计划。用等量脱敏数据，在同租户规模及相同权限表达式下对比旧表方案和新主表，分别记录常用/最大租户的普通页、深页、count、名称搜索、详情、历史列表和模板反查 p95/p99。对每条实际 SQL 留存 EXPLAIN 的选中索引、估计/实际扫描行数（数据库支持时）、排序/临时表、返回字节；并行测修订写入、索引维护、发布扫描时的锁等待和空间。单条 SQL 命中索引不能代替端到端 p95/p99。是否增加索引、是否优化反查按实测热点决定。

**修订与引用。** 拟建不可编辑的修订表，以 `(bk_tenant_id, kind, policy_id, revision)` 唯一，记录动作、操作人、时间、AST 快照、规范化摘要。删除修订记录 tombstone。编译后产物的目录版本、摘要及远端 Release 身份分别记录在发布证据中，远端版本不替代本地 revision。编辑使用 compare-and-set，响应返回 revision。显式恢复某一历史内容产生新修订，权限与普通编辑相同。旧历史一律保留来源 `snapshot_id` 和旧格式标记；找不到同版现场资产时仍可读取原始快照，不能用现在的字段路径重新解释为当年配置。历史记录、一次性迁移来源索引及引用倒排均不提供修改策略的入口。对模板等需反查时首期可在同租户有界分页读取 AST，压测确需常驻倒排才增加 `(bk_tenant_id, ref_kind, ref_id, policy_id, kind, revision, rule_id)` 派生索引；模板强制改绑用当前 revision 回写 AST，不能仅更新索引。

**历史怎样查。** 现有 Web 已有 `GET /kac/alarm/policy_snapshot/{整数snapshot_id}/` 和 `GET/POST /kac/alarm/policy_snapshot/list/`（按部署前缀访问）。旧详情服务会返回 `has_policy_view_permission`，旧快照没有租户列。新读侧先查 `(请求租户, legacy_snapshot_id) → 原快照、旧策略身份、可确认的目标身份` 的索引。5.4 建议分别校验“随历史告警查看快照”与“进入当前策略详情”：已获查看该告警权限且能从可信流转证明它引用此快照时可看原快照，查看当下策略仍单独核验当前策略 IAM。不能仅凭快照整数、或一个前端传入的告警 ID 读取；无法确权的遗留快照保留原文，归属核实后再接入。直接从策略管理页访问则按同租户策略的原/新资源 view 权限读取。删除策略后保留经验证的历史身份与快照，不通过名称查找后建的同名策略。[原快照路由](../../../../../../src/kingeye/kac/kac_modules/urls.py) · [原查询与权限标记](../../../../../../src/kingeye/kac/kac_modules/alarm/policy/service/policy_snapshot_service.py)

5.4 拟提供 `GET /kac/alert_policies/{kind}/{policy_id}/revisions/?before_revision=…`（返回 revision、操作人、操作、时间、摘要、可用发布关联），同路径追加 `{revision}/` 读当时的完整正文。前者用租户、kind、policy_id、revision 复合索引倒序翻页；后者精确取一版。旧列表按租户及可见资源过滤后再 COUNT/分页，携带旧整数 ID 的告警链接继续走原入口。历史原文与兼容显示值分开返回或由原 DTO 适配，不把今天的默认模板反填进旧快照。回滚操作引用已选修订，经管理权限校验、当前行 revision 的并发校验和当前目录校验后写一个新修订，再发一个新 Release；已开始的任务保留原处置依据。

**处置所有权。** 建议不照建前案的三张 v2 物理表。`alarm_execute_alarmexecute_v2` 的配置由 AlertHandlePolicy 行承接。草案的 `alarm_execute_dispatchupgraderecord_v2` 与 `alarm_execute_dispatchtimingnotify_v2` 分别描述一条告警升级和同策略/原因的一批提醒。两类运行事实必须持久化，优先复用现有升级/提醒模型及 Handle 存储适配，核对其租户、命中修订、稳定操作身份、到期领取与恢复能力后，仅对确有缺口的字段或结构作调整。旧任务与新任务的写入者按受理时的 owner 区分，不以另起表名保证排他。分派结果、审批、外部任务号和回执继续保留当时的记录，不新增独立 plan 配置表。[处理存储前案](../../../../../architecture/kac-execute-policy-storage.md) · [Handle 的运行状态](05-handle.md)

## IAM 与原接口

- `AlarmShield/AlarmConvergence/AlarmExecute/AlarmMerge` 的现有 IAM 实例键是原策略字符串 ID；`owner`、`space_code` 和 `id` 参与表达式。迁入且语义不变的行保留原 ID、owner 和原资源类型绑定关系。内部自增主键不暴露给 IAM。新建时复用现有创建者授权调用，按权限系统返回结果对账。
- 列表先 `filter(bk_tenant_id=tenant, kind=..., deleted_at__isnull=True)`，然后应用现有动作表达式，最后排序、计数、分页。IAM 反向拉取也要在同一基础 queryset 上处理列表、检索、父空间、属性或按实例 ID 获取。当前资源提供器的部分路径只调用 require_tenant_id 而 queryset 使用 all/filter；统一后必须将 tenant 带入 SQL。
- 详情、保存、停用、删除、导出及历史预览按资源身份执行对应现有 view/manage/create 权限。丰富沿用来源接入操作权限与该来源的实例授权，再按其归属空间过滤。保留全局空间的真实租户资产标识，不把空串、0、负业务 ID 或示例 bkcc__0 自动扩大为全租户。
- 旧 `alarm_converge` 表示抑制，旧 `alarm_shield` 同时含依赖屏蔽；新收敛可来自多个旧资源类型。把旧管理权限直接合并为新收敛的全空间管理权限会扩大授权。推荐保留 `(tenant, 旧资源类型, 旧ID) → (kind,policy_id)` 身份映射，仅投影原授权覆盖的实例，按资源范围核对授权迁移完成后切换 provider；新增收敛的资源类型与动作须 IAM 负责人确定。旧记录拆分时按经确认的映射分别验权，未映射的对象不给予猜测性授权。不要以同名资源互相替换。
- 原 AlarmEnrich 的 Django 详情/编辑 URL 曾接受整数 PK。旧 URL 按当前租户、旧类型、原 PK 查来源映射，再用原来源资源做 IAM 校验；新 AST 的 policy_id 和 rule ID 从首次迁移起固定。共享一条旧丰富行的多个来源若无法由旧 URL 唯一定位，在升级时确认拆分与入口改造，不按来源列表首项选择。旧告警详情中的整数 snapshot_id 同样经同租户历史映射读取。
- KMC 的监控模板关系表持有 `alarm_execute_policy_id` 字符串；监控来源的处理策略含绑定监控策略 ID 的条件及管理权限。保留关联和原 ID，将创建、编辑、解绑和导出读写接入同一 Policy Service。将绑定语义映射成 AST，外部监控模板关联仍由 KMC 维护。

证据见 [BasePolicy](../../../../../../src/kingeye/kac/common/common_models.py)、[资源反向拉取](../../../../../../src/kingeye/kac/iam_auth/resources_api/base.py)、[权限类型](../../../../../../src/kingeye/kac/iam_auth/constants.py)、[来源实例权限](../../../../../../src/kingeye/kac/alarm_collect/views.py)、[监控绑定](../../../../../../src/kingeye/kac/alarm_execute/monitor_binding.py) 与 [KMC 模板关系](../../../../../../src/kingeye/kmc/home_application/models/strategy.py)。

## 一次性导入、切换与退役

现场目标库的规模、migration Pod 的 limit 和真实队列深度尚未取证。下列步骤是上线方案和验收记录要求。按[分批容量规则](../../../../../development/data-migration-capacity.md)、[显式租户规则](../../../../../development/multi_tenancy.md)及[滚动升级规范](../../../../../../ARCHITECTURE.md)执行。

1. **列出每张实际表及 writer。** 基于部署的迁移 ledger、实际 schema 和索引，按租户、旧类型、主/附行、当前引用/历史/孤儿分别 COUNT。对 JSON/大文本/密文按字节统计 SUM/AVG/MAX。记录记录时间范围、最广关联扇出、单条超大行、数据分布与旧格式、容器 request/limit、常驻内存和执行窗口。使用目标库的 SQL 字节函数，如 MySQL 的 OCTET_LENGTH，结合解码再编码后的实测 RSS。information_schema 估算、备份文件大小不能填作实测。
2. **先加结构，旧版本仍服务。** 前向建空主表、修订表与可恢复的导入映射；不改旧列含义、不删除旧字段。冻结迁移命名空间及 ID 映射算法，将来源类型/主键、目标 kind 和拆分序号纳入导入键。合法原 ID 优先沿用；整数丰富行通过来源和原行身份生成确定性 ID。对无原稳定规则 ID 的数组，仅在固定原版本用父 ID、stage 和原序号派生一次，保存映射。以后改名、换序不重新编号。旧表仍是当阶段唯一服务写入点。
3. **离线预演与有界预拷贝。** 以父表稳定主键按完整排序分页，SQL 只取必要列，`WHERE pk > :cursor ORDER BY pk LIMIT :rows`。旧字符串主键按原索引和数据库排序规则遍历；插入 UUID 可能落在游标后方或前方，冻结后须全范围重扫。先查候选键和各大列字节再取受行数、字节双限的正文。单父行的附表同样按其主键分页，按迁移键查询；缺组合索引先测 EXPLAIN，必要时加临时只读扫描索引。单个聚合超过内存预算用磁盘暂存/流式归并或单独迁移运行方案，不能悄悄少取规则。无全量 list、OFFSET、全局哈希字典。中间映射和异常清单放可分页的持久暂存，落审计键、摘要、差异路径，控制对敏感值的访问。
4. **每批事务、恢复与质量检验。** 固定批次内按源键取主行及关联，规范化并通过与在线相同的校验。以 `(tenant,旧表,原PK,目标kind,拆分项)` 幂等落主行、来源映射、修订及本批检查点。预拷贝结果不可编辑、不发布；源变化需重算，跳过须有同来源、同内容摘要及相同映射版本的证据。批提交后逐批读回 AST/摘要、规则数/顺序、租户、IAM、历史引用、分支判定及目标引用；一次源对应多行分别核对。异常保留原值和待处理责任人，不能把失败记录的缺项当作空条件或默认停用。
5. **交接时停旧写。** 对不支持在线兼容的正式切换发布，标注“迁移在线兼容＝否”，使用 chart pre-upgrade hook 和 `modules.migration.quiesce.enabled`，验证目标 chart 的实际停止范围。自管部署按同一范围执行。停止旧 Web/API/Git 写入、批量与快捷操作、KMC 监控绑定、告警源丰富保存、模板强制改绑、流程删除联动、后台同步/对账和已排队重试。排空已受理的配置事务。Linkd 已受理的旧窗口/命令可按冻结版本继续；若使用旧处置实例收尾，按接管边界暂停新受理，仅允许已登记 owner 的回调、通知、重试。捕获旧队列、consumer、定时任务、发布请求和配置变更的水位，不将积压清空当作已交付。核实所有旧 writer 已退出，再收紧约束与切换。
6. **停写后完整重扫并激活。** 关联、标签、时间窗可能独立变化而主行 updated_at 不变，硬删除也无时间戳。按同一双限分页复扫全部源及附行，与暂存逐租户比对；通过两个有序游标做差集，移除未曾对外生效且源已删的导入项，补新行并重算差异。处理所有需裁决条目，按“直接转换＋已批准替换/拆分＋保留历史/人工处置”对齐原记录数。所有预期在线配置均有启用状态、AST、历史 ID/权限及目标版本对应关系，执行接管前分别核实 Linkd 生效版本和旧在途任务。切换页面、IAM provider、API/后台读写和发布来源到主表，分阶段发布按租户/kind 切换，禁止旧 publisher 与新 publisher 同时覆盖执行策略。没有切换的 kind 继续从原 owner 受理，各旧表的拆分项须同一交接点生效。若分阶段实施受共享表/混合 scheme 限制，阶段先验证样板，生产配置切换统一执行。新版本所有副本确认后才解开写入。
7. **失败恢复与退役。** 新表对外写入前可保持停写并重跑、或撤销未生效导入后回到旧服务。对外发布过的内容先用受控新版本恢复原已验证发布，再决定是否回切。接受 5.4 首次编辑/新建/删除后，旧库已落后；继续前向修复或恢复相同 AST/修订的备份，不能直接启动 5.3 writer。新旧运行实例按各自 owner 完成，原快照与外部操作编号保持。核对没有旧读写、订阅、FK、回调、定时任务或告警历史引用，清除配置缓存和旧发布入口后，先解除 AlarmSource 指向旧 AlarmEnrich 的级联删除关系并核对来源总数，再分批归档旧配置、摘其余旧 FK，最后另次前向迁移退役专用表；共享表只退役该类型的数据/路径。完成备份可恢复演练和保留期核对后才安排物理删除。

在隔离环境用脱敏等量库覆盖最大租户、最大 JSON、最大子行数、已删主行的历史快照及目标容器 limit。记录转换、停写复扫与最终读回各自的最大批行数/字节数、峰值 RSS、容器峰值、DB 锁/undo/redo、耗时和余量。模拟旧写在预拷贝后插入、改附表、硬删、改名、导入中断、单批重试、重复发布、滚动旧 worker 延迟重放。归档按租户/来源类型的对账结果及资源证据。目标库无实测数据时不能声称迁移容量或停写窗口已验证。
