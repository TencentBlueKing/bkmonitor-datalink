---
title: 5.4 告警处理策略
module: kac
updated: 2026-12-01
---

# 告警处理策略

本规格定义 5.4 告警处理策略的 L1 领域模型、功能边界及 As Code 定义，遵循 [5.4 告警策略通用 As Code 规范](README.md)（`Envelope(Scope) + Rules(When + Typed Then)`）。

告警处理处于告警生命周期的最终处置阶段（时间屏蔽 → 告警收敛 → 活动告警 → **告警处理**），负责对活动告警路由至自动关闭、告警分派、告警转工单或自愈处理四类处置路径，并在 5.4 新增**关联日历**能力。工单、自愈执行及通知渠道的底层调用沿用现有 KAC 执行引擎，本文不展开具体实现细节。

---

## 一、领域内模型（L1）

1. **活动告警**
   - **对象**：未被时间屏蔽且无有效主告警承接的活动 `Alert`
   - **不变量**：仅在新激活、解除屏蔽、解除收敛或严重度升级等触发处置的事件上评估处理策略；普通重复 `Raw Alert` 更新不重复触发处置；处置关闭状态与监控异常是否恢复分别记录（处置关闭不自动等同于监控恢复）。
   - **所属权**：告警生命周期管理生成与维护；处理策略只读告警核心事实字段，仅驱动处置状态流转并记录处置结果（处理人、关联工单、自愈任务、关闭依据等）。
   - **边界**：不修改告警标题、内容、对象身份、来源及维度等核心事实。

2. **告警字段**
   - **对象**：`kac_alert_field`
   - **不变量**：高级筛选只能从 `kac_alert_field` 开放字段中选择；实例选择（`target`）和高级筛选（`alert`）至少填写一项，同时配置时取交集。
   - **所属权**：告警字段管理，处理策略只读。
   - **边界**：用户与策略资产均感知不到底层字段映射关系。

3. **处理策略**
   - **对象**：`AlertHandlePolicy`
   - **不变量**：
     - 同一权限空间内策略名称唯一；
     - 具备显式**优先级**（`priority`，整数 `1..999`）；多条策略同时命中时，按优先级及既定处理方案优先级（`auto_close` → `auto_heal` → `create_ticket` → `dispatch`）稳定仲裁；
     - 每条处理策略必选且仅选择一种主处理动作（自动关闭 / 告警分派 / 告警转工单 / 自愈处理）；
     - 策略发布或执行时使用快照语义，避免运行中修改影响已在途的处置实例。
   - **所属权**：由 KAC 创建、更新、删除、检索并执行/发布。
   - **边界**：执行引擎绝不在运行时自行修改策略配置。

4. **对象实例**
   - **对象**：`model / model_inst`（OneModel）
   - **不变量**：模型和实例保持独立非必选；未选模型不可单选实例；实例选择和高级筛选至少填写一项，同时配置取交集。
   - **所属权**：OneModel。
   - **边界**：策略不修改 `model / model_inst` 唯一标识与属性。

5. **权限空间**
   - **对象**：`space_code`
   - **不变量**：只能属于某一具体空间或全局空间；空间为必选且单选；属于治理硬边界（`scope.space`），不可被 `when` 条件绕过。
   - **所属权**：CMDB 同步而来，KAC 只读使用。
   - **边界**：只决定策略所属空间与匹配准入范围，不修改告警的 `biz`。

6. **生效时间窗与关联日历**
   - **对象**：`schedule.windows` + 可选共享日历资产 `Calendar`
   - **不变量**：
     - `schedule.windows` 必选且至少包含一个有效时段，多时段取并集，禁止周期跨午夜；
     - `schedule.calendar` 为可选单选，引用系统日历服务中的共享日历；关联方式二选一：`include`（日历时段与生效时间取**交集**）或 `exclude`（从生效时间中**排除**日历时段）。
   - **所属权**：基础时间窗归处理策略；共享日历由平台日历服务维护，处理策略只读引用。
   - **边界**：处理策略不修改日历定义；未关联日历时按原生效时间执行。

