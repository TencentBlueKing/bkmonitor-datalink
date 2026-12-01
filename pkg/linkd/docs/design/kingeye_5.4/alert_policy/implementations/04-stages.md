---
title: Linkd 五类策略的阶段与状态推进
module: kac
updated: 2026-12-01
---

# Linkd 五类策略的阶段与状态推进

Linkd 保留 Event、Alert 和各自的历史。防抖拦下的是新 Alert 的创建；时间屏蔽、收敛拦下的是已有 Alert 的后续处置。

```mermaid
flowchart TD
    E["Raw Alert · Event"] --> N["按来源执行 Enrich"]
    N --> D{"同租户、同来源、同指纹有未关闭的有效 Alert？"}
    D -->|是| X["归并到已有生命周期"]
    D -->|无，新触发| S{"首个防抖策略"}
    S -->|低于阈值| Z["保存 Event 与抑制流转"]
    S -->|达到阈值或无匹配| A["创建 Alert"]
    A --> B{"时间屏蔽"}
    B -->|命中| Y["屏蔽中，等待终态或到期"]
    B -->|未命中| C{"收敛能绑定有效主告警？"}
    Y -->|失效且仍活动| C
    C -->|能| G["子告警收敛中"]
    C -->|不能| H["记录放行原因，触发 Handle"]
    X -->|严重度升级等处置触发| B
    X -->|普通重复触发| F["更新和流转，无新增处置"]
```

恢复、关闭及按策略重新打开走各阶段的状态转移。每次从屏蔽或收敛回到活动态都携带原告警 ID 和稳定原因身份。

## Enrich：有序工作对象

一个告警源至多绑定一个丰富策略。先固定本次使用的来源版本、`AlertEnrichPolicy` 版本和字段映射，再按输入 evaluation 创建 `domain.EnrichEvaluation`。保留 `OriginalDocument`，后续规则读 `Document`。CMDB 组先于 normal 组，各组按原数组顺序。保留规则级启用和稳定 ID，常规方案空条件适用于同源全部告警。

| 方案 | 输入、求值与提交 |
| --- | --- |
| CMDB | 读取明确的对象/实例身份。已有模型只进入对应模型方案；缺少模型时，在该方案入口判断一次 `when.alert`。已有实例按明确身份查询，缺实例按 `instanceMatch` 对比告警字段和模型属性。只读当前租户模型的唯一实例，零个、多个、超时分别记录。定位前不提交任何身份或属性；按已定位的实例构造必需身份和属性补丁，按原子操作提交 |
| normal | 在上一方案输出上判断一次 `when.alert`。按 `steps` 序列执行 set、extract、replace。每步用当前字段视图计算所有目标，应用写白名单与重叠路径检查，整步一次提交；下步可读取补丁。提取未命中、转换失败只回滚本步，继续独立步骤/规则。每步返回 rule/step ID、状态、原因与补丁 |
| 可写值 | `overwrite: false` 依字段合同只在“空”时回填，区分未出现、null、空串、0 和 false，已存在的合法 0/false 不应被真假值测试覆盖。租户、来源、原始指纹、原始维度、严重度/生命周期、受保护标签不在可写目标。CMDB 身份字段由既有受控身份绑定操作产生，普通 set 不获得该权限 |
| 完成或中断 | 冻结每等级结果及诊断，再把丰富后的有效视图交给去重/抑制。上下文取消走已有 savepoint/rollback，不将未提交状态交给下游。草稿使用相同动作编译与执行，返回逐步差异 |

复用 `domain.EnrichEvaluation.Savepoint / Apply`、`custom.Program.ExecuteEvaluation`、`custom.run.matchRule` 和 OneModel lookup。旧 `custom.Compile` 有 cmdb / fields 两类程序以及独立条件解析；给规则入口接公共 AST matcher，保留已有补丁操作、查询和诊断。旧 cmdb 的 `RollbackUnmatched`、拓扑失败后继续显式属性赋值路径要按 5.4 原子边界检查。旧 replace 由 `strings.NewReplacer` 执行字面替换；新增按子规格 `pattern / replacement` 的正则动作，和 extract 共用 `textregexp` 的超时语义。旧替换组的匹配顺序、重叠及替换值里的特殊字符须通过迁移回放验证。

