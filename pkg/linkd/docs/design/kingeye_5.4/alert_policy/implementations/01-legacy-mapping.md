---
title: 5.3 KAC 策略及关联表字段去向
module: kac
updated: 2026-12-01
---

# 5.3 KAC 策略及关联表字段去向

核对基线为本地 `origin/develop/5.3.0@fa29641c71a4` 与 `develop/5.4.0@e33d940a8126`。下列 KAC 策略模型在两次提交间没有字段差异，部分初始 migration 已有调整。实际升级用现场的迁移记录、表与索引复核，不能把这份源码盘点当作现场数据分布。物理表名按显式 db_table 或 Django 应用标签与模型名核对。[类型与表映射](../../../../../../src/kingeye/kac/kac_modules/alarm/policy/constant/policy_constant.py)

## 共有字段与关联表

四张旧策略主表是 `alarm_shield_alarmshield`、`alarm_converge_alarmconvergence`、`alarm_merge`、`alarm_execute_alarmexecute`。它们继承 BasePolicy。旧称 converge 指抑制，旧 merge 指合成告警，两者均须按动作读出，不按表名字面选新 kind。

| 旧字段/数据 | 写入主表或引用的方式 |
| --- | --- |
| bk_tenant_id、id | 显式租户 + kind + 原 id。四表 id 是 CharField(80)、默认 gen_id_by_uuid。合法 ID 原样复制；不同表迁入同一 kind 有可能同 ID，先对账，冲突保留旧资源身份，按批准映射生成新 ID。整数快照或丰富 PK 不充当所有策略的主键 |
| name、is_enable、space_code | metadata.name、metadata.enabled、scope.space。保留停用策略。空名称/归属、超长、重名、旧全局标识交现场对照租户目录；不自动加后缀、改全局或启停 |
| policy | {expression, A, B, …} 解成 when.alert。叶 `target_key/condition/target_value` 经字段目录和类型映射；`term/terms/regexp` 可对应 eq/in/regex，否定项按实际值类型和三值语义译，`must_not_regexp` 可译 not(regex)。含 range、exists、旧 ES 分词或 regexp_extract 的数据需要等价性证明。旧表达式别名、show_add 等编辑态信息不作字段。merge 的 policy 是条件组数组，要逐组处理 |
| model_id、target_descriptor | when.target.model、when.target.selector，保留实例、拓扑、动态组的选择方式与值。仅 model 表示全模型，不将空 selector 扩展成一批固定实例；两者均空时按旧高级条件和新 kind 校验 |
| created_at、updated_at、created_by、updated_by | 主表审计同值，缺失的操作者保留真实空值，迁移执行人的身份另记。不能用导入批次时间重排策略或用显示名替换账号 |
| 旧序列化展示/缓存字段 | space_name、is_effective、人员显示名、模型展示标签、real_duration 等按查询或发布需要派生。现有 field_mappings/field_labels 为发布时读目录生成，不回填为用户配置 |

策略附表见 [KAC 公共策略模型](../../../../../../src/kingeye/kac/kac_modules/alarm/policy/models.py)、[快照读取与生成](../../../../../../src/kingeye/kac/kac_modules/alarm/policy/service/policy_snapshot_service.py)、[日期判定](../../../../../../src/kingeye/kac/kac_modules/alarm/policy/service/policy_activate_time_service.py)。

| 物理表 | 逐字段去向与退役范围 |
| --- | --- |
| alarm_policy_activatetime | `relate_type, relate_id` 关联原主行，再取其 tenant。按 period 读取实际生效字段：once 对应 `open_datetime_once/close_datetime_once → startAt/endAt`；everyday/every_week/every_month 对应 daily/weekly/monthly，`open_clock_time/close_clock_time → startTime/endTime`。时区来自 timezone，保留相同时刻；`day_for_week/day_for_month` 按逗号拆整数数组，旧 '*' 可展开 1..7/1..31，周一为 1。周期未用的日期占位符（含 9999-99-99）不解析。id、创建/更新人和时间入迁移审计。无窗口、多个 timezone、等端点、非法真正参与判定的日期须分别处理，不能把空窗解释成全天。快照任务模板也从此表读取时间；仅退役已迁策略的行和读写入口 |
| alarm_policy_tag | `policy_type,policy_id` 找唯一 owner；`alarm_tags` 是旧标签 ID 及列表检索依据。时间屏蔽按当前租户有效标签目录转换成 then.addTags 的稳定引用并去重；其余 kind 只在子规格有等价动作时迁移执行语义。旧合并标签作用于合成告警，不能套用到主告警，也不能映射为 metadata.labels。id、审计字段入迁移账目 |
| alarm_policy_snapshot | `snapshot_id` 是 AutoField 历史引用；`policy_id,policy_type` 定位原对象；`version` 记录告警中心版本，不能当策略 revision；`policy_content` 和创建/更新时间、人按原格式只读留存，保留历史 ID 入口。给历史快照建立有租户的来源映射；主行已删时可用原快照内明确 tenant 和同租户告警引用交叉核对。无主或矛盾记录留审计归属待查，不能推定 system 或开放其他租户查询 |