7. **外部处置引用资产**
   - **对象**：分派对象（用户/用户组/部门/值班组）、通知方式与群机器人、工单系统与工单流程、自愈自动化流程与参数模板
   - **不变量**：策略仅引用当前租户及可见空间范围内**已启用**的流程、模板、值班组或机器人；被引用流程停用或删除时，在执行边界按失败兜底回退至手动处理，不静默丢弃告警。
   - **所属权**：各自管理模块（系统管理、值班管理、工单管理、自动化流程管理），处理策略只读引用。
   - **边界**：处理策略不修改被引用的流程定义、值班排班或通知模板。

---

## 二、四大处置方案与状态流转边界

1. **自动关闭（`auto_close`）**：
   - 命中后直接执行关闭动作，告警进入 `自动关闭` 终态，记录命中策略、关闭时间与关闭原因；可选发送关闭通知。
2. **告警分派（`dispatch`）**：
   - 按配置指定当前处理人（用户/用户组/值班组等）：已有当前处理人进入 `待响应`，无当前处理人进入 `未分派`；处理人响应或认领后进入 `手动处理中`；
   - 支持配置分派附言、延迟通知、未响应周期提醒、未关闭周期提醒、超时分派升级及通知方式/群机器人。
3. **告警转工单（`create_ticket`）**：
   - 命中后按指定工单系统与工单流程创建并关联工单，告警进入 `工单处理中`；
   - 工单结束且策略配置“工单结束同步关闭告警”时进入 `工单关闭` 终态；
   - 工单创建失败，或工单结束但不关闭告警时，流转至 `手动处理中`。
4. **自愈处理（`auto_heal`）**：
   - 策略要求审批时，告警先进入 `待审批`（审批通过进 `自愈处理中`，拒绝转 `手动处理中`）；无需审批直接进入 `自愈处理中`；
   - 支持配置自愈流程、参数映射、失败重试次数及自愈完成后是否同步关闭告警；
   - 自愈结束并关闭告警进入 `自愈关闭` 终态；执行失败、流程被删除或结束不关闭告警时，保留执行记录并流转至 `手动处理中`。
5. **策略结果预览（Dry-Run）**：
   - 支持按当前权限空间、实例范围与高级筛选试算历史告警命中情况；并支持给定模拟时间验证“生效时间 + 关联日历（包含/排除）”叠加后的最终生效判定。

---

## 三、As Code 设计（`AlertHandlePolicy`）

遵循 [通用规范](README.md) 的 `Envelope(Scope) + Rules(When + Typed Then)` 结构。策略级增加 `spec.priority`，`when.schedule` 启用 `calendar` 引用，`then` 直接以 **`action`** 表达四大处置动作（避免重复包装 `handle`）。

### 3.1 完整规范示例（告警分派 + 关联日历）

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertHandlePolicy

metadata:
  id: 550e8400-e29b-41d4-a716-446655440001   # 稳定唯一 ID（UUID/ULID 或可读 slug）
  name: 生产业务告警分派处理策略
  enabled: true
  description: 生产业务严重告警工作日自动分派值班组并开启升级提醒

scope:
  space: bkcc__2                    # 必选且单选：权限空间硬边界

spec:
  priority: 97                      # 必填，1..999；数值优先级按平台统一仲裁口径
  timezone: Asia/Shanghai

  rules:
    - id: r-critical-host-dispatch
      when:
        # 1. 对象与实例范围（与 alert 至少填一项，同时配置取交集）
        target:
          model: cw-Host
          selector: null

        # 2. 告警字段逻辑树（仅允许 kac_alert_field）
        alert:
          all:
            - field: level
              op: in
              values: ["fatal", "warning"]

        # 3. 生效时间窗 + 关联日历（5.4 新增）
        schedule:
          windows:
            - type: daily
              startTime: "00:00:00"
              endTime: "23:59:59"
          calendar:
            ref: "cal-holiday"      # 引用共享日历资产
            mode: exclude           # include(交集) | exclude(排除)

      then:
        action: dispatch            # auto_close | dispatch | create_ticket | auto_heal
        assignees:
          dutyGroups: ["duty-sre-oncall"]
          users: []
          groups: []
        remark: "请值班同学优先排查生产主机严重告警"
        notify:
          delaySeconds: 0
          methods: ["wecom", "mail"]
          robots:
            - channel: qy_weixin_robot
              robotId: "robot-prod-ops"
              atType: at_dispatch
          notResponseRemindMinutes: 15
          notCloseRemindMinutes: 60
          upgrade:
            afterMinutes: 30
            assignees:
              groups: ["group-ops-lead"]
