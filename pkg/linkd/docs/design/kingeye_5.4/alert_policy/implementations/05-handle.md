---
title: Linkd Handle 告警处理开发设计文档
module: kac
updated: 2026-12-01
---

# Linkd Handle 告警处理开发设计文档

> **文档定位**：本文是 Kingeye 5.4「告警处理策略（`AlertHandlePolicy`）」面向研发与架构评审的**人类可读开发设计文档**，重点说明 `Handle` 在 Linkd 整体体系中的架构位置、进程内部模块拆解、四大动作状态流转、存储与外部回调协议，以及从既有 KINGEYE-112 分支演进到 5.4 的改造边界。
>
> **上游契约**：业务领域模型与 As Code 语法以 [5.4 告警处理策略规格](../alert-handle.md) 和 [5.4 告警策略通用 As Code 规范](../README.md) 为唯一真源；策略发布协议见 [03-publication.md](03-publication.md)，公共求值内核见 [04-runtime.md](04-runtime.md)。

**快速导航**：[核心定位与边界](#0-核心定位与边界) · [Handle 在 Linkd 的架构图](#1-handle-在-linkd-的架构图) · [核心处理链路与决策冻结](#2-核心处理链路与决策冻结) · [四大处置动作设计](#3-四大处置动作设计) · [数据存储与所有权](#4-数据存储与所有权) · [外部接口与可靠回调](#5-外部接口与可靠回调) · [部署、多租户与切流](#6-部署多租户与切流) · [工程基线与改造清单](#7-工程基线与改造清单)

---

## 0. 核心定位与边界

在 Kingeye 5.3 及之前，Linkd 负责事件清洗和告警生命周期，而告警命中后的分派、升级、转工单、自愈、通知仍由 KAC 侧的 Celery 异步任务执行，导致**策略匹配分散、状态归属割裂、重投幂等困难**。

在 5.4 中，**Linkd 新增第四个独立运行角色 `Handle`（`linkd run handle`）**，正式接管活动告警的处置编排：

- **只做决策、调度与编排**：接收 Lifecycle 产出的处置触发，复用 Linkd 公共策略求值内核仲裁出唯一命中规则，**冻结该次决策快照**，并驱动自动关闭、告警分派、转工单、自愈处理及后续通知、提醒、升级与回调结算。
- **不越权篡改权威事实**：告警本体状态与真实关闭事实仍归 **Lifecycle** 维护（Handle 通过 `CloseAlertCommand` 请求关闭）；策略编辑、IAM 授权、外部资产目录与前端页面仍归 **KAC 控制面**；外部工单、自愈流程与消息通道仍由对应第三方平台（或 KAC 适配插件）执行具体协议。

| 角色 / 系统 | 唯一职责（做什么） | 明确边界（不做什么） |
| --- | --- | --- |
| **KAC 控制面** | 管理单表 `AlertHandlePolicy`、表单 ⇄ AST 转换、静态校验、IAM 鉴权、发布至 Linkd、承接页面人工操作路由、提供外部资产目录与 Python 协议适配 | 不做在线策略第二次择策；不直接决定工单/自愈结束后是否关闭告警 |
| **Linkd Control Plane** | 校验并编译发布不可变策略 Release、管理集群调度与后台维护任务、暴露管理 API | 不承载高并发处置动作与长耗时外部调用 |
| **Linkd Lifecycle** | 维护 Event 与 Alert 权威事实、执行丰富/抑制/屏蔽/收敛、产出稳定处置触发、落盘真实关闭终态 | 不关心分派给谁、是否建单、自愈进度或通知送达 |
| **Linkd Handle（本文主角）** | 消费处置触发、仲裁并冻结命中决策、执行四大处置动作、调度升级/提醒/自愈/轮询 Worker、归并外部回调、写回展示投影 | 不修改告警核心事实（标题/内容/对象/来源）；不绕过 Lifecycle 私自写 Alert 终态 |
| **外部平台（ITSM / SOPS / 通知渠道）** | 执行工单创建、自愈流程运行、消息外发并回报外部事实 | 不直接操作 Kingeye 告警状态机 |

---

## 1. Handle 在 Linkd 的架构图

### 1.1 宏观架构：Handle 在 Linkd 整体拓扑中的位置

Linkd 原本由 **Cleaner**、**Lifecycle**、**Control Plane** 三个核心角色组成。5.4 引入 **Handle** 后，整体演进为**四进程协作拓扑**（小规模环境仍支持 `all-in-one` 合跑）：

- **上游数据流**：`Kafka → Cleaner → Redis Mailbox → Lifecycle`，完成清洗、丰富、抑制、屏蔽、收敛并写入权威存储。
- **处置触发流**：当活动告警产生可处置变化时，Lifecycle 向 `Redis Stream (alertqueue)` 发布轻量通知，**`Handle` 进程独立消费并承接后续全部处置链路**。
- **策略控制流**：KAC 控制面将 `AlertHandlePolicy` 通过 v2 协议发布到 `Control Plane`，`Handle` 进程订阅并原子热替换内存中的不可变 `Policy Catalog`。
- **闭环回流**：当 `auto_close`、工单结束或自愈结束要求关闭告警时，`Handle` 向 `Control Plane / Lifecycle` 提交带稳定 `operation_id` 的 `CloseAlertCommand`，由 Lifecycle 确认真实终态，避免双写冲突。

```mermaid
flowchart TB
    subgraph KAC_CP["KAC 控制面与页面（Python / Web）"]
        WebUI["告警管理 / 策略配置页面"]
        PolicySvc["Policy Service<br/>单表 AlertHandlePolicy SSOT<br/>AST 校验 & Publisher"]
        DispRoute["人工处置路由<br/>disposition-owner / operation"]
        KACAdapt["KAC 外部协议适配器<br/>工单插件 / 回调转发 / 租户凭据"]
    end

    subgraph Linkd["Linkd 核心数据面与控制面（Go）"]
        CP["Control Plane<br/>linkd run control-plane<br/>策略 v2 编译发布 / 调度 / 维护"]
        Cleaner["Cleaner<br/>linkd run cleaner<br/>清洗标准化 → Event 落库"]
        Lifecycle["Lifecycle<br/>linkd run lifecycle<br/>丰富 → 去重 → 抑制 → 屏蔽 → 收敛"]
        Handle["Handle（5.4 新增独立角色）<br/>linkd run handle<br/>仲裁冻结 / 四大动作 / 异步 Worker / 回调结算"]
    end

    subgraph Infra["消息与持久化基础设施"]
        Kafka[("Kafka<br/>上游原始事件")]
        Redis[("Redis<br/>Mailbox / alertqueue Stream<br/>告警分布式租约 / 滑窗")]
        LinkdStore[("Linkd Store<br/>ES / MySQL<br/>Event / Alert / Release")]
        SharedMySQL[("共享运行库 MySQL<br/>execute_owners / execute_decisions<br/>升级 / 提醒 / 自愈 / 工单记录")]
        KACES[("KAC Elasticsearch<br/>alarm_event 投影<br/>AlertLog / NotifyDetails")]
    end

    subgraph External["只读资产与外部执行系统"]
        Assets["只读依赖资产<br/>OneModel 拓扑 / 共享日历 Calendar<br/>值班组 / 用户组织 / 通知模板"]
        SOPS["自愈平台 SOPS<br/>创建 / 启动 / 状态查询"]
        ITSM["外部工单系统<br/>建单 / 回调 / 轮询"]
        NotifyCh["通知渠道与群机器人<br/>企微 / 邮件 / 短信 / Webhook"]
    end

    %% 配置与发布流
    WebUI -->|"配置策略"| PolicySvc
    PolicySvc -->|"PUT /api/v2/policies"| CP
    CP -->|"写入不可变 Release"| LinkdStore
    CP -.->|"热更新 Policy Catalog"| Handle
    CP -.->|"配置与调度"| Cleaner
    CP -.->|"配置与调度"| Lifecycle

    %% 数据主链路
    Kafka --> Cleaner
    Cleaner -->|"保存 Event"| LinkdStore
    Cleaner -->|"入队 Mailbox"| Redis
    Redis -->|"领取 Event"| Lifecycle
    Lifecycle -->|"读写 Alert 权威事实"| LinkdStore
    Lifecycle -->|"发布轻量处置触发 (alertqueue)"| Redis

    %% Handle 核心交互
    Redis -->|"XREADGROUP 消费触发 & 抢占租约"| Handle
    Handle -->|"读取实时 Alert 快照"| LinkdStore
    Handle -->|"读写归属 / 冻结决策 / 任务进度"| SharedMySQL
    Handle -->|"写处置投影 / 日志 / 送达明细"| KACES
    Handle -->|"只读解析目标 / 日历 / 当班人"| Assets

    %% 人工命令与关闭闭环
    WebUI -->|"认领 / 响应 / 审批 / 手动自愈"| DispRoute
    DispRoute -->|"POST /internal/handle/disposition-operation"| Handle
    Handle -->|"需要关闭时提交 CloseAlertCommand"| CP
    CP -->|"推进真实终态"| Lifecycle

    %% 外部动作执行与回调
    Handle -->|"自愈任务 SDK 调用"| SOPS
    Handle -->|"建单 / 查单（经适配器或直连）"| KACAdapt
    KACAdapt -->|"第三方工单协议"| ITSM
    ITSM -.->|"受信回调 / 轮询回执"| KACAdapt
    KACAdapt -.->|"归一化回调事件"| Handle
    Handle -->|"按场景/轮次外发"| NotifyCh

    classDef core fill:#e8f1ff,stroke:#3b7ddd,stroke-width:1.5px;
    classDef handleNode fill:#e6f7ef,stroke:#1f9d63,stroke-width:2.5px;
    classDef control fill:#f3ecff,stroke:#7c4dff,stroke-width:1.5px;
    classDef store fill:#fff7e6,stroke:#d9822b,stroke-width:1.5px;
    classDef ext fill:#f7f7f8,stroke:#6c757d,stroke-width:1.2px;

    class Cleaner,Lifecycle core;
    class Handle handleNode;
    class CP,PolicySvc,DispRoute,KACAdapt,WebUI control;
    class Kafka,Redis,LinkdStore,SharedMySQL,KACES store;
    class Assets,SOPS,ITSM,NotifyCh ext;
```

#### 四个关键架构决策

1. **为什么把 `Handle` 拆成独立进程，而不是塞进 `Lifecycle` 或 `Control Plane`？**
   - **故障域隔离**：工单、自愈、通知依赖大量外部 HTTP/网关调用，延迟不可控；拆分后即使外部系统超时或 Handle 积压，也绝不会阻塞 `Lifecycle` 的事件处理与屏蔽/收敛判断。
   - **独立扩缩容**：处置工作负载依赖 MySQL 事务、外部 I/O 并发和定时扫描，与 `Lifecycle` 的内存/Redis 密集型负载特征不同。
2. **为什么仍通过 `Redis Stream (alertqueue)` 异步衔接？**
   - 复用 Linkd 现有的轻量事件队列机制（`internal/alertqueue`），Lifecycle 仅发布租户、告警 ID 和稳定 `action_id`，不与 Handle 产生同步 RPC 强耦合；Handle 重启后直接从 Consumer Group PEL 恢复。
3. **为什么自动关闭/工单关闭/自愈关闭必须回调 `Lifecycle`？**
   - 维持“**单一真相写者**”原则：Alert 的权威状态（`active / recovered / closed`）与活跃索引搬迁归 Lifecycle 管理；Handle 负责做出“应当关闭”的处置决策，提交带幂等 `operation_id` 的 `CloseAlertCommand`，待 Lifecycle 确认真实关闭后，Handle 再推进处置终态与关闭通知。
4. **为什么 KAC 保留适配器，但不做策略决策？**
   - KAC 现有工单适配器（`adapter_utils.py`）和部分渠道插件依赖 Python 生态及既有租户凭据管理，Handle 可通过窄协议委托 KAC 发起外部调用或承接历史第三方回调；但**选哪条策略、是否重试、是否关闭告警、失败是否转手动**全部收口在 Handle 内判断。

---

### 1.2 微观架构：`linkd run handle` 进程内部模块设计

下图展示 `linkd run handle` 进程内部从**入口层 → 仲裁冻结层 → 动作执行层 → 异步 Worker 群 → 存储与外部适配层**的完整分层与协作关系。

```mermaid
flowchart TB
    subgraph Entry["1. 接入与配置同步层"]
        StreamC["Redis Stream Consumer<br/>消费 Lifecycle 处置触发<br/>多 lane 并发 / PEL 恢复"]
        HTTPAPI["Internal HTTP API<br/>/internal/handle/disposition-operation<br/>/internal/handle/callbacks (拟议)"]
        CatSync["Policy Catalog Syncer<br/>订阅 Control Plane Release<br/>原子热替换不可变规则索引"]
    end

    subgraph Core["2. 路由、求值与决策冻结层"]
        Router["OwnershipRouter<br/>按部署/租户/告警确认执行归属<br/>kac_only | dual | linkd_only"]
        Lease["AlertLeaseManager<br/>按 (bk_tenant_id, alert_id)<br/>抢占 Redis 分布式租约"]
        Eval["公共策略求值内核（复用 internal/policy）<br/>scope.space 硬过滤<br/>TargetResolver + AlertTreeMatcher<br/>ScheduleCalendarEvaluator"]
        Freezer["Arbitrator & DecisionFreezer<br/>priority + 动作优先级仲裁<br/>条件写入 execute_decisions 冻结快照"]
    end

    subgraph Exec["3. 四大动作编排器 (Action Executors)"]
        ExClose["CloseExecutor<br/>auto_close"]
        ExDisp["DispatchExecutor<br/>dispatch & 人工认领/响应"]
        ExTicket["TicketExecutor<br/>create_ticket & 回调结算"]
        ExHeal["HealExecutor<br/>auto_heal & 审批流"]
    end

    subgraph Workers["4. 后台异步调度 Worker 群（按租户游标领取）"]
        WUpgrade["UpgradeWorker<br/>分派超时升级推进"]
        WRemind["ReminderWorker（5.4 新增）<br/>延迟首发 + 未响应/未关闭提醒"]
        WHeal["HealingWorker<br/>SOPS 建/启/查状态机推进"]
        WTicket["TicketPollingWorker（5.4 新增）<br/>无回调工单平台状态轮询"]
        WNotify["NotifyWorker（5.4 补齐）<br/>按场景/轮次/渠道/收件人异步外发"]
    end

    subgraph Adapters["5. 存储与外部端口适配层 (Ports & Adapters)"]
        GormDB["GORM Storage Adapter<br/>MySQL 单连接池<br/>归属/冻结/分派/升级/提醒/自愈/工单"]
        LifeCli["Lifecycle Close Client<br/>提交 CloseAlertCommand"]
        ProjWriter["KAC Projection & Log Writer<br/>写 ES alarm_event / AlertLog / NotifyDetails"]
        AssetDS["Read-Only DataSources<br/>值班 / 人员 / 组织 / 日历 / OneModel"]
        ExtClient["External Adapters<br/>SOPS SDK / 工单适配器 / 通知网关"]
    end

    %% 内部流转
    StreamC --> Router
    Router -->|"属于 Handle 管辖"| Lease
    HTTPAPI -->|"人工操作 / 外部回调"| Lease
    CatSync -.->|"提供不可变规则版本"| Eval

    Lease --> Freezer
    Freezer -->|"首次触发：加载目录求值"| Eval
    Eval -->|"读取目标/日历"| AssetDS
    Eval -->|"返回命中候选"| Freezer
    Freezer -->|"读写冻结记录"| GormDB

    Freezer --> ExClose
    Freezer --> ExDisp
    Freezer --> ExTicket
    Freezer --> ExHeal

    %% 执行器落库与调度
    ExClose --> LifeCli
    ExDisp --> AssetDS
    ExDisp --> GormDB
    ExTicket --> GormDB
    ExTicket --> ExtClient
    ExHeal --> GormDB
    ExHeal --> ExtClient

    %% Worker 驱动
    WUpgrade -->|"到期抢锁并重检状态"| Lease
    WRemind -->|"到期读取提醒批次"| GormDB
    WRemind --> WNotify
    WHeal -->|"推进 SOPS 阶段"| ExtClient
    WHeal -->|"结算成功/失败"| ExHeal
    WTicket -->|"查外部单态"| ExtClient
    WTicket -->|"统一结算"| ExTicket

    %% 通用出口
    ExClose -.-> WNotify
    ExDisp -.-> WNotify
    ExTicket -.-> WNotify
    ExHeal -.-> WNotify
    ExTicket -->|"完成且配置关闭"| LifeCli
    ExHeal -->|"完成且配置关闭"| LifeCli
    WNotify --> ExtClient
    WNotify --> ProjWriter
    ExClose --> ProjWriter
    ExDisp --> ProjWriter
    ExTicket --> ProjWriter
    ExHeal --> ProjWriter

    classDef entry fill:#eaf3ff,stroke:#4285d4;
    classDef core fill:#e6f7ef,stroke:#1f9d63;
    classDef exec fill:#fff4df,stroke:#d9822b;
    classDef worker fill:#f3ecff,stroke:#7c4dff;
    classDef adapter fill:#f7f7f8,stroke:#6c757d;

    class StreamC,HTTPAPI,CatSync entry;
    class Router,Lease,Eval,Freezer core;
    class ExClose,ExDisp,ExTicket,ExHeal exec;
    class WUpgrade,WRemind,WHeal,WTicket,WNotify worker;
    class GormDB,LifeCli,ProjWriter,AssetDS,ExtClient adapter;
```

#### 代码包目录组织（承接 KINGEYE-112 分支）

`pkg/linkd/internal/handle/` 按职责边界组织，复用现有基础包（`internal/policy`、`internal/onemodel`、`internal/alertqueue`、`internal/kaccompat`），避免循环依赖：

```text
pkg/linkd/internal/handle/
├── process/          # 进程装配：Stream 消费、HTTP 服务、Catalog 订阅、各 Worker 生命周期监督
├── ownership.go      # OwnershipRouter（kac_only / dual / linkd_only 切流归属判断）
├── execute.go        # 主入口 ExecuteSender：抢锁 → 查冻结决策 → 公共求值仲裁 → 动作分发
├── execute_close.go  # auto_close 执行与 CloseAlertCommand 封装
├── execute_dispatch.go # dispatch 首派、选人、延迟/提醒/升级待办登记
├── execute_manual.go # 人工命令处理（认领、响应、审批、手动关闭/自愈）
├── execute_upgrade.go# 分派超时升级推进与并发状态检查
├── execute_ticket.go # [5.4 新增] create_ticket 建单意图、适配器调用与回调/轮询结算
├── execute_heal.go   # auto_heal 审批与 SOPS 阶段推进
├── execute_notify.go # [5.4 新增] 通知事件拆解、按场景/轮次/收件人发送与局部重试
├── storage/          # GORM MySQL 适配器（mysql.go / decision.go / assignment.go / upgrade.go / reminder.go / healing.go / ticket.go / manual.go）
└── datasources/      # 只读外部资产读取（用户、组、值班组、部门、模板、日历客户端）
```

---

## 2. 核心处理链路与决策冻结

### 2.1 什么时候会触发 Handle？

Handle 只处理**需要新做处置决策或推进处置状态**的明确事件，绝不对高频重复的原始告警反复触发处置：

| 上游输入类型 | 来源 | Handle 行为 |
| --- | --- | --- |
| **新激活（`activated`）** | Alert 首次经过抑制/屏蔽/收敛准入成为活动告警 | 进入匹配仲裁，创建一轮新处置 |
| **解除屏蔽（`unshielded`）** | 屏蔽到期或取消，告警仍异常且未被收敛 | 进入匹配仲裁，创建一轮新处置 |
| **解除收敛（`unconverged`）** | 脱离主告警承接成为独立活动告警 | 进入匹配仲裁，创建一轮新处置 |
| **严重度升级（`severity_upgraded`）** | 活动告警等级提升（如 `warning → fatal`） | 进入匹配仲裁（与在途处置的衔接策略见第 7.3 节待确认项） |
| **普通重复 `Raw Alert` 更新** | 同一指纹持续上报，未改变处置资格 | **Lifecycle 不产生处置触发**；仅更新告警计数与最近发生时间 |
| **监控恢复 / 人工或系统关闭** | Alert 进入 `recovered` / `closed` 终态 | **走终态收尾**：撤销未到期的升级与提醒待办，按冻结策略发送恢复/关闭通知，禁止发起新建单或自愈 |

#### 5.4 触发信封增强（`ActionRequest`）

在既有 `kaccompat.ActionRequest` 基础上，5.4 明确要求每条处置触发携带以下不可变事实字段：

```json
{
  "schema_version": "v4",
  "bk_tenant_id": "t1",
  "linkd_alert_id": "alert-20261201100000-abc123def4567",
  "action_id": "act-20261201100000-9f8e7d6c5b4a3",
  "trigger_cause": "unshielded",
  "evaluated_at": "2026-12-01T10:00:00Z",
  "alert_version": 4,
  "alert_snapshot_ref": "alert-20261201100000-abc123def4567@v4"
}
```

> **为什么必须带 `action_id` 和 `evaluated_at`？**
> KINGEYE-112 早期分支通过 `status == received` 过滤并用 `time.Now().UTC()` 求值。这会导致两个缺陷：① 仅靠 `received` 会漏掉解除屏蔽/升级触发，仅靠 `active` 又会重复发起；② 重投时用当前时间求值，可能跨过时间窗或日历边界导致结果漂移。携带稳定 `action_id` + 冻结 `evaluated_at` 后，重投可 100% 稳定复现原裁决。

---

### 2.2 策略匹配与五级仲裁规则

当一条新的处置触发进入 Handle 并抢占告警租约后，按以下步骤求值并选出唯一胜出规则：

1. **前置隔离校验（硬边界）**：按 `bk_tenant_id` 加载该租户当前已生效的不可变 `Policy Catalog`，强制过滤 `scope.space`（具体空间匹配告警业务归属；全局空间由空间目录的 `global` 标志判定，禁止硬编码 `bkcc__0`）。
2. **公共三值内核求值**：对候选策略每条规则调用 `internal/policy` 公共组件，按 `target AND alert AND schedule(含日历)` 求值：
   - `when.target`：`TargetResolver` 校验 OneModel 模型与实例范围（与 `scope.space` 取交集）；
   - `when.alert`：`AlertTreeMatcher` 按三值逻辑（`true / false / unknown`）计算条件树，**只有根节点为 `true` 才算命中**；
   - `when.schedule`：`ScheduleCalendarEvaluator` 按 `evaluated_at` 与策略时区求值基础时间窗并集，再叠加 `calendar`（`include` 取交集 / `exclude` 取差集）。
3. **五级确定性仲裁**（多条策略或规则同时命中时，严格按以下顺序选出唯一胜出项）：
   1. **`spec.priority` 数值小者优先**（`1..999`；对应旧表 `ExecuteSpec.Weight`，注意不要与旧表按动作派生的 `priority` 混淆）；
   2. **主动作类型优先级**：`auto_close` ＞ `auto_heal` ＞ `create_ticket` ＞ `dispatch`；
   3. **策略 `updated_at` 降序**（最近修改的策略优先）；
   4. **策略稳定 `metadata.id` 升序**（保证跨节点完全确定）；
   5. **同策略内多条 `rules[]` 同时命中**：取配置声明顺序靠前者（同策略下所有规则的主动作类型必须一致）。

---

### 2.3 决策冻结（Decision Freeze）与幂等恢复

**核心问题**：一条告警命中策略后，外部工单创建、人工审批、周期提醒、超时升级可能持续数小时甚至数天。如果期间管理员修改、停用或删除了该策略，或者 Handle 进程重启重投了同一条触发消息，系统该如何保证行为确定、不重复建单？

**解决方案：按 `(bk_tenant_id, alert_id, action_id)` 冻结本轮决策快照**

- **冻结键**：`executeKey = sha256(bk_tenant_id, alert_id, action_id)`，条件插入 `execute_decisions` 表（唯一键冲突则直接读取已胜出的原记录继续执行，保证并发与重投幂等）。
- **冻结内容（在途不可变）**：
  - 身份与版本：`bk_tenant_id`、`alert_id`、`action_id`、`policy_id`、`rule_id`、`release_version`、`bindings_digest`、`evaluated_at`、`trigger_cause`；
  - 动作意图：主动作 `action` 及完整参数（关闭原因、分派选人规则、提醒/升级间隔、工单系统/流程/参数、自愈流程/审批人/重试次数、`closeAlertOnFinish`、通知场景与渠道/机器人配置）；
  - **空命中同样冻结**：若首次评估无任何策略命中，同样落一条 `matched=false` 的冻结记录，防止同一 `action_id` 重试时意外命中后来新发布的策略。
- **动态解析项（不冻结具体人员结果）**：
  - 分派对象里的**值班组、用户组、部门**只冻结“选人规则（引用 ID）”，在实际分派或升级到期时刻动态读取最新班表与成员，确保值班交接后通知到真正当班的人。
- **策略变更的影响边界**：
  - 编辑、停用或删除策略，仅影响**之后新产生的处置触发**；
  - 已冻结在途的升级、提醒、审批、工单、自愈实例继续沿用本轮冻结的参数与版本收尾。

---

### 2.4 端到端处置交互时序图

```mermaid
sequenceDiagram
    participant L as Linkd Lifecycle
    participant Q as Redis Stream (alertqueue)
    participant H as Linkd Handle
    participant D as MySQL 运行库 (execute_decisions / 任务表)
    participant A as 外部适配器 (工单 / SOPS / 通知)
    participant K as KAC 页面 & ES 投影

    L->>Q: 1. 发布轻量处置触发 (tenant, alert_id, action_id, evaluated_at)
    Q->>H: 2. Consumer Group 拉取触发消息
    H->>H: 3. OwnershipRouter 核验执行归属 & 抢占告警 Redis 租约
    H->>D: 4. 按 executeKey 读取是否已有冻结决策

    alt 已有冻结决策（重投或故障恢复）
        D-->>H: 返回原冻结决策与已完成进度
        Note over H: 跳过策略重算，从断点续办未完成副作用
    else 首次触发
        H->>H: 5. 复用公共内核求值 (scope + target + alert + schedule/calendar) & 五级仲裁
        H->>D: 6. 条件写入冻结决策 (execute_decisions)
    end

    alt 需要调用外部系统（建单 / 自愈 / 通知）
        H->>D: 7. 先持久化动作意图与稳定 operation_id
        H->>A: 8. 携带 operation_id 提交外部请求
        A-->>H: 返回 accepted(external_id) / 明确拒绝 / 超时未知
        H->>D: 9. 保存外部回执与当前阶段
    end

    opt 异步推进与结果结算（工单回调 / SOPS 轮询 / 升级提醒）
        A-->>H: 10. 受信回调或轮询拉取外部最终状态
        H->>H: 11. 抢占告警租约，幂等归并外部事件
        H->>D: 12. 条件推进任务阶段（失败则转手动处理中）
    end

    opt 决策要求关闭告警（auto_close / 完成即关闭）
        H->>L: 13. 提交冻结的 CloseAlertCommand (operation_id, reason)
        L-->>H: 14. 返回确认的真实终态与关闭事实
    end

    H->>K: 15. 写回 KAC 处置状态投影、AlertLog 与 NotifyDetails
    H->>Q: 16. XACK 确认本条触发消息
```

---

## 3. 四大处置动作设计

### 3.1 四大动作总览流转图

```mermaid
flowchart TB
    Start["Handle 冻结唯一命中决策<br/>(tenant, alert_id, action_id)"]

    Start --> Close["1. auto_close 自动关闭"]
    Start --> Disp["2. dispatch 告警分派"]
    Start --> Ticket["3. create_ticket 告警转工单"]
    Start --> Heal["4. auto_heal 自愈处理"]

    %% 自动关闭
    Close --> CloseCmd["提交 CloseAlertCommand<br/>至 Linkd Lifecycle"]
    CloseCmd --> ClosedAuto["终态：自动关闭<br/>(保留源监控异常/恢复独立语义)"]

    %% 告警分派
    Disp --> ResolveUser{"动态解析当班/处理人"}
    ResolveUser -->|"无人"| Unassigned["状态：未分派"]
    ResolveUser -->|"有人"| PendingResp["状态：待响应"]
    PendingResp -->|"延迟首发 / 周期提醒"| Notify["通知渠道外发<br/>按场景/轮次/收件人记账"]
    PendingResp -->|"超时未响应（UpgradeWorker）"| Disp
    PendingResp -->|"人工认领或响应"| Manual["状态：手动处理中<br/>(保留处置记录与失败原因)"]
    Unassigned -->|"人工认领"| Manual
    Manual -->|"已响应未关闭提醒"| Notify

    %% 告警转工单
    Ticket --> CreateOrder["先落意图 → 调工单适配器建单"]
    CreateOrder -->|"建单成功获 external_id"| InTicket["状态：工单处理中"]
    CreateOrder -->|"明确失败 / 流程失效"| Manual
    CreateOrder -->|"超时结果未知"| VerifyOrder["按业务键核查原单<br/>或标记待人工核对（禁止盲目重发）"]
    InTicket -->|"回调 / 轮询结算完成"| TicketClose{"closeAlertOnFinish?"}
    TicketClose -->|"true"| LifeCloseT["提交 Lifecycle 关闭<br/>→ 终态：工单关闭"]
    TicketClose -->|"false"| Manual

    %% 自愈处理
    Heal --> NeedApp{"needApproval?"}
    NeedApp -->|"true"| WaitApp["状态：待审批"]
    WaitApp -->|"审批拒绝"| Manual
    WaitApp -->|"本轮 approvers 同意"| InHeal["状态：自愈处理中"]
    NeedApp -->|"false"| InHeal
    InHeal --> SOPSFlow["HealingWorker 推进 SOPS<br/>creating → starting → executing"]
    SOPSFlow -->|"业务明确失败"| RetryHeal{"仍有 retryTimes 余量?"}
    RetryHeal -->|"是"| SOPSFlow
    RetryHeal -->|"否（重试耗尽 / 流程失效）"| Manual
    SOPSFlow -->|"执行成功"| HealClose{"closeAlertOnFinish?"}
    HealClose -->|"true"| LifeCloseH["提交 Lifecycle 关闭<br/>→ 终态：自愈关闭"]
    HealClose -->|"false"| Manual

    %% 结果通知
    ClosedAuto -.->|"配置关闭通知"| Notify
    LifeCloseT -.->|"work_order_finish"| Notify
    LifeCloseH -.->|"self_heal_finish"| Notify
    Manual -.->|"失败通知场景"| Notify

    classDef term fill:#e6f7ef,stroke:#1f9d63;
    classDef wait fill:#eaf3ff,stroke:#4285d4;
    classDef fallback fill:#fff4df,stroke:#d9822b;
    classDef warn fill:#fdecea,stroke:#d93025;

    class ClosedAuto,LifeCloseT,LifeCloseH term;
    class PendingResp,InTicket,WaitApp,InHeal wait;
    class Manual,Unassigned fallback;
    class VerifyOrder warn;
```

---

### 3.2 `auto_close`（自动关闭）

- **执行流程**：命中后直接以冻结的 `(operation_id, reason, effective_at)` 调用 Lifecycle 提交 `CloseAlertCommand`；Lifecycle 确认真实关闭后，Handle 投影处置终态为 `自动关闭`，记录 AlertLog，并按策略已配通知场景（如 `auto_resolve` / 关闭通知）异步外发。
- **语义边界**：处置关闭与监控源是否恢复**相互独立**；重试返回同一关闭结果，绝不重复写关闭日志。
- **5.4 关键改造点（相较 KINGEYE-112 分支 & 5.3）**：
  - 现有分支 `planPolicyClose` 沿用了 5.3 逻辑——先选处理人、无 `Assignment` 就不关闭，且关闭原因取固定常量；
  - 5.4 按规格要求**移除“必须有处理人才能自动关闭”的前置条件**，直接使用策略配置的 `then.reason` 发起关闭（存量无处理人的旧自动关闭策略需在迁移核对清单中单独确认）。

---

### 3.3 `dispatch`（告警分派）

- **执行流程**：
  1. 按冻结的 `assignees` 选人规则（`users / groups / dutyGroups / departments / customFields`）实时解析当前处理人；
  2. 处理人非空 → 写入分派关系，告警进入 **`待响应`**；处理人为空 → 进入 **`未分派`**；
  3. 登记三类可选时间任务：
     - **延迟首发通知**：`notify.delaySeconds > 0` 时写入 `DelayNotifyInfo`，到期若告警仍未关闭再发首轮通知；
     - **超时升级**：配置 `notify.upgrade` 时写入升级待办记录（`alarm_execute_dispatchupgraderecord`）；
     - **周期提醒**：配置 `notResponseRemindMinutes` / `notCloseRemindMinutes` 时写入提醒记录（`alarm_execute_dispatchtimingnotify`）；
  4. 运维人员在 KAC 页面点击认领/响应后，经人工操作接口进入 **`手动处理中`**。
- **并发与状态保护**：
  - `UpgradeWorker` 扫描到期记录后，必须**先获取该告警的 Redis 租约**，重新校验告警是否仍处于未响应且未关闭状态；
  - 若期间已被响应或关闭，直接撤销该升级待办，不再升级；若仍未响应，按冻结的升级选人规则解析当班人并推进新分派，避免“升级恰逢响应”造成状态覆盖；
  - 已响应未关闭的告警，停止未响应提醒，仅保留已配置的未关闭周期提醒；告警关闭或恢复时统一清理所有未到期提醒和升级待办。
- **5.4 关键改造点**：
  - KINGEYE-112 分支目前仅装配了 `UpgradeWorker`，缺少原生的周期提醒 Worker，5.4 需补齐 `ReminderWorker`；
  - 分支 `UpgradeWorker.plan` 原先每次到期读 `Catalog.Latest`，5.4 改为**读取本轮冻结决策的版本与升级选择器**，同时保持选人结果在到期时刻实时查班表。

---

### 3.4 `create_ticket`（告警转工单）

- **执行流程**：
  1. **先落意图再外呼**：在 `alarm_execute_alarmautoorderrecord` 持久化本轮建单意图、冻结的 `operation_id`、`ticketSystemId`、`ticketFlowId`、`params`；
  2. **调用工单适配器**：透传租户与 `operation_id` 发起建单（经 KAC 既有 Python 适配器 `adapter_utils.py` 或直连适配器）；
  3. **三态回执处理**：
     - `accepted + external_id`：保存外部工单号，告警进入 **`工单处理中`**；
     - `明确拒绝`（如流程已停用/删除、参数校验失败）：记录失败原因，告警回退至 **`手动处理中`**，按需触发 `work_order_failure` 通知；
     - `超时 / 结果未知`：**严禁直接当作失败重试建单**（防止对同一告警建出两张重复工单）。保留待核对状态，优先用稳定业务键向工单系统查询原单，查明未受理才允许再建；若第三方不支持查询，则标记“结果未知”并提供可审计的人工核对入口。
  4. **统一结算**：外部工单完结回调与 `TicketPollingWorker` 轮询共用同一幂等结算函数：
     - 工单成功结束且冻结配置 `closeAlertOnFinish == true` → 提交 `CloseAlertCommand` 给 Lifecycle，确认后落 **`工单关闭`** 终态；
     - 工单成功结束但 `closeAlertOnFinish == false`，或工单异常终止 → 保留工单记录，流转至 **`手动处理中`**。
- **5.4 关键改造点**：
  - KINGEYE-112 分支中的 `workOrderLog` 仅占位返回 `OperationKindKACWorkOrderUnsupported`，5.4 需补齐真实建单链路；
  - 旧 KAC 回调 `push_update_order_status` 固定传 `is_auto_close_alarm=True`，5.4 必须改为将外部事件转发至 Handle，**由 Handle 读取冻结配置中的 `closeAlertOnFinish` 统一裁决**。

---

### 3.5 `auto_heal`（自愈处理）

- **执行流程**：
  1. **审批门禁**：
     - `needApproval == true` → 告警进入 **`待审批`**，绑定本轮冻结的 `approvers` 与 `approval_record_id`；审批人通过人工命令提交同意/拒绝，Handle 校验操作人是否在冻结的 `approvers` 范围内；拒绝转 **`手动处理中`**，同意进入 **`自愈处理中`**；
     - `needApproval == false` → 直接进入 **`自愈处理中`**。
  2. **SOPS 持久化状态机**：
     复用分支 `HealingWorker` 的细粒度阶段持久推进：
     `approved → creating → created → starting → auto_executing → result_success / result_failure`
     - `creating` 阶段超时无 `task_id`：保持 `creating`，普通扫描**不会盲目重新创建**，需按外部业务键查证或人工核对；
     - `starting` 阶段超时但已有 `task_id`：先查原任务状态；若明确收到 `start_rejected`，重试启动原任务而非新建任务。
  3. **业务重试 vs 技术重放**：
     - 仅在 SOPS 返回**明确的业务执行失败**时才消耗 `retryTimes` 发起下一轮自愈任务；
     - 网络抖动、回调重发、进程重启导致的重试属于**技术重放**，不消耗 `retryTimes`。
  4. **终态结算**：
     - 自愈成功且冻结配置 `closeAlertOnFinish == true` → 提交 Lifecycle 关闭，确认后进入 **`自愈关闭`** 终态；
     - 自愈成功但不关闭、重试耗尽失败、或引用的自愈流程已失效 → 保留执行日志与失败详情，流转至 **`手动处理中`**（不静默丢弃告警），按需触发 `self_heal_finish` / `self_heal_failure` 通知。
- **5.4 关键改造点**：
  - 补齐按本轮冻结 `approvers` 校验审批人权限及防迟到审批（携带 `approval_record_id`）；
  - 将“成功后是否关闭”从分支原有的全局配置改为读取本轮冻结策略的 `closeAlertOnFinish`；
  - 将失败终态统一收敛为“进入 `手动处理中` + 附带自愈失败执行结果”（对齐 5.4 规格，不再投影为孤立的 `autoexecuting_failure`）；
  - **修复多租户硬编码**：移除分支 `execute_heal_worker.go` 中创建/启动任务写死的 `healGatewayTenant = "system"`，全链路透传真实业务 `bk_tenant_id`。

---

## 4. 数据存储与所有权

### 4.1 明确拍板：为什么废弃 11 月草案的「三张 v2 物理表」？

2026-11-24 的历史草案 [处理策略 v2 存储稿](../../../../../architecture/kac-execute-policy-storage.md) 曾建议新建三张物理表。结合 5.4 单表 As Code 架构与 KINGEYE-112 分支已有代码，**5.4 已拍板废止三张 v2 建表方案**：

| 历史草案表 | 为什么不建？5.4 实际落地方式 |
| --- | --- |
| `alarm_execute_alarmexecute_v2`<br/>（可编辑策略配置） | **废止**。5.4 已统一收编到 KAC 单一声明式策略主表（`AlertHandlePolicy` 完整 `document` JSON + 外层索引列），Handle 直接消费 Linkd Control Plane 发布的不可变 Release，不再另建配置表。 |
| `alarm_execute_dispatchupgraderecord_v2`<br/>（单告警升级进度） | **复用既有 `alarm_execute_dispatchupgraderecord`**。冻结 AST 只描述“10 分钟后升级”，无法记录“已升到第几级、下次何时到期”，因此进度必须落库。但 KINGEYE-112 分支的 `storage/upgrade.go` 已读写原表且已加 `linkd_owned` 字段；5.4 只需解除对旧 v1 策略表的外键强绑定、关联冻结处置身份（`execute_decision_key`）并补齐租户领取索引即可，无需新建同构表。 |
| `alarm_execute_dispatchtimingnotify_v2`<br/>（周期提醒批次） | **复用既有 `alarm_execute_dispatchtimingnotify` + `DelayNotifyInfo`**。保留既有提醒数据，由 Handle 新增 `ReminderWorker` 按 `linkd_owned` 和到期时间领取续办；仅当故障重放验证确认现有字段无法区分同一收件人不同轮次时，才针对该缺口补字段，不另起 v2 表。 |

> **同样不新建通用 `plan` 表**：分支已有的 `execute_decisions` 专门保存每次处置触发的冻结决策快照，各动作进度留在各自语义清晰的业务运行表中，避免把升级、提醒、审批、工单硬塞进一张大杂烩任务表。

---

### 4.2 数据所有权全景矩阵

| 存储介质 | 逻辑对象 / 物理表 | 唯一写者 | 读者 | 关键职责与备注 |
| --- | --- | --- | --- | --- |
| **KAC MySQL** | 单一策略主表（`AlertHandlePolicy`）& 修订历史表 | KAC Policy Service | KAC Web / Publisher | 策略配置唯一真源（SSOT），不含运行时状态 |
| **共享运行 MySQL** | `execute_owners` | Handle / KAC（切流切换点） | Handle / KAC Disposition Route | 持久化记录某告警归属 KAC 还是 Handle，保障在途自然收尾 |
| **共享运行 MySQL** | `execute_decisions` | **Handle** | Handle | 按 `executeKey` 条件写入，冻结命中版本、规则、参数与完成标记 |
| **共享运行 MySQL** | `alarm_useralarm` / `alarm_alarmusernotifytype` / `alarm_alarmrobotnotifytype` | Handle（新告警）/ KAC（旧在途） | Handle / KAC 展示 | 告警实际处理人、人员渠道、机器人 @ 关系 |
| **共享运行 MySQL** | `alarm_execute_dispatchupgraderecord` | Handle（`linkd_owned=1`）/ KAC（旧） | Handle `UpgradeWorker` / 旧任务 | 单告警当前分派等级与下一次升级到期时刻 |
| **共享运行 MySQL** | `alarm_execute_dispatchtimingnotify` & `DelayNotifyInfo` | Handle（`linkd_owned=1`）/ KAC（旧） | Handle `ReminderWorker` / 旧任务 | 延迟首发与未响应/未关闭周期提醒进度 |
| **共享运行 MySQL** | `alarm_execute_alarmautoorderrecord` | Handle（`linkd_owned=1`）/ KAC（旧） | Handle / KAC 展示 | 建单意图、外部工单号 `order_task_id`、工单状态与回执 |
| **共享运行 MySQL** | `alarm_execute_alarmautoexecuterecord` | Handle（`linkd_owned=1`）/ KAC（旧） | Handle `HealingWorker` / KAC 展示 | 审批记录、SOPS 阶段状态机、外部任务 ID 与重试次数 |
| **Linkd Store (ES/MySQL)** | `Alert` & `Policy Release` | Lifecycle / Control Plane | Handle（只读） | 告警权威事实与策略不可变发布版本 |
| **KAC ES** | `alarm_event` / `AlertLog` / `NotifyDetails` | Lifecycle + Handle（字段分权） | KAC 检索与详情页 | 展示投影、操作审计流水、按收件人/渠道记录的送达回执 |
| **Redis** | `alertqueue` Stream & 告警租约键 | Lifecycle（写 Stream）/ Handle（抢租约） | Handle | 异步触发通道、同告警串行互斥锁（全带 `bk_tenant_id`） |

---

## 5. 外部接口与可靠回调

所有跨进程和外部调用均遵循三个硬约束：**强制传播 `context.Context` 与超时预算**、**显式传递 `bk_tenant_id`**、**先落本地意图再外呼**。

### 5.1 KAC 页面 → Handle 人工处置命令（分支已有，5.4 增强）

用户在前台执行认领、响应、自愈审批、手动关闭或手动自愈时：

1. **归属探查**：KAC `disposition_route.route_disposition` 先调用 `GET /api/v1/integrations/kac/alerts/{id}/disposition-owner`，判断该告警归旧 KAC 还是 Linkd Handle；
2. **命令转发**：归属 Handle 时转发至 `POST /internal/handle/disposition-operation`，请求体包含：
   - `bk_tenant_id`、`alert_id`、`operation_id`（幂等键）、`operation`（动作枚举）、`actor_id`（已由 KAC 校验的真实用户）及动作参数；
   - **5.4 审批增强**：审批命令必须额外携带 `approval_record_id`（关联该轮冻结的审批实例），防止迟到审批误批新一轮自愈请求。
3. **幂等与并发约束**：
   - 以 `(bk_tenant_id, alert_id, operation_id)` 保存请求摘要与结果：同键同参重试直接返回原结果，**同键异参返回冲突**；
   - 审批、响应与升级推进共用同一告警 Redis 租约和数据库条件更新，杜绝并发覆盖。

### 5.2 Handle → 外部执行适配器（工单 / SOPS / 通知渠道）

- **统一入参**：携带 `bk_tenant_id`、`alert_id`、`action_id`、`operation_id`、冻结的策略/规则版本引用，以及当前动作所需的最小业务字段（工单系统/流程/参数、SOPS 流程/参数、通知模板/渲染上下文/收件目标）。
- **三态返回模型**：
  1. `Accepted(external_id)`：对端确认受理，落库后推进至进行中状态；
  2. `Rejected(code, reason)`：对端明确拒绝（参数非法、流程停用等），记录原因并按动作契约回退 `手动处理中`；
  3. `Unknown(err)`：超时、断连或 5xx 等结果不明，**严禁伪装成失败直接重发**，先按 `operation_id` 向对端查询确认，或保留待核对态。
- **通知细粒度送达键**：
  - 通知按 `(bk_tenant_id, alert_id, action_id, scene, round, channel, recipient_or_robot)` 生成稳定送达键；
  - 多收件人发送出现**局部失败**时，仅重试失败的收件人/机器人，不重复骚扰已送达者；
  - 渠道发送已成功但写 ES `NotifyDetails` 失败时，仅补偿写投影，不重发消息。

### 5.3 第三方 → Handle 回调归并协议（5.4 拟议）

外部工单系统或自愈平台完成任务后，可通过 KAC 既有回调入口转发（或直连 Handle 受信回调接口），统一归一化为以下回调事件：

```json
{
  "bk_tenant_id": "t1",
  "provider": "itsm-prod",
  "external_id": "INC202612010088",
  "operation_id": "op-20261201-xxxx",
  "event_id": "evt-99281",
  "status": "finished_success",
  "occurred_at": "2026-12-01T10:35:00Z"
}
```

- **安全校验**：入口必须验签或校验受信服务鉴权，由凭据与本地运行记录共同锚定租户，**绝不信任匿名报文自报的 `bk_tenant_id`**；
- **去重与乱序归并**：
  - 以 `(bk_tenant_id, provider, event_id)` 作为接收去重键（无稳定 `event_id` 时使用外部状态版本号或本地状态机幂等归并）；
  - **先持久确认再给对端返回 HTTP 200**；
  - **早到回调**（早于建单响应落库到达）：按关联键暂存待核对，建单响应落库后合并推进；
  - **迟到回调**（告警已被人工关闭或恢复）：仅追加记录外部结果，**绝不将已终结告警重新打开**；
- **无回调平台兜底**：`TicketPollingWorker` / `HealingWorker` 主动查询 `external_id`，产出与回调完全同构的状态事实进入同一结算函数。

### 5.4 Handle → 共享日历与只读资产接口

- 复用 Kingeye 平台既有 `CalendarModel / CalendarItemModel`（[日历事项操作](../../../../../../src/kingeye/base/domains/calendar/operations/item.py) · [日历选择入口](../../../../../../src/kingeye/meta/legacy/calendar/views.py)）；
- Handle 传入 `(bk_tenant_id, calendar.ref, evaluated_at 覆盖区间)`，返回确定的**日历版本、覆盖时间范围与 UTC 生效区间列表**（缓存键带租户、ref、版本与区间）；
- **安全降级红线**：当 `when.schedule.windows` 命中但日历服务不可用、或本地缓存未覆盖评估时刻时，`include` 与 `exclude` 两种模式均必须返回 **`unknown`（不触发动作）并告警观测**——**尤其严禁在 `exclude` 模式下把查不到日历当成“今天不是节假日”而误放行！**

---

## 6. 部署、多租户与切流

### 6.1 进程部署与故障隔离

沿用 Linkd 仓库 `pkg/linkd/docs/design/deployment.md` 的部署模式与进程拓扑规范，新增 `linkd run handle` 作为第四个常驻角色入口：

| 部署模式 | 包含角色 | 适用场景 |
| --- | --- | --- |
| **独立四进程模式（生产推荐）** | `cleaner`、`lifecycle`、`control-plane`、**`handle`** | 各阶段独立扩缩容与故障隔离；Handle 异常仅影响处置延迟，不阻断告警接入、屏蔽与收敛 |
| **`all-in-one` 模式** | 单进程聚合上述角色 | 本地联调、集成测试与小规模部署 |

- **优雅退出**：收到 `SIGTERM` 后停止拉取新 Stream 消息与新到期任务，等待已在途的外部 I/O 和写库在有界超时内收尾，未开始的消息保留在 Redis Stream PEL 中由其他副本或重启后接续。
- **可观测性**：Handle 独立暴露 `/metrics`，重点观测 Stream lag/PEL、策略版本装载滞后、决策冻结耗时、各动作成功/失败/未知计数、日历 `unknown` 次数、各 Worker 到期延迟与回调乱序/异常数；日志严格遵循 Linkd 规范，携带 `bk_tenant_id / module / operation / alert_id / action_id`，不打印凭据与完整敏感 payload。

### 6.2 多租户隔离强制清单

| 维度 | 5.4 隔离要求 | 既有分支缺口与修复项 |
| --- | --- | --- |
| **消息与锁** | Stream 负载显式携带 `bk_tenant_id`；Redis 租约键、缓存键、去重键全部前缀带租户 | 保持全链路透传，严禁单租户兜底混入后台路径 |
| **策略目录与求值** | `Policy Catalog`、字段绑定、OneModel 目标解析、共享日历查询全部按租户隔离 | 接入 v2 Release 租户目录，校验事实租户与策略租户一致 |
| **Worker 扫描** | `UpgradeWorker / ReminderWorker / HealingWorker / TicketPollingWorker` 必须按租户游标有界分批领取 | **需修复**：分支 `DueUpgrades / HealingJobs` 现有首轮扫描仅按 `linkd_owned` 和到期状态筛选，需改造为显式租户作用域扫描 |
| **外部调用** | SOPS、工单适配器、通知网关全部透传业务 `bk_tenant_id` | **需修复**：分支 `execute_heal_worker.go` 创建/启动写死 `healGatewayTenant="system"`，需改为业务租户（如网关确需平台代理身份，认证层须显式区分服务主体与业务租户并留审计） |
| **回调归属** | 凭据与运行表记录双重锁定租户，跨租户伪造直接拒绝 | 新增回调鉴权与租户一致性校验 |

### 6.3 平滑切流与灰度回滚

基于 `execute_owners` 持久化归属表，支持无双发、可回退的平滑演进：

1. **阶段一：`kac_only`** —— 全部告警仍由 KAC Celery 处置；Handle 进程先部署就绪、完成策略 v2 Catalog 装载与健康观测。
2. **阶段二：`dual`（仅限隔离验证环境）** —— 对指定测试租户做旁路对比验证；**旁路副本必须物理隔离数据库、关闭命令与外部渠道**，严禁对生产告警双重建单或重复发信。
3. **阶段三：`linkd_only`（按租户逐步切换）** —— 从切换边界起，新产生的活动告警统一登记 `owner = linkd_handle` 由 Handle 接管；**切换前已由 KAC 受理的在途告警（含已派升级、提醒、工单、自愈）继续由 KAC 原执行方自然收尾**，每个待办同一时刻只允许一个正式执行方领取。
4. **回切策略**：若需回切某租户至 `kac_only`，仅切换新告警的归属路由；已由 Handle 受理的在途告警仍由 Handle 跑完收尾，确保零双发、零漏单。待旧待办清零并对账完成后，再下线旧 KAC Celery 处理任务。

---

## 7. 工程基线与改造清单

### 7.1 可复用的既有代码基线（取证存档）

> 以下为已核实的仓库基线，方便研发拉取代码对照；具体 SHA 仅代表取证基线，不代表已合入 5.4 主线或已部署生产。

| 基线来源 | 分支 / SHA | 已有可复用资产 |
| --- | --- | --- |
| **Linkd 主工作区** | `feat/linkd-2.x-dev@06ddbfdc` | 尚未合入独立 Handle 命令；提供 `internal/policy`、`internal/onemodel`、`internal/alertqueue`、`internal/kaccompat` 核心底座 |
| **KINGEYE-112 Linkd 分支** | `feat/kingeye-112-linkd-execute@c18bdf9f50e5`（分叉自 `feat/linkd-dev@2a7ea75d`） | 已注册 `linkd run handle`（`internal/cli/root.go`）；已有 `internal/handle/process/process.go` 进程装配、`OwnershipRouter`、`execute_decisions` 冻结机制、`storage/{mysql,assignment,manual,healing,upgrade}.go`、`UpgradeWorker`、`HealingWorker`、`process/healing_adapter.go` |
| **KINGEYE-112 KAC 配套分支** | `feat/kingeye-112-kac-execute@f1de0f78b111` | 已有 `kac/linkd/disposition_route.py` 人工操作路由、运行表 `linkd_owned` / `linkd_launch` 字段演进思路与人工操作事务去重（注意：**不要直接照搬该分支的 migration 编号到 5.4**） |
| **KAC 既有外部资产源码** | Kingeye `develop/5.4.0@e33d940a` | 工单适配器 [adapter_utils.py](../../../../../../src/kingeye/kac/system_mgmt/adapter/adapter_utils.py)、旧回调 [api_view.py](../../../../../../src/kingeye/kac/system_mgmt/adapter/api_view.py)、运行模型 [models.py](../../../../../../src/kingeye/kac/alarm_execute/models.py)、提醒任务 [celery_tasks.py](../../../../../../src/kingeye/kac/alarm_execute/celery_tasks.py)、表单排序说明 [edit-handling-strategy.vue](../../../../../../src/web/src/projects/kac/src/views/alarm-config/components/edit-handling-strategy.vue) |

### 7.2 5.4 研发改造任务清单

| 类别 | 模块 / 能力 | 5.4 具体改造工作 |
| --- | --- | --- |
| **直接复用** | 进程框架与锁机制 | 复用 `linkd run handle`、Redis Stream 消费框架、告警分布式租约、`execute_owners`、`execute_decisions` 条件冻结 |
| **改造对齐** | 策略接入与求值 | 对接 v2 `AlertHandlePolicy` Release；用 `internal/policy` 公共三值内核（`TargetResolver / AlertTreeMatcher / ScheduleCalendarEvaluator`）替换旧条件求值；接入共享日历 `include / exclude` |
| **改造对齐** | 触发协议与仲裁 | 扩展 `ActionRequest` 携带 `trigger_cause / evaluated_at / alert_version`；补齐五级确定性仲裁及空命中冻结 |
| **改造对齐** | `auto_close` | 移除 `planPolicyClose` 强依赖有处理人的前提，改用策略 `reason` 发起关闭 |
| **改造对齐** | `dispatch` & `UpgradeWorker` | 到期升级由读 `Catalog.Latest` 改为读本轮冻结决策；选人直接传冻结 AST 选择器并动态解析班表；解除旧 v1 策略表 FK 约束并补租户索引 |
| **改造对齐** | `auto_heal` & `HealingWorker` | 补本轮 `approvers` 校验与 `approval_record_id` 防迟到审批；按冻结 `closeAlertOnFinish` 结算；修复 `healGatewayTenant="system"` 与跨租户扫描 |
| **新建补齐** | `create_ticket` 全链路 | 替换分支 `Unsupported` 占位；落建单意图、对接工单适配器、处理“结果未知”防重核查、实现 `TicketPollingWorker` 与回调统一结算（调整旧 `push_update_order_status` 路由） |
| **新建补齐** | `ReminderWorker` & `NotifyWorker` | 补齐延迟首发与未响应/未关闭周期提醒原生 Worker；补齐按场景/轮次/渠道/收件人拆分送达键的通知外发、局部失败重试与 `NotifyDetails` 写入 |

### 7.3 仍需确认的边界问题与阶段验收标准

以下 4 项直接影响部分边界实现，实施前需与产品/关联方最终定案（完整台账见 [08-decisions.md](08-decisions.md) D14–D17）：

1. **严重度升级遇上在途处置如何衔接**：当告警已在 `工单处理中 / 待审批 / 自愈处理中` 时发生严重度升级并命中不同主动作，是**复用原未终止实例**、**替换并终止旧实例**还是**允许并行**？（推荐：同类等价动作复用原实例，异类方案交产品拍板并补回归用例。）
2. **存量旧处理策略的配置差异**：5.3 存在“无处理人不自动关闭”、“多级不同人员升级”、“非分派动作也可配置首派”、“按场景选模板 / 个人渠道 / 监控来源绑定”等历史组合，需统计现网实数，决定哪些纳入 5.4 AST 扩展、哪些交业务方重配或自然退役。
3. **无查询能力的第三方“结果未知”处理**：当工单或通知渠道超时断连且对端既不支持幂等键也不支持按业务键反查时，明确人工核对页面的交互与操作权限。
4. **日历历史版本重放口径**：确认日历服务是否提供按历史修订重放，或历史不可复原时在 Dry-Run 中明确标示“按当前日历试算”。

#### 阶段验收闭环标准

阶段验收**不以单测通过或分支旧 SOPS 记录代替**，必须跑通以下端到端联调闭环（详细用例见 [07-delivery.md](07-delivery.md) T16–T20）：

- KAC 单表保存并发布 `AlertHandlePolicy` → `linkd run handle` 原子装载新 Release；
- 页面预览与线上实际触发对同一告警、同一模拟/评估时刻命中**同一策略版本、同一规则与同一主动作**；
- 真实工单号或 SOPS 任务 ID 可从 Handle 运行记录双向追查，且重投触发与重复回调**只创建一张工单 / 只执行一次真实关闭**；
- 渠道收到的通知、分派升级时间、关闭终态与冻结决策三方完全对账。