这三张附表本身均无 bk_tenant_id。按旧类型/旧 PK 连接唯一所属主表，只在已限定父租户的范围内导入；孤儿独立清点。快照模板的 `snapshot_job`、遗留未知类型均不能随五类策略截表。含 merge 的实际行按 PolicyType.MERGE 对账；不因 RELATE_TYPE_CHOICES 未列 merge 而遗漏。[旧基类](../../../../../../src/kingeye/kac/common/common_models.py) · [快照模板共用生效时间](../../../../../../src/kingeye/kac/alarm_snapshot/models/job_template.py)

## 屏蔽、抑制与合并

| 来源及字段 | 目标配置 | 无法逐值等价的情形 |
| --- | --- | --- |
| AlarmShield.shield_type=time_shield；reason | AlertShieldPolicy；then.decision=shield、then.reason；附表标签入 addTags、附表时间入 schedule；时间依据 ingested_at | 旧 reason 允许空，5.4 必填；由负责人给出真实原因。现有时间屏蔽保存会清理旧依赖字段，若历史行存在残值，核对它是否参与执行并记录 |
| AlarmShield.shield_type=rely_shield；shield_mode、policy、rely_policy、model_id、target_descriptor、time_range_before/after | 新 AlertConvergencePolicy；custom_shield 对应 custom_dependency（整值引用转 `valueRef="$primary.<field>"`，字符串模板拼接转 `valueTemplate`，与 5.3 一致）；cmdb_shield 对应 cmdb_dependency（支持多条 CMDB 关联关系转 `targets[]`，与 5.3 一致）。CMDB 方向从 relation/两端模型实际目录解析，空间及旧目标保持原施加对象 | **两项待产品确认（见 [08-decisions.md](08-decisions.md) D08）**：① 旧窗口支持前后双窗口 `time_range_before/after`，5.4 当前原型仅单窗口 `scheme.window`；② 原依赖屏蔽配置的 `reason` 与 `alarm_tags` 在 5.4 收敛中是否保留。待产品拍板后再冻结对应字段迁移规则 |
| AlarmConvergence.scheme[type=clip]；name、duration、duration_type、count | AlertSuppressionPolicy；then.decision=debounce、debounce.window.value/unit、threshold=count，timeBasis=processed_at；方案名作来源审计，保留原规则身份映射 | 5.4 已与 5.3 对齐参数范围（`threshold: 1..10000`、窗口 `<= 30 天`），旧防抖配置可直接无损迁入，不存在因阈值收紧触发的人工复核。旧运行按多个匹配策略继续、5.4 为首命中，属于已接受的 5.3 → 5.4 产品语义变化 |
| AlarmConvergence.scheme[type=aggregation]；name、duration、duration_type、fields | 迁入 AlertConvergencePolicy 的 then.scheme.type=aggregate、groupBy、window。fields 映射为允许分组的 key，绝对时长精确折算到规格范围 | 旧抑制在 Event 阶段登记 owner、5.4 在 Alert 阶段绑定首个有效主告警，属于已接受的 5.3 → 5.4 语义变化。clip + aggregation 共存时拆分为两个 kind（抑制 + 收敛），保存一对多映射、双侧 IAM/名称/排序 |
| AlarmMerge（物理表 `alarm_merge`） | **已确认 5.3 已下掉告警合并配置入口，线上无合并策略配置与缓存** | 升级迁移时仅执行防御性空表核对（若存在极少量历史只读行则按只读留档），随后直接纳入退役清单，无需设计新策略转换逻辑 |

