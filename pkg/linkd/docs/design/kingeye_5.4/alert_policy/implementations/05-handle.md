---
title: Linkd Handle 告警处理与处理插件开发设计文档
module: linkd-handle
updated: 2026-12-02
---

# Linkd Handle 告警处理与处理插件开发设计文档

> **文档定位**：本文是 Kingeye 5.4「告警处理策略（`AlertHandlePolicy`）」面向研发与架构评审的开发设计文档，结合 [5.4 告警处理策略规格](../alert-handle.md)、[通用 As Code 规范](../README.md) 以及 Linkd 总体架构 [architecture.md](../../../architecture.md)，系统定义 `Handle` 进程在 Linkd 体系中的架构位置、处理插件架构（Python Runtime）、内部模块分层、四大动作完整状态机、存储所有权与外部回调协议。
>
> **关联文档**：策略发布协议见 [03-publication.md](03-publication.md)，公共求值内核见 [04-runtime.md](04-runtime.md)，验收用例见 [07-delivery.md](07-delivery.md)，待确认事项见 [08-decisions.md](08-decisions.md)。
>
> **架构边界修订（2026-12-09）**：Linkd 2.0 已确立**告警源插件完全外部化**原则——Linkd 不再承担告警源插件管理、插件运行时（Python Runtime）及主动采集调度，仅作为统一标准告警接收端（无感知上游是外部插件推送还是用户/监控系统直推）。下文涉及“上游告警源插件与处理插件共用 Linkd 侧 Python Runtime”的表述以 [Linkd 2.0 全量配置格式规范](../../linkd-2.0-config-specification.md) 为准，处理侧外部原子动作统一通过 `handle.action_executor` 抽象对接。

