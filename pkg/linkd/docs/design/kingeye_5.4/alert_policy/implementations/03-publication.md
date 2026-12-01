---
title: 字段编译、版本与单向发布
module: kac
updated: 2026-12-01
---

# 字段编译、版本与单向发布

一次保存产生一个 KAC 修订，一次成功发布产生一个 Linkd Release。两种编号各自递增。审计通过策略身份、本地快照引用与 Release 关联，不能用两个编号相等来证明发布成功。

## 保存、提交、发布与回滚

KAC 的事务提交和 Linkd 的发布分两步完成。页面得到本地修订，说明配置已经保存；Linkd 推进 `Published` 后，新策略才可供执行进程加载。发布后的业务回退也走一次正常发布，以便每个已执行动作仍能关联到当时的版本。

```mermaid
flowchart TD
    EDIT["创建或修改策略"] --> VALID["KAC 校验 AST，Linkd 只读编译"]
    VALID -->|通过| TX["KAC 本地事务<br/>写策略、查询列和历史修订"]
    VALID -->|错误| ERR["返回可定位的错误<br/>当前策略继续生效"]
    TX -->|提交失败| ABORT["数据库回滚<br/>不投递发布任务"]
    TX -->|提交成功| COMMIT["返回本地修订<br/>on_commit 通知 Publisher"]
    COMMIT --> PUT["Publisher 冻结待发内容<br/>带 expected_version、operation_id 提交"]
    PUT --> APPLY{"Linkd 发布结果"}
    APPLY -->|校验拒绝| FIX["保留已提交的本地修订<br/>显示失败原因，修正后再发"]
    APPLY -->|超时或回执丢失| CHECK["同一操作幂等重试<br/>读取当前 Published 或恢复 Pending"]
    APPLY -->|版本冲突| RELOAD["重读两侧当前版本<br/>只为仍有效的配置重新发布"]
    APPLY -->|成功| LIVE["不可变 Release 已写入<br/>Published 指向新版本"]
    CHECK -->|确认当前 Published 指向该操作| LIVE
    CHECK -->|已有更新版本| RELOAD
    RELOAD -->|需要发布| PUT
    LIVE --> USE["执行进程完整加载新版本<br/>新触发使用新规则"]
    USE -->|需要撤回| REVERT["选择历史快照<br/>以当前修订为基线创建新的本地修订"]
    REVERT --> VALID
```

| 情形 | KAC 显示什么 | Linkd 怎么处理 |
| --- | --- | --- |
| 本地提交失败 | 保存失败，可以重新编辑。 | 未投递。此前已发布的版本继续工作。 |
| 本地已提交，投递遗漏或 Linkd 暂不可用 | 已保存，待发布。发布状态以远端确认为准。 | 提交后投递遗漏由分页对账补偿。只有远端明确拒绝且未生效才能断定仍是上一版；回执丢失可能代表已成功，先按同一操作核实。 |
| 已发布，发现规则配置有误 | 用户可选择以前的快照，按当前权限和引用重新校验并保存。 | 若 r12/R8 已生效，将 r11 的内容保存为 r13 并发布 R9。r12/R8 的审计记录、在途窗口和已派工单仍可追查。 |

其中 r 表示 KAC 本地修订，R 表示 Linkd Release。任一执行进程装载失败时保留自己上一份完整规则，暴露实际装载版本；成功的发布回包只能证明远端已发布。现有运行恢复机制见 Linkd `internal/policy/service.go` 的 `Apply / finish` 和 `internal/controlplane/process/policy_publication.go`。

## 现有链路与 5.4 增量