证据见 [AlarmShield](../../../../../../src/kingeye/kac/alarm_shield/models.py)、[AlarmConvergence](../../../../../../src/kingeye/kac/alarm_converge/models.py)、[AlarmMerge](../../../../../../src/kingeye/kac/alarm_merge/models.py)、[5.3 发布转换](../../../../../../src/kingeye/kac/linkd/configuration.py) 与 [现行集成说明](../../../linkd-integration.md)。Linkd `internal/policy/config.go` 的 ShieldSpec 明定主子方向及分钟单位，`internal/policy/runtime/suppression.go` 同时处理 aggregation/clip。

**旧防抖与复核。** 数据迁移只迁策略定义。冻结旧 Release、owner、epoch、Event 身份、计数和待办的切分水位。Linkd `internal/suppressioncheck/engine.go` 的受控复核按原身份/代次读取或清理；不能由一次复核创建新窗口、重放触发或把历史记录改成新状态。盘点旧版本若有业务“待复核”记录，保留其格式、来源与处置轨迹，由旧 owner 排空或人工核对。目前 KAC 策略 ORM 没有“防抖复核”配置列。5.4 不把它推导成新 rule 或人为补发 Alert。覆盖切换前后同一 Event 的重投、未满阈值即恢复、窗口到期、freeze 后配置停用。

## 丰富与来源

| 来源 | 字段映射 |
| --- | --- |
| alarm_collect_alarmenrich | `id` 为 AutoField，`bk_tenant_id`、两组 JSON、审计四列。以同租户 `alarm_collect_alarmsource.alarm_enrich_id → id` 定位 scope.source（来源 PK），用来源与原行稳定派生 metadata.id。旧丰富主行没有独立策略名/启停；建议名称取已确认的来源显示名，实际有配置的规则原样参与，来源启停继续管来源。须确认命名/启用推导，不能以当前来源停用永久改写策略意图。没有配置的来源不凭空创建策略；未引用、共用或跨租户 FK 单列比对 |
| cmdb_rules[] | 保顺序；name、规则状态按实际数据，`alarm_object_id` 经租户模型目录转 then.model，`obj_rules → when.alert`、`inst_rules → then.instanceMatch`、`enrich_fields[].key/value → mappings[].targetField/modelAttr`。旧转换允许 `lookup.expect="first"`，5.4 需唯一实例；`multi_model_rules/model_asst_info` 可沿多跳关系展开，当前 5.4 子规格无等价节点，留差异及样本。不要将业务显示值误写成实例 ID |
| normal_rules[] | `name/match_rules/enrich_settings` 转 name、when.alert、then.steps，保留配置顺序。field_adjust 按目标与值/模板转 set；extract 的捕获组、来源字段与输出目标转 extract；replace 核对文字替换、正则及转义语义后转 replace。旧 findall/多目标、复杂模板、未命名方案、已废弃格式若无等价编码，列出旧路径和修改选项。受保护目标和旧目录同名不同类型不能猜测 |
| alarm_collect_alarmsource | 只有 `alarm_enrich_id` 关联退出。旧 `AlarmSource.alarm_enrich` 使用 `on_delete=CASCADE`，ORM 删除被引用的 AlarmEnrich 会连带来源。先切换全部来源读者，按租户核对来源数量与映射，解开旧 FK 后复核来源、通道和配置数量，再清理旧丰富行；来源本体、id/linkd_source_id、通道、身份、接入/清洗、开关、心跳等继续归来源域。旧 `shared_source_processors` 将多个租户内置来源规则编入一个共享来源；按真实事件 tenant 和本租户来源映射查策略，保留全局订阅与来源内置处理器，不能把一个共享来源 ID 当所有租户的治理归属 |
| alarm_collect_alarmfieldmap / alarm_collect_alarmtype / alarm_collect_alarmsourceconfigs / alarm_collect_alarmsourcefile | 分别为来源字段映射、类型、单项配置、附件，继续归接入目录。来源的密文/附件不进入策略 |
| alarm_collect_alarmenrichfield / alarm_collect_alarmenrichfieldcategory | 字段及分类目录。旧保存路径 AlarmEnrich.update_create_enrich_field 会登记/校验自定义字段。5.4 策略只读引用，迁移应先核对已注册目录和可写能力，新字段由字段管理域创建后再引用；不得在导入或保存策略时顺手建目录项。5.4 的 kac_alert_field 由字段目录项目提供，不能将字段管理表退役或将其复制成每份策略的可编辑字段表 |
| alarm_collect_enrich_preview_session | 历史调试窗口记录租户、source、状态、起止、数量和操作人；数据不上策略表。新无状态草稿预览无需建 session。已有窗口按旧页面/审计保留期关闭后再确认退役 |