**快速导航**：[1. 核心定位与五方边界](#1-核心定位与五方边界) · [2. Handle 与处理插件在 Linkd 的整体架构](#2-handle-与处理插件在-linkd-的整体架构) · [3. 处理插件架构专项设计](#3-处理插件架构专项设计) · [4. Handle 进程内部模块设计](#4-handle-进程内部模块设计) · [5. 核心处理链路与决策冻结](#5-核心处理链路与决策冻结) · [6. 四大处置动作与完整状态机](#6-四大处置动作与完整状态机) · [7. 数据存储与所有权](#7-数据存储与所有权) · [8. 跨边界接口与可靠回调](#8-跨边界接口与可靠回调) · [9. 部署、多租户与平滑切流](#9-部署多租户与平滑切流) · [10. 工程基线与改造清单](#10-工程基线与改造清单)

---

## 1. 核心定位与五方边界

5.4 的完整告警链路打通为：**告警源插件接入（Linkd 采集 + Python Runtime）→ Linkd 生命周期（Cleaner + Lifecycle）→ Linkd 处置编排与处理插件（Handle + Python Runtime）**。

| 角色 / 组件 | 核心职责（做什么） | 明确边界（不做什么） |
| --- | --- | --- |
| **KAC 控制面与页面** | 管理单表 `AlertHandlePolicy`、表单 ⇄ AST 转换、静态校验、IAM 鉴权、发布策略与插件包管理、承接页面人工操作路由、展示告警与处置详情 | 不做在线策略第二次择策；不直接决定工单/自愈结束后是否关闭告警 |
| **Linkd Control Plane** | 策略 v2 编译与不可变 Release 发布、告警源与采集调度、集群后台维护任务、暴露管理 API | 不承载高并发外部处置调用与长耗时插件执行 |
| **Linkd Lifecycle** | 维护 Event 与 Alert 权威事实、执行丰富/去重/抑制/屏蔽/收敛、产出稳定处置触发、落盘真实关闭终态与监控恢复事实 | 不关心分派人选、插件调度、审批、工单或自愈进度 |
| **Linkd Handle（处置编排宿主）** | 消费处置触发、仲裁并冻结策略与插件版本、执行内置动作（分派/关闭/审批/人工命令）、渲染步骤参数并调度处理插件、持久化执行记录、跟踪回调/轮询与异步 Worker、写回展示投影 | 不修改告警核心事实（标题/内容/对象/来源）；不绕过 Lifecycle 私自写 Alert 终态 |
| **Python Runtime（插件运行时）** | 常驻插件执行服务；与告警源插件共用插件加载器、多版本注册表与执行进程池；按绑定版本执行处理插件，短调用返回同步结果或外部任务引用并即刻释放执行槽 | **无状态沙箱**：不持有 Linkd 业务存储、告警状态机、长任务定时器或 Kafka/Lifecycle 连接 |

---

## 2. Handle 与处理插件在 Linkd 的整体架构

下图从**全链路全局视角**呈现 `Handle` 与 **`Python Runtime（处理插件）`** 在 Linkd 体系中的位置，同时展示其与上游告警源插件共用 Python Runtime 运行机制的对称设计：

```mermaid
flowchart TB
    subgraph KAC_CP["KAC 控制面与页面（配置 / 插件管理 / 展示）"]
        WebUI["告警管理 / 策略配置 / 人工操作页面"]
        PolicySvc["Policy Service<br/>单表 AlertHandlePolicy SSOT<br/>AST 校验 & Publisher"]
        PluginMgr["插件发布与版本管理<br/>来源插件包 / 处理插件包"]
        DispRoute["人工处置路由<br/>disposition-owner / operation"]
    end

    subgraph Linkd["Linkd 核心平台（Go 宿主进程群）"]
        CP["Control Plane<br/>linkd run control-plane<br/>策略 v2 编译发布 / 采集调度 / 维护"]
        Ingest["采集接入服务<br/>HTTP 推送 / Collector Worker<br/>按绑定版本调用来源插件 → Kafka"]
        Cleaner["Cleaner<br/>linkd run cleaner<br/>标准化 → Event 落库 → Mailbox"]
        Lifecycle["Lifecycle<br/>linkd run lifecycle<br/>丰富 / 去重 / 抑制 / 屏蔽 / 收敛 / 真实关闭"]
        Handle["Handle（处置编排宿主）<br/>linkd run handle<br/>仲裁冻结 / 内置动作 / 插件步骤编排 / 执行记录 / Worker"]
    end

    subgraph PyRuntime["Python Runtime（常驻插件运行时 · 共用加载器/注册表/进程池）"]
        Loader["热加载器与多版本注册表<br/>按「插件名 + 版本」隔离登记<br/>新版本就绪可绑定，旧版继续服务在途"]
        SrcPlugin["告警源插件入口<br/>push / pull / recovery<br/>(来源协议：events + proposed_state)"]
        ActPlugin["处理插件执行入口<br/>ticket / heal / analysis<br/>(独立处理协议 · 调用结束即释放执行槽)"]
    end

    subgraph Infra["消息与持久化基础设施"]
        Kafka[("Kafka<br/>来源事件通道")]
        Redis[("Redis<br/>Mailbox / alertqueue Stream<br/>告警分布式租约 / 滑窗")]
        LinkdStore[("Linkd Store<br/>Elasticsearch<br/>Event / Alert / Policy Release")]
        ExecDB[("Linkd 执行记录 & 共享运行库 MySQL<br/>execute_owners / execute_decisions<br/>步骤执行记录 / 升级 / 提醒 / 工单 / 自愈")]
        KACES[("KAC Elasticsearch<br/>alarm_event 投影<br/>AlertLog / NotifyDetails")]
    end

    subgraph External["只读依赖与外部系统"]
        Assets["只读依赖资产<br/>OneModel / 共享日历 Calendar<br/>值班组 / 组织 / 通知模板"]
        ExtSys["外部业务系统<br/>工单系统 / 自愈平台(SOPS) / 分析服务"]
        NotifyCh["通知渠道与群机器人<br/>企微 / 邮件 / 短信 / Webhook"]
    end

    %% 插件发布与策略控制流
    PluginMgr -.->|"发布通知 / 取包"| Loader
    Loader -.->|"可用版本目录"| PolicySvc
    Loader -.->|"按版本取入口"| SrcPlugin
    Loader -.->|"按版本取入口"| ActPlugin
    WebUI -->|"配置策略与插件绑定"| PolicySvc
    PolicySvc -->|"PUT /api/v2/policies"| CP
    CP -->|"写入不可变 Release"| LinkdStore
    CP -.->|"热更新 Policy Catalog"| Handle
    CP -.->|"下发来源与采集调度"| Ingest

    %% 上游数据流
    Ingest -->|"调用来源插件"| SrcPlugin
    SrcPlugin -->|"事件 + 候选游标"| Ingest
    Ingest -->|"发布来源事件"| Kafka
    Kafka --> Cleaner -->|"入队 Mailbox"| Redis -->|"领取"| Lifecycle
    Cleaner -->|"保存 Event"| LinkdStore
    Lifecycle -->|"读写权威 Alert"| LinkdStore
    Lifecycle -->|"发布轻量处置触发 (alertqueue)"| Redis

    %% Handle 核心数据流与插件调用
    Redis -->|"消费触发 & 抢占告警租约"| Handle
    Handle -->|"读取实时 Alert 快照"| LinkdStore
    Handle -->|"读写冻结决策与执行记录"| ExecDB
    Handle -->|"只读解析目标 / 日历 / 当班人"| Assets
    Handle -->|"调度处理插件步骤 (租户/Alert/参数)"| ActPlugin
    ActPlugin -->|"执行外部操作"| ExtSys
    ExtSys -->|"同步结果 / 外部任务引用"| ActPlugin
    ActPlugin -->|"返回结果或任务引用并释放槽位"| Handle

    %% 回调、人工操作、关闭闭环与投影
    ExtSys -.->|"受信异步回调"| Handle
    WebUI -->|"手动分派 / 认领 / 响应 / 审批 / 手动关闭"| DispRoute
    DispRoute -->|"POST /internal/handle/disposition-operation"| Handle
    Handle -->|"要求关闭时提交 CloseAlertCommand"| CP
    CP -->|"推进 Alert 真实关闭终态"| Lifecycle
    Handle -->|"按场景/轮次外发"| NotifyCh
    Handle -->|"写回处置投影 / 分析结果 / 日志"| KACES

    classDef core fill:#e8f1ff,stroke:#3b7ddd,stroke-width:1.5px;
    classDef handleNode fill:#e6f7ef,stroke:#1f9d63,stroke-width:2.5px;
    classDef plugin fill:#f3ecff,stroke:#7c4dff,stroke-width:2px;
    classDef control fill:#eef2f7,stroke:#5c7080,stroke-width:1.3px;
    classDef store fill:#fff7e6,stroke:#d9822b,stroke-width:1.5px;
    classDef ext fill:#f7f7f8,stroke:#6c757d,stroke-width:1.2px;

    class Ingest,Cleaner,Lifecycle core;
    class Handle handleNode;
    class Loader,SrcPlugin,ActPlugin,PluginMgr plugin;
    class CP,PolicySvc,DispRoute,WebUI control;
    class Kafka,Redis,LinkdStore,ExecDB,KACES store;
    class Assets,ExtSys,NotifyCh ext;
```

#### 全局架构的四个核心设计原则

1. **两端对称、共享底座的插件体系**：告警源接入（输入侧）与告警处理（输出侧）复用同一套 `Python Runtime` 基础设施（包分发、热加载器、多版本注册表、执行进程池与超时/内存预算），大幅降低插件生态维护成本；但**是否同池部署按容量实测决定**，线上高吞吐场景可拆分为独立的 `source-runtime` 和 `action-runtime` 进程池实现故障隔离。
2. **协议严格解耦**：告警源插件专属的 `events`、`proposed_state` 游标语义保持在来源协议内；处理插件使用独立的执行协议，只面向“单步动作执行（返回同步分析结果或外部任务引用）”和“按外部引用查状态”。
3. **宿主掌控状态，插件即用即放**：Linkd Handle 始终作为唯一编排宿主，掌握策略版本、审批状态、步骤状态、外部任务引用与超时防重；Python 插件不等待外部工单审批或长达数十分钟的自愈流程，创建任务拿到引用后**立即返回并释放 Python 执行槽**。
4. **单向关闭闭环不变**：无论由内置 `auto_close`、人工手动关闭，还是由工单/自愈插件结算触发的同步关闭，最终都经 `CloseAlertCommand` 交由 **Lifecycle** 确认并落盘 Alert 真实关闭终态。

---

## 3. 处理插件架构专项设计

本节明确处理插件的全生命周期、运行时协议与宿主编排契约。

### 3.1 处理插件全生命周期架构图（发布 → 热加载 → 策略绑定 → 编排执行 → 状态跟踪）

```mermaid
flowchart LR
    subgraph Publish["A. 插件发布与热注册（虚线：版本控制流）"]
        P1["发布处理插件<br/>插件包、名称、版本、入口<br/>更新时通知在线 Runtime"]
        P2["Python Runtime 热加载与注册<br/>导入处理入口，登记类型/版本/动作能力<br/>加载失败不影响旧版；旧版继续服务在途"]
        P3["处置策略绑定<br/>例：自动转工单 → ticket 2.0<br/>配置动作、参数模板与审批条件"]
    end

    subgraph Runtime["B. Linkd 编排与插件执行（短调用释放执行槽）"]
        R1["Alert 状态变化<br/>Lifecycle 产生处置触发<br/>普通重复事件由生命周期归并"]
        R2["Linkd 处置编排 (Handle)<br/>匹配策略 → 渲染步骤参数<br/>需审批步骤获批后调度<br/>冻结本次动作、步骤与插件版本"]
        R3["处理插件执行入口 (Python)<br/>按绑定版本领取调用<br/>接收租户、Alert 与步骤参数<br/>调用结束即释放执行槽"]
        R4["外部系统<br/>工单系统 / 自愈平台 / 分析服务<br/>建单 / 启动流程 / 查态 / 辅助分析"]
    end

    subgraph Track["C. 宿主执行记录与结果结算"]
        T1["Linkd 执行记录<br/>保存同步结果、外部任务引用与步骤状态<br/>通过回调或按引用查询跟踪异步任务<br/>建任务超时先核实防重复"]
        T2["处置结果与告警状态<br/>分析结果归档；失败可转手动处理<br/>策略要求关闭时提交 Lifecycle 处理"]
    end

    %% 版本与绑定流
    P1 -.->|"发布通知 / 取包"| P2
    P2 -.->|"可用插件版本"| P3
    P2 -.->|"按版本取处理入口"| R3
    P3 -.->|"步骤与版本绑定"| R2

    %% 执行与数据流
    R1 -->|"告警处置动作"| R2
    R2 -->|"调度处理步骤 (HTTP/RPC)"| R3
    R3 -->|"执行外部操作"| R4
    R4 -->|"同步结果 / 外部任务引用"| R3
    R3 -->|"返回结果或任务引用"| R2

    %% 记录与异步跟踪
    R2 -->|"记录本次执行意图与回执"| T1
    R4 -.->|"外部回调 / 按引用查询"| T1
    T1 -->|"最终处置结果与关闭命令"| T2

    classDef pub fill:#f3ecff,stroke:#7c4dff;
    classDef host fill:#e8f1ff,stroke:#3b7ddd;
    classDef exec fill:#e6f7ef,stroke:#1f9d63;
    classDef ext fill:#fff7e6,stroke:#d9822b;

    class P1,P2,P3 pub;
    class R1,R2,T1,T2 host;
    class R3 exec;
    class R4 ext;
```

### 3.2 插件能力分类：同步归档 vs 异步任务引用

| 插件类型 | 典型场景 | 核心能力方法（动作能力声明） | 执行与返回模型 | 宿主后续跟踪方式 |
| --- | --- | --- | --- | --- |
| **辅助分析插件 (`analysis`)** | 根因定位、关联指标/日志诊断、AI 摘要 | `analyze` | **同步返回**：在请求预算内直接返回结构化分析结果（摘要、证据、建议） | Linkd 归档至执行记录与告警详情，不阻塞主状态机；超时/失败记录诊断信息 |
| **工单插件 (`ticket`)** | ITSM、Jira、ServiceNow、自研工单 | `create_ticket`、`query_ticket`（可选 `parse_callback`） | **异步任务引用**：建单后返回 `external_id` 与外部链接，**立即释放 Python 执行槽** | Linkd 保存外部单号；由第三方回调或 `TicketPollingWorker` 按引用调用 `query_ticket` 结算 |
| **自愈插件 (`heal`)** | 蓝鲸 SOPS、Ansible、自定义运维自动化 | `create_task`、`start_task`、`query_task`（可选 `lookup_by_op_id`） | **异步任务引用**：按阶段建/启任务返回 `external_task_id`，**立即释放 Python 执行槽** | Linkd `HealingWorker` 持久化推进阶段状态机，结合回调/轮询与 `retryTimes` 结算 |
| **通知渠道插件 (`notify`，可选扩展)** | 自定义企微/飞书/钉钉/Webhook 通道 | `send_message`（可选 `query_delivery`） | **同步送达回执**：按批次/收件人返回逐条送达状态 | Linkd `NotifyWorker` 按细粒度送达键记账，局部失败仅重试失败收件人 |

### 3.3 Handle ↔ Python Runtime 调用协议契约

1. **宿主发往 Python Runtime（`POST /action/execute`）**：
   - **路由锚点**：`plugin_name`、`plugin_version`（来自本轮冻结决策，**绝不在途漂移到最新版本**）、`capability`（如 `create_ticket` / `query_ticket` / `analyze`）。
   - **可信上下文**：`bk_tenant_id`、`alert_id`、`action_id`、`step_id`、`operation_id`（透传给外部系统作幂等键）。
   - **最小载荷**：已由 Handle 渲染完成的 `params`、当前步骤所需的脱敏 `alert_context` 视图、引用凭据/连接参数（运行日志禁止落盘凭据原文）。
   - **硬预算**：单次调用携带明确超时（`timeout_ms`）与最大响应字节限制；超时由宿主取消并按“结果未知”分支处理。
2. **Python Runtime 返回给宿主**：
   - `outcome`：`succeeded`（同步结果就绪） | `accepted`（异步外部任务已受理，附 `external_ref`） | `rejected`（对端明确业务拒绝，附 `error_code / reason`） | `unknown`（外部超时/网络断连，结果未明）；
   - `external_ref`：`{ provider, external_id, external_url, status, raw_version }`；
   - `analysis_result`（仅分析插件）：结构化诊断数据与附件引用。
3. **热加载与多版本安全规则**：
   - 新版本插件包发布后，Runtime 加载校验入口类与能力清单，成功后在注册表登记 `(plugin_name, version)` 并上报“版本就绪”；
   - 加载或校验失败时**拒绝注册，不影响既有版本继续提供服务**；
   - 只有版本处于“就绪”状态时，策略配置才能绑定该版本；
   - 策略升级插件版本（如 `1.0 → 2.0`）时，**已触发并在途的工单/自愈实例**的 `query_ticket / query_task` 仍路由到冻结的 `1.0`，直到在途实例全部清零后才允许下线回收旧版本。

### 3.4 与 `AlertHandlePolicy` As Code 的平滑演进

- **向后兼容现有 `alert-handle.md` 配置**：当前 `create_ticket` 的 `ticketSystemId / ticketFlowId` 与 `auto_heal` 的 `healFlowId` 保持原有字段不变；在系统资产目录中将具体工单系统或自愈平台关联到对应的 `pluginRef`（`{ name, version }`），编译发布到 Linkd 时由编译器自动展开并冻结本次使用的插件版本。
- **为“辅助分析”预留标准扩展位**：后续若产品在策略配置中开放辅助分析步骤，可在 `spec.rules[].then` 增补可选 `preSteps[]` 或 `analysis` 插件步骤声明（复用同一 `pluginRef + params` 契约），无需改造 Handle 编排内核或插件运行时协议。

---

## 4. Handle 进程内部模块设计

`linkd run handle` 进程内部拆分为 **5 层架构**，在处置编排层清晰区分**内置动作执行器**与**插件步骤调度器（`PluginStepDispatcher`）**：

```mermaid
flowchart TB
    subgraph Entry["1. 接入与配置同步层"]
        StreamC["Redis Stream Consumer<br/>消费 Lifecycle 处置触发<br/>多 lane 并发 / PEL 恢复"]
        HTTPAPI["Internal HTTP API<br/>/internal/handle/disposition-operation<br/>/internal/handle/callbacks"]
        CatSync["Policy Catalog Syncer<br/>订阅 Control Plane v2 Release<br/>原子热替换不可变策略与插件版本绑定"]
    end

    subgraph Core["2. 路由、求值与决策冻结层"]
        Router["OwnershipRouter<br/>按部署/租户/告警确认执行归属<br/>kac_only | dual | linkd_only"]
        Lease["AlertLeaseManager<br/>按 (bk_tenant_id, alert_id)<br/>抢占 Redis 分布式租约"]
        Eval["公共策略求值内核（复用 internal/policy）<br/>scope.space 硬过滤<br/>TargetResolver + AlertTreeMatcher<br/>ScheduleCalendarEvaluator(含日历)"]
        Freezer["Arbitrator & DecisionFreezer<br/>五级仲裁 + 冻结策略版本、步骤与插件版本<br/>条件写入 execute_decisions"]
    end

    subgraph Orchestrator["3. 处置编排层（内置动作 vs 插件步骤）"]
        BuiltinExec["内置动作执行器（Go 原生）<br/>CloseExecutor (auto_close)<br/>DispatchExecutor (dispatch / 兜底未分派)<br/>ManualExecutor (手动分派/认领/响应/审批/手动关闭)"]
        PluginDisp["插件步骤调度器 (PluginStepDispatcher)<br/>参数模板渲染 → 审批门禁检查<br/>固定插件版本 → 调 Python Runtime<br/>持久化步骤记录与外部任务引用"]
        Settler["统一结果结算器 (ExecutionSettler)<br/>归档分析结果 / 归并回调与轮询<br/>失败转自愈失败→手动 / 完成按需提交关闭"]
    end

    subgraph Workers["4. 后台异步调度 Worker 群（按租户游标有界领取）"]
        WUpgrade["UpgradeWorker<br/>分派超时升级推进"]
        WRemind["ReminderWorker<br/>延迟首发 + 未响应/未关闭提醒"]
        WHeal["HealingWorker<br/>按冻结插件版本推进 SOPS/自愈阶段与重试"]
        WTicket["TicketPollingWorker<br/>按外部任务引用调插件查单结算"]
        WNotify["NotifyWorker<br/>按场景/轮次/收件人外发与局部重试"]
    end

    subgraph Ports["5. 存储与外部端口适配层 (Ports & Adapters)"]
        GormDB["GORM Storage Adapter<br/>MySQL 单连接池<br/>归属/冻结/步骤记录/分派/升级/提醒/工单/自愈"]
        PyClient["Python Runtime Client<br/>POST /action/execute<br/>版本路由 / 超时预算 / 响应大小硬上限"]
        LifeCli["Lifecycle Close Client<br/>提交 CloseAlertCommand"]
        ProjWriter["KAC Projection & Log Writer<br/>写 ES alarm_event / AlertLog / NotifyDetails"]
        AssetDS["Read-Only DataSources<br/>值班 / 人员 / 组织 / 日历 / OneModel"]
    end

    StreamC --> Router -->|"属于 Handle"| Lease
    HTTPAPI -->|"人工命令 / 外部回调"| Lease
    CatSync -.->|"提供不可变 Release"| Eval

    Lease --> Freezer
    Freezer -->|"首次触发求值"| Eval
    Eval --> AssetDS
    Eval --> Freezer
    Freezer -->|"读写冻结决策"| GormDB

    Freezer --> BuiltinExec
    Freezer --> PluginDisp
    BuiltinExec -->|"审批通过放行插件步骤"| PluginDisp

    PluginDisp -->|"先落步骤意图"| GormDB
    PluginDisp -->|"短调用"| PyClient
    PyClient -->|"返回同步结果或外部引用"| Settler
    Settler -->|"更新步骤与执行记录"| GormDB
    Settler -->|"策略要求关闭"| LifeCli
    BuiltinExec -->|"auto_close / 手动关闭"| LifeCli

    WUpgrade -->|"到期抢锁重检"| Lease
    WRemind --> GormDB
    WRemind --> WNotify
    WHeal -->|"推进外部任务"| PyClient
    WHeal --> Settler
    WTicket -->|"按引用查单"| PyClient
    WTicket --> Settler

    BuiltinExec -.-> WNotify
    Settler -.-> WNotify
    WNotify --> ProjWriter
    BuiltinExec --> ProjWriter
    Settler --> ProjWriter

    classDef entry fill:#eaf3ff,stroke:#4285d4;
    classDef core fill:#e6f7ef,stroke:#1f9d63;
    classDef orch fill:#fff4df,stroke:#d9822b;
    classDef worker fill:#f3ecff,stroke:#7c4dff;
    classDef port fill:#f7f7f8,stroke:#6c757d;

    class StreamC,HTTPAPI,CatSync entry;
    class Router,Lease,Eval,Freezer core;
    class BuiltinExec,PluginDisp,Settler orch;
    class WUpgrade,WRemind,WHeal,WTicket,WNotify worker;
    class GormDB,PyClient,LifeCli,ProjWriter,AssetDS port;
```

#### Go 包目录组织

```text
pkg/linkd/internal/handle/
├── process/              # 进程装配：Stream 消费、HTTP 服务、Catalog 订阅、Worker 监督
├── ownership.go          # OwnershipRouter（kac_only / dual / linkd_only）
├── execute.go            # 主入口 ExecuteSender：抢锁 → 查冻结决策 → 公共求值仲裁 → 动作分发
├── execute_close.go      # auto_close 内置关闭与 CloseAlertCommand 封装
├── execute_dispatch.go   # dispatch 首派、无策略兜底、延迟/提醒/升级登记
├── execute_manual.go     # 人工命令处理（手动分派、认领、响应、审批、手动关闭、手动自愈）
├── execute_upgrade.go    # 分派超时升级推进与并发状态检查
├── plugin_dispatcher.go  # 插件步骤参数渲染、版本冻结、短调用调度与超时核实
├── plugin_client.go      # Python Runtime HTTP/RPC 客户端（复用预算与取消传播）
├── execute_ticket.go     # create_ticket 编排、回调/轮询统一结算
├── execute_heal.go       # auto_heal 审批、SOPS/自愈插件阶段推进与重试结算
├── execute_analysis.go   # 辅助分析插件同步结果归档
├── execute_notify.go     # 通知拆解、细粒度送达键外发与局部重试
├── storage/              # GORM MySQL 适配器（mysql / decision / step / assignment / upgrade / reminder / ticket / healing / manual）
└── datasources/          # 只读外部资产读取（值班组、用户、部门、通知模板、共享日历客户端）
```

---

## 5. 核心处理链路与决策冻结

### 5.1 三维状态模型与触发边界

告警的三个维度状态**分别记录、互不覆盖**：

1. **异常状态（Lifecycle 维护）**：`活动 / 已恢复 / 未知`（记录监控源的真实恢复时间与依据）；
2. **响应分类（Lifecycle 维护）**：`活动告警 / 屏蔽中→被屏蔽 / 收敛中→被收敛`；
3. **处置状态（Handle 维护）**：`未分派 / 待响应 / 手动处理中 / 工单处理中 / 待审批 / 自愈处理中 / 自愈处理失败 / 告警处置关闭（自动关闭·手动关闭·工单关闭·自愈关闭）`。
   > **硬约束**：**处置关闭不自动等同于监控恢复**；告警被关闭后若监控源发来恢复事件，Lifecycle 独立记录监控恢复时间，不破坏原处置关闭记录。

#### 触发 Handle 的输入边界

| 上游输入类型 | 来源说明 | Handle 行为 |
| --- | --- | --- |
| **新激活（`activated`）** | Alert 首次经过抑制/屏蔽/收敛准入成为活动告警 | 进入匹配仲裁，创建一轮新处置 |
| **解除屏蔽（`unshielded`）** | `屏蔽中` 告警在屏蔽失效且仍未恢复时 `重新打开告警`，经收敛判断无有效主告警承接 | 进入匹配仲裁，创建一轮新处置 |
| **解除收敛（`unconverged`）** | 脱离有效主告警承接成为独立活动告警 | 进入匹配仲裁，创建一轮新处置 |
| **严重度升级（`severity_upgraded`）** | 活动告警等级提升 | 进入匹配仲裁（与在途处置衔接规则见第 10.3 节） |
| **普通重复 `Raw Alert` 更新** | 同一指纹持续上报，仅归并更新告警计数与时间 | **Lifecycle 不产生处置触发** |
| **监控恢复 / 终态关闭** | Alert 进入 `recovered / closed` | **走终态收尾**：撤销未到期升级与提醒，按冻结策略发送恢复/关闭通知，禁止新建单或自愈 |

`ActionRequest` 触发信封需携带稳定字段：`bk_tenant_id`、`linkd_alert_id`、`action_id`、`trigger_cause`、`evaluated_at`、`alert_version`、`alert_snapshot_ref`，避免重投时因使用 `time.Now()` 或仅判 `received` 导致漏触发或结果漂移。

### 5.2 策略匹配与五级仲裁规则

1. **硬边界过滤**：校验 `bk_tenant_id` 并按 `scope.space` 强制过滤（全局空间由目录 `global` 标志判定，禁止硬编码 `bkcc__0`）。
2. **公共三值求值**：复用 `internal/policy` 对每条规则按 `target AND alert AND schedule(含日历)` 求值，根节点必须为 `true` 才算命中（`unknown` 不命中）。
3. **五级确定性仲裁**：
   1. `spec.priority` 数值小者优先（`1..999`，对应旧 `ExecuteSpec.Weight`，勿与旧表按动作派生的 `priority` 混淆）；
   2. 主动作优先级：`auto_close` ＞ `auto_heal` ＞ `create_ticket` ＞ `dispatch`；
   3. 策略 `updated_at` 降序；
   4. 策略稳定 `metadata.id` 升序；
   5. 同策略多条 `rules[]` 同时命中时取配置顺序靠前者（同策略内主动作类型一致）。
4. **无策略命中时的兜底路由**：
   - 冻结本轮 `matched = false` 结论（防止重投命中新版策略）；
   - 按告警当前是否已有处理人决定初始处置状态：**无当前处理人 → `未分派`**，**已有当前处理人 → `待响应`**。

### 5.3 决策冻结（策略版本 + 插件版本双冻结）

以 `executeKey = sha256(bk_tenant_id, alert_id, action_id)` 条件写入 `execute_decisions`，冲突时直接读取胜出记录续办：

- **冻结项（在途不可变）**：策略身份与 Release 版本、`rule_id`、`bindings_digest`、`evaluated_at`、`trigger_cause`、主动作与参数模板、**本轮绑定的处理插件名称与版本号（`plugin_name + plugin_version`）**、审批人规则、重试次数与 `closeAlertOnFinish`、通知场景与渠道配置。
- **动态解析项**：分派选人规则中的值班组、用户组、部门仅冻结引用 ID，在实际分派或升级到期时刻实时查询当班人。
- **编辑/停用/删除策略或升级插件版本**：只影响后续新触发，不影响已在途的处置实例。

### 5.4 端到端处置交互时序图（含插件执行与槽位释放）

```mermaid
sequenceDiagram
    participant L as Linkd Lifecycle
    participant Q as Redis Stream (alertqueue)
    participant H as Linkd Handle (编排宿主)
    participant D as 执行记录库 (MySQL)
    participant P as Python Runtime (处理插件)
    participant X as 外部系统 (工单/自愈/分析)
    participant K as KAC ES 投影 & 页面

    L->>Q: 1. 发布轻量处置触发 (tenant, alert_id, action_id, evaluated_at)
    Q->>H: 2. 拉取触发 → OwnershipRouter 核验归属 → 抢占告警租约
    H->>D: 3. 按 executeKey 读取是否已有冻结决策

    alt 已有冻结决策（重投或恢复）
        D-->>H: 返回原冻结决策、插件版本与步骤状态
    else 首次触发
        H->>H: 4. 公共内核求值 (scope + target + alert + schedule/calendar) & 五级仲裁
        H->>D: 5. 条件写入冻结决策（含策略版本 & 绑定插件版本）
    end

    alt 命中需要插件的步骤（工单 / 自愈 / 辅助分析）
        opt 需要审批
            H->>K: 写入「待审批」并等待本轮 approvers 通过
        end
        H->>D: 6. 渲染步骤参数，持久化步骤意图与 operation_id
        H->>P: 7. POST /action/execute (plugin_name, frozen_version, tenant, params, op_id)
        P->>X: 8. 执行外部建单 / 启流程 / 辅助分析
        X-->>P: 返回同步分析结果 或 外部任务引用 (external_ref)
        P-->>H: 9. 返回 outcome + 结果/引用（立即释放 Python 执行槽）
        H->>D: 10. 持久化分析结果或 external_ref 与步骤阶段
    end

    opt 异步外部任务跟踪（工单 / 自愈）
        alt 第三方主动回调
            X-->>H: 11a. 受信回调 (tenant, provider, external_id, event_id, status)
        else 无回调或超时补偿轮询
            H->>P: 11b. 按冻结插件版本调用 query_ticket / query_task (external_ref)
            P->>X: 查询外部任务状态
            X-->>P: 返回最新状态
            P-->>H: 返回归一化状态（释放槽位）
        end
        H->>D: 12. 抢占租约，幂等归并并推进状态（失败则转自愈失败/手动处理中）
    end

    opt 策略要求关闭告警（auto_close / 工单关闭 / 自愈关闭）
        H->>L: 13. 提交冻结的 CloseAlertCommand (operation_id, reason)
        L-->>H: 14. 确认 Alert 真实关闭终态（保留源监控状态独立语义）
    end

    H->>K: 15. 写回处置状态、分析结果、AlertLog 与 NotifyDetails
    H->>Q: 16. XACK 确认本条触发消息
```

---

## 6. 四大处置动作与完整状态机

### 6.1 四大处置动作完整状态流转图

```mermaid
flowchart TB
    Start["处置策略匹配与冻结<br/>(活动告警触发 · tenant, alert_id, action_id)"]

    Start --> AutoS["自动关闭方案<br/>auto_close"]
    Start --> DispS["告警分派方案<br/>dispatch"]
    Start --> TicketS["告警转工单方案<br/>create_ticket (插件步骤)"]
    Start --> HealS["自愈处理方案<br/>auto_heal (插件步骤)"]
    Start -->|"无其他策略命中"| Fallback{"是否已有当前处理人?"}

    %% 自动关闭
    AutoS -->|"提交 Lifecycle 关闭"| AutoClosed["自动关闭"]

    %% 告警分派 + 兜底 + 人工流转
    DispS -->|"无当前处理人"| Unassigned["未分派"]
    DispS -->|"已有当前处理人"| Waiting["待响应"]
    Fallback -->|"无"| Unassigned
    Fallback -->|"有"| Waiting

    Unassigned -->|"用户手动分派"| Waiting
    Unassigned -->|"用户认领"| Manual["手动处理中<br/>(保留处置、工单与自愈记录)"]
    Waiting -->|"当前处理人响应"| Manual
    Waiting -.->|"超时未响应（UpgradeWorker）"| DispS
    Waiting -.->|"延迟首发 / 未响应提醒"| Notify["通知渠道外发"]
    Manual -.->|"已响应未关闭提醒"| Notify
    Manual -->|"当前处理人手动关闭"| ManualClosed["手动关闭"]

    %% 告警转工单
    TicketS -->|"调用工单插件建单"| TicketRun["工单处理中<br/>(已保存 external_id)"]
    TicketS -->|"建单明确失败 / 流程失效"| Manual
    TicketS -.->|"建单超时结果未知"| VerifyExt["按业务键核查原单<br/>或人工核对（禁止盲目重发）"]
    TicketRun -->|"工单结束且配置关闭"| TicketClosed["工单关闭"]
    TicketRun -->|"工单结束但不关闭告警"| Manual

    %% 自愈处理
    HealS -->|"需审批"| Approval["待审批"]
    HealS -->|"无需审批"| Healing["自愈处理中<br/>(自愈插件推进阶段)"]
    Approval -->|"审批通过"| Healing
    Approval -->|"审批拒绝"| Manual
    Healing -->|"执行失败 / 流程被删除<br/>（重试耗尽）"| HealFailed["自愈处理失败<br/>(保留失败结果与执行记录)"]
    HealFailed -->|"转手动处理"| Manual
    Healing -->|"自愈结束且不关闭告警"| Manual
    Healing -->|"自愈结束并关闭告警"| HealClosed["自愈关闭"]

    %% 汇总至告警处置关闭
    AutoClosed --> DisposalClosed["告警处置关闭<br/>(由 Lifecycle 落实真实终态；<br/>与监控异常恢复状态分别记录)"]
    ManualClosed --> DisposalClosed
    TicketClosed --> DisposalClosed
    HealClosed --> DisposalClosed

    AutoClosed -.->|"配置关闭通知"| Notify
    TicketClosed -.->|"work_order_finish"| Notify
    HealClosed -.->|"self_heal_finish"| Notify
    Manual -.->|"失败场景通知"| Notify

    classDef scheme fill:#eaf3ff,stroke:#4285d4;
    classDef active fill:#e6f7ef,stroke:#1f9d63;
    classDef wait fill:#fff4df,stroke:#d9822b;
    classDef fail fill:#fdecea,stroke:#d93025;
    classDef closed fill:#eef2f7,stroke:#495057,stroke-width:1.8px;

    class Start,AutoS,DispS,TicketS,HealS scheme;
    class Unassigned,Waiting,Manual,TicketRun,Healing active;
    class Approval,VerifyExt wait;
    class HealFailed fail;
    class AutoClosed,ManualClosed,TicketClosed,HealClosed,DisposalClosed closed;
```

### 6.2 `auto_close`（自动关闭）

- **流转**：`处置策略匹配 → 自动关闭方案 → 提交 CloseAlertCommand 给 Lifecycle → 自动关闭（归入告警处置关闭）`，记录命中策略、关闭时间与关闭原因，按配置发送关闭通知。
- **关键边界**：移除 5.3 与旧分支 `planPolicyClose` 中“必须先选出处理人才能自动关闭”的前置条件，直接使用策略 `then.reason` 发起关闭（存量零处理人旧策略在迁移核对清单中单独复核）。

### 6.3 `dispatch`（告警分派与无策略兜底）

- **流转与人工闭环**：
  - 按冻结选人规则实时解析处理人：无人进 **`未分派`**，有人进 **`待响应`**；
  - 无策略命中时走相同兜底判定（无处理人 → `未分派`，已有处理人 → `待响应`）；
  - **`未分派` 两条人工出口**：用户手动分派 → **`待响应`**；用户认领 → **`手动处理中`**；
  - **`待响应` 出口**：当前处理人响应 → **`手动处理中`**；超时未响应 → `UpgradeWorker` 在告警租约内重检状态并按冻结规则推进升级；
  - **`手动处理中` 出口**：当前处理人手动关闭 → **`手动关闭`**（经 Lifecycle 确认终态，保存处理人、时间及原因）。
- **时间任务协同**：延迟首发（`DelayNotifyInfo`）、超时升级（`UpgradeWorker`）、未响应/未关闭周期提醒（`ReminderWorker`）共享同一告警租约与状态条件更新；告警响应后停止升级与未响应提醒，关闭或恢复时撤销所有待办。

### 6.4 `create_ticket`（告警转工单 · 插件步骤）

- **流转**：
  1. Handle 渲染工单参数，先在执行记录表落建单意图与稳定 `operation_id`；
  2. 通过 `PluginStepDispatcher` 按冻结插件版本调用工单插件 `create_ticket`：
     - `accepted + external_id` → 落外部单号，释放 Python 执行槽，告警进入 **`工单处理中`**；
     - `rejected`（流程失效/参数错误）→ 记录失败原因，转 **`手动处理中`**，按需触发 `work_order_failure` 通知；
     - `unknown`（超时/断连）→ **严禁直接重发建单**；先调用插件按 `operation_id` 核查是否已建单，无法查证时保留待人工核对态。
  3. 外部回调与 `TicketPollingWorker`（按冻结插件版本调用 `query_ticket`）共用同一幂等结算器：
     - 工单结束且 `closeAlertOnFinish == true` → 提交 Lifecycle 关闭 → **`工单关闭`**；
     - 工单结束但 `closeAlertOnFinish == false` → 保留工单记录，转 **`手动处理中`**。

### 6.5 `auto_heal`（自愈处理 · 插件步骤）

- **流转**：
  1. **审批门禁**：`needApproval == true` 先入 **`待审批`**（绑定 `approval_record_id` 与本轮冻结 `approvers`）；审批拒绝 → **`手动处理中`**，审批通过 → **`自愈处理中`**；无需审批直接进 **`自愈处理中`**。
  2. **插件阶段推进与重试**：`HealingWorker` 按冻结的自愈插件版本持久化推进 `approved → creating → created → starting → auto_executing → result_success / result_failure`，每次调用结束即释放 Python 执行槽：
     - `creating` 超时无 `task_id` 保留 `creating` 等待核查，不盲目重创；`starting` 已有 `task_id` 优先查原任务；
     - 仅明确业务执行失败才消耗 `retryTimes`，网络/重启重放不消耗业务重试次数。
  3. **失败与终态结算**：
     - 重试耗尽失败、或自愈流程被删除 → 进入显式状态 **`自愈处理失败`**（保留完整失败结果与执行记录，触发 `self_heal_failure` 通知），随后自动流转至 **`手动处理中`**；
     - 自愈成功且 `closeAlertOnFinish == true` → 提交 Lifecycle 关闭 → **`自愈关闭`**；
     - 自愈成功但 `closeAlertOnFinish == false` → 保留执行记录，转 **`手动处理中`**。
  4. **多租户修复**：彻底移除 KINGEYE-112 分支 `execute_heal_worker.go` 中 `healGatewayTenant = "system"` 硬编码，全链路向自愈插件透传业务 `bk_tenant_id`。

---

## 7. 数据存储与所有权

### 7.1 存储选型与表设计决策

- **策略配置单一真源**：策略配置统一收编至 KAC 单表 `AlertHandlePolicy`（SSOT），不再另建 `alarm_execute_alarmexecute_v2` 独立配置表；
- **复用既有升级与提醒运行表**：不新建同构的 `*_v2` 升级/提醒表；升级进度复用 `alarm_execute_dispatchupgraderecord`（解除对旧策略表的外键强绑定，关联 `execute_decision_key` 并补租户领取索引），周期提醒复用 `alarm_execute_dispatchtimingnotify` + `DelayNotifyInfo` 并由 Handle `ReminderWorker` 按归属领取续办；
- **新增处理插件步骤执行记录**：在运行库中新增轻量的 `handle_step_executions` 表（与 `execute_decisions` 关联），记录 `step_id / plugin_name / plugin_version / capability / operation_id / external_ref / step_status / analysis_result_json / updated_at`，支撑同步分析归档与异步任务按冻结版本轮询。

### 7.2 数据所有权全景矩阵

| 存储介质 | 逻辑对象 / 物理表 | 唯一写者 | 读者 | 核心职责 |
| --- | --- | --- | --- | --- |
| **KAC MySQL** | 单一策略主表（`AlertHandlePolicy`）& 修订表 | KAC Policy Service | KAC Web / Publisher | 策略配置与插件绑定唯一真源 |
| **共享运行 MySQL** | `execute_owners` | Handle / KAC（切流边界） | Handle / KAC 路由 | 告警处置归属（保障切流在途自然收尾） |
| **共享运行 MySQL** | `execute_decisions` | **Handle** | Handle | 按 `executeKey` 冻结策略版本、规则、插件版本与完成态 |
| **共享运行 MySQL** | `handle_step_executions` | **Handle** | Handle / KAC 详情 | 记录插件步骤状态、冻结插件版本、外部任务引用、辅助分析归档结果 |
| **共享运行 MySQL** | `alarm_useralarm` / 通知关系 / 升级 / 提醒 / 工单 / 自愈记录表 | Handle（`linkd_owned=1`）/ KAC（旧在途） | Handle 各 Worker / KAC 展示 | 分派关系、升级与提醒进度、外部工单号、自愈审批与任务明细 |
| **Linkd Store** | `Alert` & `Policy Release` | Lifecycle / Control Plane | Handle（只读） | 告警权威事实、异常状态、策略不可变发布版本 |
| **KAC ES** | `alarm_event` / `AlertLog` / `NotifyDetails` | Lifecycle + Handle（字段分权） | KAC 检索与详情页 | 展示投影、处置审计流水、逐收件人通知送达明细 |
| **Redis** | `alertqueue` Stream & 告警租约键 | Lifecycle / Handle | Handle | 异步触发通道、同告警串行互斥租约（全带 `bk_tenant_id`） |

---

## 8. 跨边界接口与可靠回调

所有跨进程与外部调用强制执行三项铁律：**传播 `context.Context` 与超时预算**、**显式传递 `bk_tenant_id`**、**先落本地意图再外呼**。

1. **KAC 页面 → Handle 人工处置命令**：
   - 先查 `GET /api/v1/integrations/kac/alerts/{id}/disposition-owner`，归属 Handle 则转发 `POST /internal/handle/disposition-operation`；
   - 支持动作：`manual_dispatch`（未分派→待响应）、`claim`（未分派→手动处理中）、`respond`（待响应→手动处理中）、`approve / reject`（待审批→自愈处理中/手动处理中，必带 `approval_record_id` 防迟到审批）、`manual_close`（手动处理中→手动关闭）、`manual_heal`；
   - 按 `(bk_tenant_id, alert_id, operation_id)` 去重，同键异参返回冲突。
2. **Handle → Python Runtime 处理插件**：
   - `POST /action/execute`（见第 3.3 节），按冻结 `(plugin_name, plugin_version)` 路由；返回四态 `succeeded / accepted / rejected / unknown`，调用结束立即释放执行槽。
3. **第三方外部系统 → Handle 受信回调**：
   - 统一归一化为 `{ bk_tenant_id, provider, external_id, operation_id, event_id, status, occurred_at }`；
   - 入口必须验签并由凭据与本地运行记录双重锚定租户（绝不信任匿名报文自报租户）；
   - 先持久化确认再返回 HTTP 200；支持 `(tenant, provider, event_id)` 去重、早于建单响应到达的回调暂存合并，以及**迟到回调绝不重开已终结告警**；
   - 历史 KAC 工单回调入口（Kingeye 仓 `src/kingeye/kac/system_mgmt/adapter/api_view.py`）不再直接决定关闭，改为归一化后转发 Handle 统一结算。
4. **Handle → 共享日历与只读资产接口**：
   - 复用平台 `CalendarModel / CalendarItemModel`，传入 `(bk_tenant_id, calendar.ref, 评估区间)` 返回版本化 UTC 区间；
   - **安全红线**：基础时间窗命中但日历不可达或缓存未覆盖时，`include` 与 `exclude` 均返回 `unknown`（不触发动作），**严禁把查不到日历当成“非节假日”放行**。
5. **通知渠道细粒度送达**：
   - 按 `(bk_tenant_id, alert_id, action_id, scene, round, channel, recipient_or_robot)` 建送达键，局部失败仅重试失败收件人；写 ES `NotifyDetails` 失败只补投影，不重发消息。

---

## 9. 部署、多租户与平滑切流

### 9.1 进程部署与插件运行时隔离

沿用 Linkd [deployment.md](../../../deployment.md) 规范，独立部署模式下形成 **Linkd 四进程 + Python Runtime** 拓扑：

- `linkd run cleaner`、`linkd run lifecycle`、`linkd run control-plane`、`linkd run handle` 独立扩缩容与故障隔离；
- `Python Runtime` 可按容量实测选择“来源插件与处理插件共享进程池”或“拆分为独立 `action-runtime` 池”，两种部署对 Handle 协议透明；
- `all-in-one` 模式仍保留用于本地联调与小规模环境；
- 优雅退出：Handle 收到 `SIGTERM` 后停止拉取新 Stream 消息与新到期任务，有界等待在途插件/外部调用落盘，未处理消息保留在 Redis Stream PEL 中安全恢复。

### 9.2 多租户隔离强制清单

- **全链路显式 `bk_tenant_id`**：Stream 负载、Redis 告警租约键、Policy Catalog、插件调用上下文、回调校验、日历与资产查询全部绑定业务租户；
- **修复分支两处既有缺口**：① 移除 `execute_heal_worker.go` 中 `healGatewayTenant = "system"` 硬编码；② 将 `UpgradeWorker / HealingWorker` 及新增 `ReminderWorker / TicketPollingWorker` 统一改为按租户游标有界分批领取。

### 9.3 平滑切流与灰度回滚

基于 `execute_owners` 持久化归属表推进 `kac_only → dual（仅隔离验证环境，数据库/关闭命令/外部渠道物理隔离）→ linkd_only（按租户切换）`：

- 切换前已由 KAC 受理的在途告警继续由原执行方自然收尾；
- 每个待办同一时刻仅允许唯一正式执行方领取；
- 回切仅影响新告警路由，已由 Handle 受理的在途任务继续由 Handle 收尾，保证零双发、零漏单。

---

## 10. 工程基线与改造清单

### 10.1 可复用代码基线（存档参考）

| 基线来源 | 分支 / 位置 | 可复用资产 |
| --- | --- | --- |
| **Linkd 主线** | `feat/linkd-2.x-dev@06ddbfdc` | `internal/policy`、`internal/onemodel`、`internal/alertqueue`、`internal/kaccompat` |
| **KINGEYE-112 Linkd 分支** | `feat/kingeye-112-linkd-execute@c18bdf9f50e5`（分叉自 `feat/linkd-dev@2a7ea75d`） | `linkd run handle`、`internal/handle/process/process.go`、`OwnershipRouter`、`execute_decisions` 冻结、`storage/{mysql,assignment,manual,healing,upgrade}.go`、`UpgradeWorker`、`HealingWorker` |
| **KINGEYE-112 KAC 分支** | `feat/kingeye-112-kac-execute@f1de0f78b111` | `disposition_route.py` 人工路由、运行表 `linkd_owned / linkd_launch` 演进思路与人工操作事务去重（**勿直接移植 migration 编号**） |
| **KAC 现有适配器（待插件化封装）** | Kingeye 仓 `src/kingeye/kac/system_mgmt/adapter/adapter_utils.py`、`api_view.py`、`alarm_execute/{models,celery_tasks}.py` | 既有工单创建/查态协议、运行表结构、日历服务（`src/kingeye/base/domains/calendar/operations/item.py`） |

### 10.2 5.4 研发改造任务清单

| 类别 | 模块 / 能力 | 5.4 具体实施工作 |
| --- | --- | --- |
| **直接复用** | 进程框架与锁 | 复用 `linkd run handle`、Stream 消费、告警分布式租约、`execute_owners`、`execute_decisions` |
| **新增核心** | **处理插件架构（Python Runtime + Handle 插件调度）** | 复用告警源 Runtime 热加载器与版本注册表，补齐处理插件独立协议 `/action/execute`；Handle 侧新建 `PluginStepDispatcher`、`PluginClient` 与 `handle_step_executions` 执行记录；封装首批标准工单/自愈插件及辅助分析插件接口 |
| **改造对齐** | 策略接入、求值与兜底 | 对接 v2 `AlertHandlePolicy` Release（含插件版本绑定）；接入 `internal/policy` 公共三值内核与共享日历 `include / exclude`；补齐五级仲裁与“无策略命中 → 未分派/待响应”兜底 |
| **改造对齐** | 人工闭环与内置关闭 | 补齐 `未分派 → 待响应`（手动分派）与 `手动处理中 → 手动关闭`；移除 `auto_close` 强依赖有处理人的前提，改用策略 `reason` |
| **改造对齐** | `dispatch` & `UpgradeWorker` | 到期升级改为读取本轮冻结决策；解除旧策略表 FK 并补租户索引；新增原生 `ReminderWorker` |
| **改造对齐** | `auto_heal` & `HealingWorker` | 接入自愈插件协议；补 `approval_record_id` 与本轮 `approvers` 校验；按冻结 `closeAlertOnFinish` 结算；补显式 **`自愈处理失败 → 手动处理中`** 流转；修复多租户硬编码与跨租户扫描 |
| **新建补齐** | `create_ticket` & `NotifyWorker` | 接入工单插件 `create_ticket / query_ticket`、超时核实防重、`TicketPollingWorker`、回调统一结算；补齐按细粒度送达键外发的 `NotifyWorker` |

### 10.3 待确认事项与阶段验收标准

以下事项在编码前需与产品/平台方定案（完整清单见 [08-decisions.md](08-decisions.md) D14–D17）：

1. **Python Runtime 部署隔离策略**：来源插件与处理插件首期是同池部署还是拆分独立 `action-runtime` 进程池（需结合压测容量与故障隔离要求决定）。
2. **严重度升级与在途处置衔接**：活动告警已在 `工单处理中 / 待审批 / 自愈处理中` 时发生严重度升级并命中不同主动作，是复用、替换还是并行。
3. **存量旧策略配置差异**：统计 5.3“空处理人不自动关闭”、“多级不同人员升级”、“非分派动作首派”等配置实数，确定迁移重配或退役口径。
4. **辅助分析插件在策略中的开放节奏**：首期是否仅预留插件协议与执行记录归档能力，还是同步在 5.4 页面开放辅助分析步骤配置。
5. **无查询能力外部系统的“结果未知”人工核对入口**与**日历历史版本重放口径**。

#### 阶段验收闭环标准（详见 [07-delivery.md](07-delivery.md) T16–T20）

- **插件热加载闭环**：发布处理插件新版本 `2.0` 并热注册，新触发策略绑定 `2.0` 正常执行，**已在途实例仍按冻结的 `1.0` 完成状态查询与结算**，加载异常不影响旧版可用；
- **端到端状态与幂等闭环**：完整走通 `auto_close`、`dispatch`（含未分派手动分派、认领、响应、升级、手动关闭）、`create_ticket`、`auto_heal`（含审批与 `自愈处理失败 → 手动处理中`）；重投触发与重复回调只建一张工单、只触发一次 Lifecycle 真实关闭；
- **三方对账一致**：页面预览与线上命中同一策略版本/规则/动作，Handle 执行记录、外部工单/自愈任务 ID、通知送达明细与 Lifecycle 真实终态三方完全对齐。