| 取证点 | 可直接接续 | 5.4 要改的地方 |
| --- | --- | --- |
| KAC `linkd.configuration.sync_policy`、`_freeze_policy_publication`、`linkd.tasks.schedule_sync` | 按租户串行、事务提交后触发、冻结来源快照、远端 GET/比较/PUT、409 后重读、周期对账 | 从同一 `document` 产生五种 Release；新身份采用稳定 policy_id。旧 `kac-` 远端身份及旧 Release 保留可追溯映射。 |
| Linkd `internal/controlplane/api/policies.go`、`internal/policy/service.go`、`process/policy_publication.go` | `Scope/Record/Release`、操作摘要、存储 CAS、pending 恢复、分页扫描和历史按版本读取 | v1 的传输字段为 `type`，`schema_version=1`，主线编译器仅支持 suppression/shield/merge。DELETE 旧 body 也与 PUT 不同。增加分型 wire schema、五类编译和加载，读旧历史时按原版本解码。 |
| 丰富 `source_processors/shared_source_processors` | 保留内置 Processor、来源版本、租户选择、独立来源的接入发布 | 自定义丰富改由 `AlertEnrichPolicy` Release 供运行时按租户及来源读取，冻结来源版本与丰富 Release 的组合。共享 `built_in_bk` 的接入和公共 Processor 保留原所有者。 |
| Handle 派生分支 | 执行配置索引及独立进程已有读取入口 | 将五类中的 Handle Release 编译成该索引可消费的配置，保留历史执行版本；调度及状态引用详见[Handle](05-handle.md)。 |

[KAC 同步](../../../../../../src/kingeye/kac/linkd/configuration.py) · [提交后任务](../../../../../../src/kingeye/kac/linkd/tasks.py) · [现行集成规格第 7、8 节](../../../linkd-integration.md)

快捷屏蔽是带业务命令的调用。已有实现先同步取得指定策略的 `id/version/compiled.digest`，以请求锁冻结 `LinkdShieldRequest.command_body`，再对指定 Alert 下发命令。5.4 在本地提交后共用同一 Publisher 取得该次请求需要的准确 Release，超时按原 request_id 续办；不能拿后来最新版本补发、并行另发发布任务，或把指定告警变成同实例全部告警。[快捷屏蔽请求](../../../../../../src/kingeye/kac/linkd/quick_shield.py) · [冻结并提交命令](../../../../../../src/kingeye/kac/linkd/commands.py)

## 字段编译以用途为准

5.4 的三张目录表 `alert_field`、`kac_alert_field` 和 `kac_alert_field_mapping` 有设计和建库 SQL。当前 KAC 仍有 `AlarmFieldMap`、`policy_field_mappings`，Linkd 有 `KACFields`、`EventView/AlertView` 和内置读取逻辑。实施先交付真实目录及迁移；不能拿 SQL 种子或静态内置表声称生产已有 5.4 白名单。[三表定义和种子](../../alert_fields/p130_16212_kac_alert_fields.sql) · [现有字段模型](../../../../../../src/kingeye/kac/alarm_collect/models.py)

1. 遍历有效规则形状，收集所有字段用途，包括主子树、`valueRef` 另一端、`groupBy`、丰富的来源/目标/模板、Handle 选人和参数中明确声明的字段引用。普通流程字符串、原因和标签不能当路径解释。
2. 按 `(bk_tenant_id, key)` 在 `kac_alert_field` 查类型与身份，再按 `(bk_tenant_id, kac_alert_field_id, stage, usage)` 取已登记映射。`is_display`、名称、排序和别名不授予筛选或写权限。常量值先按目录类型校验，再编译。资产登记没有覆盖本次用途时返回带规则路径的错误。
3. `enrich/condition` 读有序补丁工作视图，`enrich/assignment` 写允许的目标。新触发抑制取 `policy_event/condition`，以选中等级的有效 Event 为输入；在已生成 Alert 上判断屏蔽、收敛、处理取 `policy_alert/condition`。主子引用分别绑定自己的 AlertView。当前三表若缺具体 stage 的登记，须由字段所有者补齐。聚合键、模板读取复用语义相同的读取用途，有不同数据合同的另经目录评审，不把投递 `kac_projection/output` 偷换成策略条件。
4. 把使用到的 `key, stage, usage, direction, method, type, path` 编入该次发布。`method=path` 按登记路径读写，`builtin` 交给当前阶段的已实现处理器。`$.title` 可供 `name` 读取，`alarm_time` 在 Event 和已有 Alert 的语义分别对应 `occurred_at` 与 `begin_at`。不能把所有字段都翻成同名 `labels`。旧 `read_path` 按存在性保留首个值，包括 null、false、0 和空串；没有等价阶段处理器的存量映射列入迁移清单。候选筛选、最终求值和预览从同一组绑定取值。
5. 用确定性 JSON 序列化计算绑定摘要：对象键递归稳定排序，保留类型、数组顺序和缺省/显式 null 的区别，KAC 和 Go 共享 golden fixture。Release 冻结所引用映射、版本化 builtin 语义标识和摘要。目录变动只为受影响策略重编新 Release，可用分页扫描或派生反向索引找到引用；在途窗口仍读原绑定。目录无法从历史时间复原时，输出缺失的版本。