证据见 [丰富与来源 ORM](../../../../../../src/kingeye/kac/alarm_collect/models.py)、[丰富数据转换](../../../../../../src/kingeye/kac/linkd/enrich.py)、[旧调试窗口](../../../../../../src/kingeye/kac/alarm_collect/enrich_preview/models.py) 及 [5.3 的来源配置字段定义](../../../../../../src/kingeye/kac/alarm_collect/migrations/0001_initial.py)。

## 处理策略、外部资产与在途记录

| 旧配置字段或表 | 目标及处理 |
| --- | --- |
| AlarmExecute.weight、execute_type | weight → spec.priority，经 1..999 校验；四个值 auto_close / auto_dispatch / auto_order / auto_execute 映射为 auto_close / dispatch / create_ticket / auto_heal。5.3 权重小的在前，再比动作优先级、更新时间。旧派生字段 priority 指动作顺序，不能误存成新 spec.priority |
| auto_execute_id、auto_execute_retry_time、need_approval、params | 自愈流程本地键经租户引用转 healFlowId；重试次数、是否审批、实际 JSON 参数分别到 retryTimes、needApproval、params。旧审批者由实际处置链解析；不得凭创建人补 approvers。无明确 closeAlertOnFinish 值或审批人映射的逐项确认 |
| auto_order_id、auto_flow_id、params | 外部流程按同租户工单系统和流程 ID 定位，转 ticketSystemId/ticketFlowId、params。旧是否完结关告警来自 AutoOrder.is_auto_close_alarm，应确认冻结时点再填 closeAlertOnFinish。策略只引用资产，系统 URL、凭证与模板定义不复制 |
| remark、create_source | 分派附言 → then.remark。create_source 区分 alarm/monitor 并影响监控绑定与原入口。保留来源审计和外部关联，绑定策略 ID 的条件应从旧 policy 转到 AST；不因来源未写入示例而丢掉权限/管理归属。旧自动关闭没有独立 reason 字段，不能从 remark 臆造 |
| notify_type、notify_method、notify_robot | 旧 personal/policy 的渠道来源、逗号分隔渠道、机器人类型/ID/at_type/at_list 逐项映射；5.4 已表达的 methods、robots 使用租户资产 ID。旧“跟随个人设置”不等于 methods=[]，指定 @、场景及渠道编码需与旧效果逐项对照，不支持的纳入待确认 |
| not_response_notify_time_interval、not_close_notify_time_interval、notify_delay_interval | 前两者是分钟，到 notResponseRemindMinutes / notCloseRemindMinutes；旧延迟按分钟计算，到 delaySeconds 时乘 60。两个旧 not_response_notify_interval_schedule / not_close_notify_interval_schedule 是调度引用，不入 AST。存量首次提醒及重复任务的到期时刻由原 owner 管 |
| dispatch_upgrade_time_interval + alarm_execute_executenotifyobject | 逐级读取 `dispatch_level, system_user_id, group_id, duty_group_id, department, category, custom_field`。FK `alarm_execute_id` 指父，租户必须一致；行 id 与审计时间入来源账。第 0 级转 assignees；后续等级同每级分钟数配对。旧 user FK 需查同租户身份，再填 users。单级升级可映射 then.notify.upgrade；多级、空级、动态自定义字段/组织目录等子规格未完整表达的需扩充契约或人工重配，不降为第一级。旧自愈、工单、自动关闭也可能先分派，不能把非 dispatch 的选人行当冗余 |
| alarm_execute_notification_template | `(bk_tenant_id,alarm_execute_id,notify_scene,notification_template_id)` 为场景与模板引用，`id,created/updated_at/by` 保留来源审计。场景列表到 then.notify.scenes，只有场景而无模板映射会改变通知内容；建议确认按场景保存模板引用后再迁。模板详情、反查及强制改绑从同一 AST/派生索引读取/修改，包含停用策略。个人设置、通知模板正文不纳入策略 |
| 模型默认及废弃列 | 按 execute_type 识别字段实际职责，不能因其他动作对应的列出现默认值就新建动作。对原自动关闭必须先分派、旧告警在途升级随编辑变化、旧渠道/回调依赖现行资产的行为，记录差异并在启用 5.4 前按业务裁决确认 |

