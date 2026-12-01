---
title: Kingeye 5.4 告警策略 As Code 技术细节设计
module: kac
updated: 2026-12-01
---

# Kingeye 5.4 告警策略 As Code 技术细节设计（L3）

KAC 管理五类策略的一份声明式正文，Linkd 按发布版本执行。告警处理落在 KINGEYE-112 已有的独立 `Handle` 进程：它选择主动作、冻结命中版本、安排工单、自愈、通知及升级。KAC 可以适配外部平台协议，不参与第二次择策。本文是实施设计；分支已实现的范围和 5.4 要补的能力分别列在对应章节。

## 设计从哪里读

| 实施问题 | 设计入口 |
| --- | --- |
| 五类共表怎么查，正文为什么用 document，旧快照和存量策略怎么迁？ | [单表、IAM 与滚动迁移](01-storage-migration.md) · [旧表逐字段去向](01-legacy-mapping.md) |
| 保存在哪一层校验，表单如何指出错误？ | [保存流程图、错误示例与表单编解码](02-form-validation.md) |
| 保存成功后如何发布，哪一步能回滚？ | [发布流程图、失败处理与版本](03-publication.md) |
| 现有 Linkd 解析器能复用什么，As Code rules 需要改哪里？ | [公共求值库与 AST 适配](04-runtime.md) · [四个前置阶段的执行与状态](04-stages.md) |
| Handle 如何执行四种动作，三张 v2 表还要不要建？ | [Handle 架构图、执行记录与回调](05-handle.md) |
| 想看匹配范围、模拟某天的处理或调试丰富草稿，分别看什么？ | [三个使用示例与 Dry-Run 合同](06-preview.md) |
| 有哪些验证手段和用例，哪些结论必须在真实环境核验？ | [验证方法、样例与验收矩阵](07-delivery.md) · [待确认事项与架构风险清单](08-decisions.md) |

## 业务依据与代码基线

业务定义取自[父规格](../README.md)与[丰富](../alert-enrich.md)、[抑制](../alert-suppression.md)、[屏蔽](../alert-shield.md)、[收敛](../alert-convergence.md)、[处理](../alert-handle.md)。5.4 的实现约束还包括本轮明确的单表 SSOT 和 Linkd Handle 接管。旧代码、旧表及历史讨论用于判断复用和迁移，不据此新增业务限制。[Kingeye 工程约束](../../../../../../AGENTS.md) · [多租户](../../../../../development/multi_tenancy.md) · [分批迁移容量](../../../../../development/data-migration-capacity.md) · [现行 KAC/Linkd 集成](../../../linkd-integration.md)

| 证据 | 结论及复核位置 |
| --- | --- |
| Kingeye `develop/5.4.0@e33d940a8126`，对照本地 5.3 引用 `fa29641c71a4` | 四个旧 `BasePolicy` 主表、来源丰富配置、场景子表、IAM 和 Web 接口有实际实现。5.4 父子规格和 11 月 v2 存储稿按工作区文件读取，不暗示该 SHA 已包含这些文档。 |
| datalink `feat/linkd-2.x-dev@06ddbfdc5a1b`，源码前缀 `pkg/linkd/` | 当前 checkout 有 Event/Alert、enrich、suppression/shield/merge、策略编译/发布和若干预览入口。规则语法、阶段边界和有状态副作用与 5.4 均有差异。仓库约束见该 checkout 的 `pkg/linkd/AGENTS.md`。 |
| 独立任务仓 `feat/kingeye-112-linkd-execute@c18bdf9f50e5`，配套 Kingeye `feat/kingeye-112-kac-execute@f1de0f78b111` | 前序会话与源码均指向 `linkd run handle`。独立命令、目录、冻结、执行归属及存储适配器是接续起点。分支来源、提交路径和历史会话定位见 [Handle 取证](05-handle.md)。 |
| Kingeye 2026-11-24 [v2 存储讨论稿](../../../../../architecture/kac-execute-policy-storage.md) | 建议不按讨论稿新建三张 v2 物理表。配置并入统一策略主表；Handle 优先复用已有运行记录保存升级和提醒进度，有持久化缺口再补。原稿是历史设计。 |

## 数据所有权

| 对象 | 谁写、何时读 | 跨边界传什么 |
| --- | --- | --- |
| Canonical Policy AST、投影索引、本地修订和审计 | KAC Policy Service 唯一写。页面、Git 导入、迁移都通过同一配置合同。 | 用户可编辑的 `apiVersion, kind, metadata, scope, spec`。`bk_tenant_id` 为已认证传输上下文；`tests` 是离线样例。 |
| 字段、空间、来源、模型、关系、标签、日历、人员和外部流程 | 各资产所有者维护。KAC 校验可见性并提供所需目录；Linkd 只读取本租户的版本/有效数据。 | 已登记的稳定身份、必要字段及用途、可复核的版本/查询时间。 |
| 编译结果与策略 Release | Linkd controlplane 按 CAS 发布。Lifecycle 和 Handle 读不可变快照。 | 租户、kind、policy/rule ID、发布版本、来源修订/绑定摘要。 |
| 原始事实、有效视图、活动告警和窗口 | Linkd 维护 Event、Alert、运行关系和时间。5.4 的 Raw Alert 是业务阶段名；实际读取原始 Event 及选定等级，区分不可变输入和有序补丁工作视图。 | 状态变更携带稳定告警/事件/动作身份。当次运行记录引用真实生效版本。 |
| 处置实例、待办、审批与外部命令 | Handle 冻结决策并推进。Lifecycle 负责实际告警关闭。工单、自愈、渠道分别回执外部事实。KAC 保存/读取其负责的展示投影和历史。 | 调用传 tenant、触发和命令身份；回执关联原外部任务、原处置轮次。 |
| Dry-Run | KAC 枚举有权限的数据，Linkd 运行与生产相同的编译、求值和阶段决策，只写请求私有状态。 | 返回是否可评估、匹配节点、时钟、版本、状态与拟执行动作。 |

## 从保存到执行

```mermaid
sequenceDiagram
    actor U as 页面或 As Code 调用者
    participant K as KAC 控制面
    participant A as 租户资产目录
    participant D as KAC 策略库
    participant C as Linkd controlplane
    participant L as Linkd Lifecycle
    participant H as Linkd Handle
    participant X as 外部执行适配器
    U->>K: 提交表单或 AST 及编辑修订
    K->>A: 校验空间、字段用途与动作引用
    K->>C: 用目标版本编译器只读校验
    K->>D: 原子保存 document、索引、修订和审计
    K-->>U: 本地策略身份及修订
    K->>C: 提交后按租户发布，携带 expected_version 与 operation_id
    C-->>K: 返回不可变 Release
    C-->>L: 加载该租户的阶段规则
    C-->>H: 加载该租户的处理规则
    L->>L: 原始告警丰富、去重、防抖、生成告警、屏蔽、收敛
    opt 产生需要处置的活动告警触发
        L->>H: 稳定 action_id、Alert 及评估依据
        H->>H: 仲裁、冻结、记录任务
        H->>X: 以稳定命令身份调用
        X-->>H: 已受理、外部 ID 或回调
        H->>L: 需要关闭时提交关闭命令
        H-->>K: 处置投影与可追溯记录
    end
```