## 拟议 v2 传输

新增 `PUT /api/v2/policies/{kind}/{id}` 和同路径 `GET/DELETE`；`GET .../releases/{version}` 读冻结配置。`kind` 使用五个完整 As Code 名，区分大小写。校验接口拟为 `POST /api/v2/policies/validate`，接收同版 `bk_tenant_id/kind/spec`，返回编译摘要或带 JSON Pointer 的错误，不预留版本、不落 Record/Release；离线校验运行同一版本的编译器和目录样本。发布时服务端用同一编译函数重新校验。保留 v1 旧读及排空能力，先投放读懂 v2 的 controlplane、Lifecycle、Handle，再按租户和 kind 切换唯一执行配置源。服务端 API 认证复用既有 KAC 服务身份，IAM 决定本地可管理范围。Web 不接受调用者自报租户覆盖认证。KAC 到 Linkd 的内部协议显式传租户。[现有 KAC 客户端](../../../../../../src/kingeye/kac/linkd/client.py)

| 字段 | v2 合同 |
| --- | --- |
| `schema_version` | 拟为整数 2，独立于 AST `apiVersion=kac.kingeye.io/v1alpha1`。运行端按版本和 kind 选 decoder；未知能力产生明确编译错误，继续服务最后完整 Release。 |
| `bk_tenant_id, kind, id` | 唯一执行身份。请求路径与正文 kind/id 一致。GET 用显式租户。每个 ControlPlane/worker 缓存键及变更通知带同一租户。 |
| `expected_version` | Linkd 当前 Record.revision；新建为 0。每个新操作最多推进一次。不能拿数据库主键、本地修订或时间戳替代。 |
| `operation_id` | 一个确定请求的幂等标识，绑定租户/kind/id/expected_version/操作、来源快照和请求摘要。对同一请求的传输重试复用。一次新的发布意图产生新标识。 |
| `spec` | PUT 的编译包：`policy` 是规范化完整 Envelope（含 scope、metadata、spec.rules），`field_bindings` 为本版使用的有序绑定，`bindings_digest` 为摘要，`updated_at` 为本地策略真实修改时刻，供仲裁。运行端按 kind 编译 typed then。DELETE 明确不带 spec，服务端由已有记录生成删除 Release。 |
| `origin` | 保留已实现的 `system/policy_type/policy_id/snapshot_id` 身份。v2 携带本地修订关联（建议显式 `source_revision`）；同一修订因目录变化重发时记录不同编译包摘要。 |
| 响应 | 返回含身份、`version/operation_id/request_digest/deleted/origin` 的 Release；GET Record 含 `revision/published/pending`。成功回包证明该版本已持久发布。要证明某消费实例已装载该版本，另读实例装载的 Release/摘要。 |