## Suppression：同指纹去重，再做一次防抖

1. 沿用 Lifecycle 在 fingerprint lease 内对活动 Alert 的权威读取。同租户、同来源、同指纹存在未关闭有效 Alert 时，更新该 Alert 生命周期，绕过策略计数。恢复或关闭按原生命周期处理；无活动 Alert 但有未达阈值的统计时，同身份清除本代计数。
2. 仅为无活动 Alert 的新触发选择启用且当前生效的策略，按 `updated_at DESC`，同时间建议延续 Catalog 的稳定 ID 升序。对每个候选按规则顺序匹配，第一个命中的规则独占本次防抖裁决。suppressed 和 allow 都结束这次策略选择。无匹配则放行。旧 `runtime.Suppressor.Check` 达到阈值后可继续遍历其他策略，改造处要覆盖“两策略同时匹配、第一条放行”的测试。
3. 窗口按首次处理时刻 `t` 计算，换算秒数和阈值来自 `then.debounce`。在 `[t-window,t]` 只数不同 EventID。业务范围与 5.3 一致：窗口为正整数且换算总时长不超过 30 天、阈值 1..10000；单窗成员硬上限 10,000，超预算不产生截断过的正常计数。
4. 复用 `redisstate.Store.Clip` 的单 Lua 去重、滑窗、阈值、epoch 及首次结果缓存。现有键含部署、租户、来源、指纹、policy ID/version/digest；拟将 rule ID 纳入不同规则的窗身份。EventID 作成员，同一 Event 多等级落在同一窗只增一次。释放/清理带原 epoch、owner 或对应稳定原因，旧恢复重投不能清掉后来重新开启的窗。
5. 低于阈值只写 Event 的抑制判定和流转。此时没有 AlertID，查询通过 EventID 展示。达阈值创建一个确定 ID 的 Alert，再进入时间屏蔽。后续同指纹进入活动告警去重。

**持久化与恢复。** `store.PolicyContext` 现在只固定本次内存尝试。`Clip` 的重放键含版本且有 TTL。仅靠这两处无法保证“Redis 已增一，Event 结果未提交，期间策略又升级”仍使用第一次裁决。拟在受 fingerprint lease 保护的处理记录中先持久化首次 `t`、选中 release/rule 或已确认无策略、窗口身份和稳定顺序，再操作窗口。拿到结果后按 Event 版本条件写入最终裁决，再产生 Alert 副作用。已完成 Event 直接重放保存结果。中间态先按原操作键取结果；如 Redis 丢失，则用同租户同窗的持久操作序列及清理标记按原序重建，将结果和 epoch 核回原处理记录。该记录保留期至少覆盖可重试的未完成 Event；一条未完成操作不能因 Redis TTL 到期就变成一次新触发。实现需补按窗有界回放的索引/恢复游标，压测后确定分批预算。暂不能恢复时记录不可判定和待补偿操作。

多等级同一 Event 现由 `selectNewAlert` 按严重度裁决候选。一个等级未通过能否继续试下一个，若 5.4 决定将 Raw Alert 视为单一等级，这个决策会影响是否生成 Alert。实施建议沿用逐等级视图和上述 Event 去重，用一条多等级真实形状分别回放两种结果后确认。

## Shield：入库时间、绑定和到期重开