```

### 3.2 其余三种 `then.action` 分型结构示意

```yaml
# 1) 自动关闭（auto_close）
then:
  action: auto_close
  reason: "已知低优先级抖动告警自动关闭"
  notify:
    scenes: ["auto_resolve"]
    methods: ["mail"]

# 2) 告警转工单（create_ticket）
then:
  action: create_ticket
  ticketSystemId: "itsm-prod"
  ticketFlowId: "flow-incident-01"
  closeAlertOnFinish: true
  params:
    urgency: "high"
  notify:
    scenes: ["work_order_finish", "work_order_failure"]
    methods: ["wecom"]

# 3) 自愈处理（auto_heal）
then:
  action: auto_heal
  healFlowId: "heal-restart-service"
  needApproval: true
  approvers:
    dutyGroups: ["duty-sre-oncall"]
  retryTimes: 1
  closeAlertOnFinish: true
  params:
    target_biz_id: "2"
  notify:
    scenes: ["self_heal_finish", "self_heal_failure"]
    methods: ["wecom"]
```

### 3.3 `AlertHandlePolicy` 专属约束与静态校验规则

| 校验项 | 约束规则 | 失败处理 |
| --- | --- | --- |
| `scope.space` | 必填、单值，且为当前租户内合法的具体空间或全局空间 | 拒绝保存/发布 |
| `metadata.name` | 去首尾空白后非空，长度 `1..50`，同一权限空间内唯一 | 拒绝保存/发布 |
| `spec.priority` | 必填整数，范围 `1..999` | 拒绝保存/发布 |
| `when.target` 与 `when.alert` | 至少填写一项；同时配置时取交集；配置 `target.selector` 时必须同时指定 `target.model` | 拒绝保存/发布 |
| `when.schedule.windows` | 必填且至少 1 条；周期时段 `startTime < endTime`（禁止跨午夜） | 拒绝保存/发布 |
| `when.schedule.calendar` | 可选；若配置则 `ref` 必须为有效日历资产且 `mode` 为 `include \| exclude` | 拒绝保存/发布 |
| `then.action` | 固定枚举 `auto_close \| dispatch \| create_ticket \| auto_heal`；其余字段必须与所选动作匹配 | 拒绝保存/发布 |
| `create_ticket` / `auto_heal` 引用 | 引用的工单流程或自愈流程必须在当前租户与空间可见范围内且处于启用状态；`auto_heal.needApproval=true` 时审批人非空；`retryTimes >= 0` | 拒绝保存/发布 |

### 3.4 策略可测试性示意（含日历裁剪 Dry-Run）

```yaml
tests:
  - name: 非节假日命中生产主机分派策略
    input:
      evaluatedAt: "2026-12-01T14:00:00+08:00"
      calendars:
        cal-holiday:
          dates: ["2026-10-01", "2026-10-02"]
      alert:
        space: bkcc__2
        model: cw-Host
        level: fatal
    expect:
      matched: true
      action: dispatch

  - name: 节假日被 exclude 日历排除后不命中
    input:
      evaluatedAt: "2026-10-01T14:00:00+08:00"
      calendars:
        cal-holiday:
          dates: ["2026-10-01", "2026-10-02"]
      alert:
        space: bkcc__2
        model: cw-Host
        level: fatal
    expect:
      matched: false
```