以屏蔽为例，租户 `t1` 发布 `night-maint`，本地修订 12、远端已发布 7。PUT 传 `expected_version=7` 和本次操作标识。编译包的 `policy.kind` 为 `AlertShieldPolicy`，`policy.scope.space` 取业务空间，`policy.spec.rules[0].then` 含 `decision=shield` 与原因。成功为 Release 8。两天后改名仍更新这个 ID；若同租户内另一个 kind 恰好同名同 ID，其 revision 与此无关。

| kind | 发布物的执行消费者 | 切换后如何避免执行两次 |
| --- | --- | --- |
| `AlertEnrichPolicy` | Enrich 有序规则，EventSource 继续管清洗和内置 Processor | 以来源绑定切换旧 embed 的自定义规则与新 Release。一次 Event 仅选一份自定义配置。 |
| `AlertSuppressionPolicy` | Lifecycle 去重后的防抖规则与状态 | 新触发选新规则，旧计数按已定窗口处置；不对同一原始告警重复计数。 |
| `AlertShieldPolicy` | Alert 屏蔽裁决、到期检查 | 保留已绑定 Release 的原因和标签。新告警只走选中的执行版；退出屏蔽续走收敛。 |
| `AlertConvergencePolicy` | 收敛匹配、主子关系和窗口 | 历史合成父/依赖屏蔽保留旧身份；切换后新绑定只进入对应的新方案。 |
| `AlertHandlePolicy` | `Handle` 进程，按 `priority` 和主动作建候选索引 | 控制面发布成功后进程原子替换索引；处置触发固定 Release。旧 Celery/分支 v1 路由依身份排空。 |

### 屏蔽样板的一次发布

以下 JSON 是拟议 PUT 的完整示例。测试租户和策略使用合成身份，`name` 在 `policy_alert/condition` 下取 `$.title` 的映射来自字段目录设计。绑定摘要对示例 `field_bindings` 以 UTF-8、无多余空白、键按字典序编码后取 SHA-256。此例没有外部资产或渠道调用。

```json
{
  "schema_version": 2,
  "bk_tenant_id": "t1",
  "kind": "AlertShieldPolicy",
  "id": "night-maint",
  "expected_version": 7,
  "operation_id": "246c3050-6fec-42ff-8c77-c23fa250dab9",
  "origin": {"system":"kac","policy_type":"AlertShieldPolicy","policy_id":"night-maint","snapshot_id":"fixture-12","source_revision":12},
  "spec": {
    "policy": {
      "apiVersion": "kac.kingeye.io/v1alpha1",
      "kind": "AlertShieldPolicy",
      "metadata": {"id":"night-maint","name":"夜间维护","enabled":true},
      "scope": {"space":"bkcc__2"},
      "spec": {
        "timezone":"Asia/Shanghai","timeBasis":"ingested_at",
        "rules":[{"id":"r-cpu","when":{"alert":{"field":"name","op":"eq","value":"CPU 高负载"},"schedule":{"windows":[{"type":"daily","startTime":"00:00:00","endTime":"06:00:00"}]}},"then":{"decision":"shield","reason":"机房维护","addTags":[]}}]
      }
    },
    "updated_at":"2026-12-01T00:00:00+08:00",
    "field_bindings":[{"key":"name","stage":"policy_alert","usage":"condition","direction":"read","method":"path","type":"text","path":"$.title"}],
    "bindings_digest":"sha256:e8d523c57c067379ba00c398ede4b8bb8f33ef756cca28bb83d3ef1441d62474"
  }
}
```

在同租户、同空间且标题相同的活动 Alert 上，入库时刻为 `05:59:59+08:00` 时命中 `r-cpu`，`06:00:01+08:00` 时仅范围预览命中。另一个租户同名告警两种模式都不能命中本策略。对同一请求重复 PUT 仍指向 Release 8；携原操作标识更换 reason 必须返回冲突。这个样板覆盖旧表单、字段映射、版本发布和双模式预览的第一阶段验收。