| 触发 | 判定与持久化 | 下一步 |
| --- | --- | --- |
| 已创建 Alert 首次准入 | 读 Alert 视图和入库时刻，按 `updated_at DESC` 取第一条命中启用策略，同时间建议延续稳定 ID 升序。在 Alert CAS 中追加一个策略绑定，冻结 release/rule、命中时段、原因及租户内标签 ID。所有标签与已有标签取并集 | 屏蔽中。有效告警继续吸收同指纹原始告警，阻断收敛与 Handle |
| 绑定存在，收到恢复/关闭 | 在原 fingerprint lease 中更新 Alert 核心生命周期终态，记录绑定结束原因和“被屏蔽”终态，撤销定时复查 | 不提交重新打开或 Handle 任务 |
| 到期或收到停用/删除后复查 | 读取 Alert 当前版本、绑定 ID/epoch 和已命中时间段，核实旧绑定确实结束。重放旧检查不会清除新绑定。同策略重叠时段按并集计算。原因和标签来自命中版本，可回溯 | 仍活动且有效屏蔽已失效时，在同一状态变更中登记“解除屏蔽”意图。后续执行收敛，收敛未承接才放行 Handle |
| 到期与恢复并发 | 以同一告警的 CAS / lease 串行决定。到期意图执行前复核触发版本与当前终态。完成标记用于幂等重放 | 终态不再重新打开，同一解除原因不重复放行 |

`AlertShield.Active` 和 `Alert.Status` 已分开，保留模型。终态历史需要可查询的“被屏蔽”事实，即使已清空活动绑定也可回读。复用 `Shielder.Check / Recheck`、`ShieldBinding`、`NextCheckAt`、现有变更意图和时间段记录。保存新的 `rule_id` 与类型化标签引用所解析到的同租户标签 ID。历史策略绑定和手动绑定分别识别，仍有效的手动绑定按原入口收尾。

现有初判用 `EventView + PolicyContext.EvaluatedAt`。5.4 改为 `AlertView + ingested_at`。`planNewAlert` 的 `Alert.CreateAt` 来自 opening `Event.CreateAt`，`BeginAt` 来自 `Event.OccurredAt`。推荐先确认产品的“告警入库时间”是否即前者；若指实际首次持久化时刻，需新增并冻结事实，重放不可改用复查时刻。现有 `Processor.RecheckShield` 仅推进屏蔽、补流水和输出，需接入上述解除后收敛/处置意图。现有 `keepBinding` 读取最新版本再对旧源 Event 复查。5.4 须明确修改、停用对已建绑定的生效时机。建议新匹配立即用新发布，旧绑定保留触发版本与原有时段，显式停用/删除触发解除复查，仍有引用的 release 保持可读。

## Convergence：既有 Alert 做主告警

一份策略只选择一种收敛方案。三种方案均在未被时间屏蔽的已生成 Alert 上运行。按策略 `updated_at DESC`、方案顺序 `custom_dependency → cmdb_dependency → aggregate`、策略 ID 升序逐项试，规则按数组顺序。找到合格主告警并成功绑定才结束查找；仅匹配到字段、登记为主候选或当前找不到关系，均不等于成功收敛。窗口 `1..1440` 分钟独立于 `when.schedule`，前者约束主子发生间隔，后者决定策略何时可参与。

| 方案 | 候选查询 | 成功条件 |
| --- | --- | --- |
| `custom_dependency` | 按租户、策略版本、规则检索窗口内符合 `primary.alert` 的活动主候选。以主、子两个独立 Alert 视图求 `child.alert`。具体空间中主子都在 scope 内 | 主有效、子条件 true、时间间隔符合约定。子叶 `valueRef: "$primary.<field>"` 与模板拼接 `valueTemplate` 均从同一个已选定主读取值，缺失或不兼容按三值语义返回 unknown |
| `cmdb_dependency` | 先匹配主模型及主条件。用主告警真实 CMDB 实例沿 `targets[]` 中各分支的 `relation.asstId` 分别取直接关联且属于对应目标模型的实例集。检查子告警具备有效 CMDB 身份并命中任一分支的子条件 | 子实例落在命中分支的完整关系集合内，且两端均在作用域与时间窗内。查询失败或超预算可诊断，不当作“无关系”。固定主子视图和关系数据版本 |
| `aggregate` | 用已编译的 `groupBy` 按配置顺序读值，复用 `policy.GroupKey` 类型化摘要。缺失、null、空白、空数组、空对象使本次聚合不成立；0、false、字符串 "0" 分属不同值 | 同租户、策略版本、规则、分组值的窗内以首个有效真实 Alert 为主，其余绑定到它。竞争时用持久顺序/原子选主，记录选举身份。重投复用原主 |