[处理策略 ORM](../../../../../../src/kingeye/kac/alarm_execute/models.py) · [现有策略排序用例](../../../../../../src/kingeye/kac/tests/linkd/test_execute_policy_order.py) · [延迟通知的时间单位](../../../../../../src/kingeye/kac/alarm/operation/notify.py) · [场景与模板物理模型](../../../../../../src/kingeye/kac/kac_modules/notification/template/models.py) · [v2 存储前案及原任务行为](../../../../../architecture/kac-execute-policy-storage.md)

**2026-11-24 历史演练样本。** 仓库工作区的 `test-bkee5-kac-execute-policy-2026-11-24.md` 记录了 5.3.0.2402 的四个动作各一条告警：四条都命中，分派时 ES 更新返回 404，四条均已有 UserAlarm、AlarmUserNotifyType，但流转没有策略快照入口；对应的策略快照都可单独读取。把“关系已写、外部结果未知、快照存在而流转缺失”加入切换复盘与去重用例。四条是主动构造的样本，不代表旧表全量分布、当前环境故障或本次升级容量。

下列记录没有到新 AST 的字段映射。切换要对账的是已有执行身份、进度和外部引用。

| 旧表或数据 | 继续由谁使用及核对的字段 |
| --- | --- |
| alarm_execute_dispatchupgraderecord | 原升级任务使用 tenant、alarm_execute_id、alarm_id、current_dispatch_level、dispatch_upgrade_time、原 PK；保留到期时间。新实例由 Handle 按命中版本登记升级。旧 FK 有 CASCADE，未收尾不能删父行 |
| alarm_execute_dispatchtimingnotify | 旧提醒按 tenant、alarm_execute_id、alarm_id_list_json、created_reason、notify_celery_task_name、last_notify_time、两个 *_notify_time_interval 及主键/审计时间继续领用；核对 beat 注册并按响应/关闭撤销。原任务排空前不得直接把同一任务再插入新提醒表 |
| alarm_execute_delaynotifyinfo | task/args/kwargs、run_time、alarm_id、租户及审计字段为既有延迟任务。先确认原投递是否已完成，按原身份继续；禁止将任意历史任务参数当作新 Handle 指令重放 |
| alarm_execute_alarmautoexecuterecord / alarm_execute_alarmautoorderrecord | 保留租户、alarm_id、外部流程 ID、任务身份（record_id/auto_execute_task_id 或 order_task_id）、status/end_time、params/log、notify_scene_mapping 等；自愈另含 retry 和业务字段。已发请求按原记录对账回调，人工核对不确定结果。历史执行不重建 |
| alarm_useralarm、alarm_alarmusernotifytype、alarm_alarmrobotnotifytype、alarm_linkdterminalaction、alarm_linkdshieldrequest、system_mgmt_linkdclosecommand | 实际处理人/通知渠道、终态/快捷屏蔽请求及关闭命令继续按既有租户和外部身份跟踪。切换读侧不产生新的关闭、提醒或审批 |
| notification_template、notification_content、duty_group、duty_info、system_mgmt_systemuser/systemgroup/systemusergrouprelation、system_mgmt_usernotify/robot/notifychannel、system_mgmt_autoexecute/autoorder/autoorderflow | 各自资产目录继续维护。按租户/空间验证引用，不导入完整目录。可配置参数模板是表单预填，已保存的实际 params 才是策略配置 |
| 其他以 alarm 开头的表 | `alarm_alarmdisplayfields/alarm_alarmquerytemplate/alarm_alarmviewpinquerytemplate/alarm_alarmlevel` 属视图、个人偏好和等级；`alarm_snapshot`、`alarm_snapshot_tool`、`alarm_snapshot_tooltask`、`alarm_snapshot_jobtemplate`、`alarm_snapshot_job`、`alarm_snapshot_exportrecord`、`alarm_snapshot_jobtemplate_tool_relation`属于告警快照任务。原表继续服务。告警事实 ES、处置流水、工单记录及 Celery beat 两张调度表也不随策略配置迁移 |

旧运行类型与外部系统选择见 [告警模型](../../../../../../src/kingeye/kac/alarm/models.py)、[系统资产模型](../../../../../../src/kingeye/kac/system_mgmt/models.py)、[处理 Celery 任务](../../../../../../src/kingeye/kac/alarm_execute/celery_tasks.py)。先清点原 owner 与回调路由，再按[升级步骤](01-storage-migration.md)逐项退役。