## 提交、失败及回滚

1. KAC 在同一数据库事务内保存 AST、索引及审计版本。用 `on_commit` 发送只含租户、kind、policy_id 的现有任务。事务失败不会投递。broker 在提交后失败，由已有的逐租户分页对账收敛。拟统一丰富到此协议；旧丰富在本地事务内调用远端且失败时报页面，API 如何向用户呈现变更列为[待确认事项](08-decisions.md)。
2. Publisher 用现有 Redis 锁原语按租户/kind/id 串行。冻结本次本地修订及确定的目录绑定，读远端 Record。已发布的 origin、配置及映射相同直接结束。锁丢失或超时仍靠 CAS 和来源修订防旧任务覆盖新版本。若远端已是更高的本地修订，过时任务结束并重新按当前修订对账；同修订的新旧目录包冲突则重读目录、重算。禁止收到 409 后只改 expected_version 重放旧 body。
3. Linkd 严格解析、校验并编译，复用 `policy.Service.Apply` 的操作摘要 → 预留 Pending → 持久化不可变 Release → CAS 推进 Published。不同版本的编译器须在 Release 标注和读取处分派。中途崩溃时恢复器继续本次发布。worker 构建完整不可变索引后一次替换；加载失败继续用上一份完整索引并暴露滞后版本，不能加载半棵树。
4. 明确依赖断开/超时按现有有限重试处理，之后记录本轮失败并由对账继续；版本冲突重读双方；结构/字段错误回到具体修订和路径。网络结果不明时，先用同一 operation_id、expected_version 和字节等价的完整请求重试。即使收到成功回包也需核对当前 Published；重复操作可以返回旧 Release。KAC 保存成功、发布成功和进程已加载均可独立查询，沿用管理接口呈现约定。
5. 停用以新 Release 保留 `metadata.enabled=false` 并从新候选中移除。已有远端且目录资产刚删除时，允许从最后校验过的发布内容派生停用（注明其来源和今回停用修订），避免停用依赖重新解出失效资产。删除软标的 KAC 行对应 Linkd `deleted=true` tombstone；当前身份与历史 Release 继续可查。幂等删除已删除项成功，不为从未发布的记录创活动版本。完整对账仅处理明确由 KAC 管辖的集合，分页一页无 items 但仍有 next 要继续，局部失败不作差异删除。
6. 应用级撤回复制选定历史 AST 为一个新的本地 revision，经校验发布新 Release；不倒写 Published、不撤销已发工单或已提交处置。原始 Release 和字段绑定仍供原任务读取。若目录不再支持原配置，说明不能重建的引用，由负责人恢复目录或改草稿。切表后软件降级的停写与数据恢复条件另见[存储迁移](01-storage-migration.md)。

**完整对账的集合和成本。** 拟提供 `GET /api/v2/policies?bk_tenant_id=…&kind=…&after=…&limit=…`，按稳定 ID 返回 `items/next`，条目含身份、`origin.system`、revision/published/deleted。v2 管辖范围按经认证的 KAC 发布来源及迁移映射识别；原生策略、v1 历史或来源不明的资源均不可凭同名或旧前缀删除。当前 `reconcile_configuration` 会把本地 PK 放入 set、累积多页远端数据。v2 拟用有界主键扫描，并将完整读取期间发现的差异候选临时落在分页暂存中；全部页和本地转换成功后按租户逐批复查主表、来源和远端 revision，再用 CAS 删除。任一页失败仅保留诊断，不执行本轮差异删除。

绑定、窗口、Handle 执行和历史处置记录持有 `(tenant,kind,id,release,rule_id)` 或能无歧义解出的原身份。停用/删除影响后续匹配；已建屏蔽按失效重检，已计数防抖、主子关系、合成旧窗口按各自规则结清，Handle 按命中快照完成待办。回收 Release 前逐类验证无在途和历史读取依赖。跨发布、跨运行表没有分布式回滚。