旧 `relationReader.Lookup` 使用 `onemodel.Reader.Related(...,"both",...)`，`onemodel.Client.Related` 已支持 out/in/both、按租户和 `relation_identity` 查询直接边。拟将录入时确定的模型关联两端和方向编译入 release，作为关系缓存键的一部分，再用明确方向调用。不能仅凭 `asstId` 的文本截取方向。首期应从目录取得端点、方向，历史仅保留双向短码的列为待确认。当前查询硬限 1024 关系目标，超过时按预算错误回答，不能仅对前 1024 个目标给出否定裁决。

**窗口、绑定与竞争。** 复用 Redis 的分组占位与时间窗原语、`merge.Journal` 的持久决策/CAS/分页补偿形式。现有 `domain.MergeRelation` 固定已选成员且建立在合成 parent 上，一条新子告警不能直接追加。拟为真实主 Alert 保存可持续新增的绑定，每条子绑定独立记录；唯一活动归属由子 Alert 的条件更新保证。按租户、主 ID、绑定状态、子 ID 建分页索引，按窗口/策略版本查询开放的主候选。每条绑定保存双方 ID 与版本、策略及规则版本、窗起止、关系/分组摘要和原因，引用原 release 回溯配置。

1. 取得候选后实时读取主、子权威状态。检查子已有有效绑定、已终态、已被屏蔽、自绑定等状态。主候选资格和“得到处置”分别记录，登记为主候选不能视为处置成功。
2. 在主告警的持久关系记录中以 CAS 登记稳定子绑定意图及主代次。主关闭时先用相同版本边界关闭接纳并固定终结游标，已经登记的子都进入收尾范围。不同策略同时争同一子，由子 Alert 的 CAS 确定唯一有效绑定。竞争者只撤销自己的未提交意图。父子不能互挂成环；若两候选反向并发，需要一致的锁顺序/原子角色占用，两次独立读取不足以证明无环。
3. 子成功 CAS 并带上 relation/operation ID 后确认关系。跨记录失败按稳定操作身份读取对端，从已登记/已绑定步骤续办。未确认主子关系期间不向 Handle 放行。操作重投不会重建另一条绑定或重复写流转。Redis 索引可重建，子 Alert/持久关系负责确认归属。
4. 成功绑定后子进入“收敛中”，持续吸收同指纹 Event，不独立处理。子自己恢复或关闭时，保存“被收敛”终态并结束子绑定。主自身恢复/关闭时有界分页收尾仍处于收敛中的子。全部子终态不改变主告警的监控/处置状态，禁用旧 `RecoverMergeParent` 路径。收敛终态与监控恢复分开记录。窗口到期只停止向该窗口新增绑定，已有子保留关系直到主/子终态或另有明确解除操作。主候选在后续优先级策略中成为子时，按同一状态版本撤销其未生效的候选登记。若业务另有解除收敛入口，按真实解除原因重新进入活动放行，Handle 接收一次触发。
5. 停用/删除停止新候选与新绑定，在途意图按原版本完成或显式取消，已建关系继续响应主/子终态直到结束。原版本快照仍可读取。旧 merge 周期等待、模板造父、所有子结束自动恢复父，按旧版本收尾，不能升级到新状态机一半时改变历史父子关系。

**待确定的时间与选主口径。** 子规格示例是“主发生后、窗口内子到达”。推荐以已保存的业务告警时间计算向前的主窗口，端点包含；处理到达乱序、同窗多个有效主的排序、同一时刻多个新 Alert 的“首个”须共同确定。例如可在多个匹配主中按最早业务时间再按稳定 AlertID 排序，或者以先持久登记为准，两者在延迟数据下选主不同。若允许补绑已处置的早到子，还需定义撤销/保留外部处置的后果。建议只对当前进入该阶段的子选已存在有效主，不追溯撤销已对外发生的动作。上线前用真实并发与延迟序列确认。

## Handle 交接和异常

Lifecycle 输出有处置资格的 Alert 及稳定触发事实，包括租户、告警 ID、相关版本、原因、原因 ID、可读视图/快照引用。正常触发包括新激活、解除屏蔽、解除收敛、严重度升级。普通重复 Event 更新只记流转。保持现有 `AlertAdmission.CauseType / CauseID` 的可追溯性。Handle 核实并去重同一触发，复用公共匹配，按 priority 与方案优先级选一个主动作，执行、审批、回调、通知与升级由 Handle 管理，见[处置设计](05-handle.md)。

现有抑制、屏蔽会把部分异常记 skipped 并继续；旧生产控制面不可用、取消、身份错误走单独错误通道。5.4 保留逐规则诊断，区分“范围不符”、“没有有效主”、“资产不可读取”和“已提交但回执丢失”。字段缺失导致某条规则根节点为 unknown 时，该规则不命中，继续按阶段仲裁。对外部依赖故障单列错误原因：高优先级规则依赖不可读取时，直接视为 false 可能导致低优先级自动关闭或转单。建议明确的临时错误按消息重试合同最多三次，耗尽留可定位结果。依赖故障耗尽后的处置按该阶段的业务口径确认。请求取消时停止新的工作、归还 lease/分页游标，已提交操作仍以原操作 ID 收尾。

## 基线实现差异

以下路径相对 Linkd `pkg/linkd/`，版本同[公共求值内核](04-runtime.md)。

| 5.4 改造位置 | 现有源码证据 | 直接复用及需更改的行为 |
| --- | --- | --- |
| Enrich | `internal/domain/enrich_evaluation.go`、`internal/enrich/custom/config.go`、`internal/enrich/custom/run.go`、`internal/enrich/custom/identity.go`、`internal/enrich/preview/service.go` | 复用补丁工作对象、OneModel、执行 trace 和预览装配。将来源规则接统一 release/AST，新增正则替换语义并核对 CMDB 原子写边界 |
| Suppression | `internal/lifecycle/suppression.go`、`internal/policy/runtime/suppression.go`、`internal/policy/redisstate/clip.go`、`internal/store/policy_context.go` | 复用活动绕过、窗口 Lua 和清理。改成首个规则独占、固定首次计数身份与时间，关联聚合移至 Alert 域 |
| Shield | `internal/lifecycle/plan.go`、`internal/lifecycle/shield.go`、`internal/lifecycle/shield_check.go`、`internal/policy/runtime/shield.go`、`internal/domain/alert_policy.go` | 复用首个时间绑定、原因、标签、定时复查与 CAS。首次改用 Alert 事实与入库时刻，补解除后续阶段，依赖屏蔽转收敛 |
| Convergence | `internal/policy/runtime/dependency.go`、`internal/policy/runtime/aggregation.go`、`internal/policy/runtime/merge.go`、`internal/policy/value.go`、`internal/merge/executor.go`、`internal/merge/relations.go`、`internal/lifecycle/merge_recover.go` | 复用候选、分组、原子选举、持久意图和补偿。实现直接有向关系、类型化主值引用及真实主 Alert 的持续绑定。旧 merge 造父/自动恢复不可复用 |
| 处置入口 | `internal/lifecycle/shield.go` 的 `planAdmission`，Handle 派生分支事实另见[Handle 进程](05-handle.md) | 复用资格与原因，扩大到确定的解除和升级触发。生命周期与外部处置状态各有一个写方 |
