---
title: 5.4 告警收敛策略
module: kac
updated: 2026-12-01
---

# 告警收敛策略

本规格定义 5.4 告警收敛策略的 L1 领域模型、功能边界及 As Code 定义，遵循 [5.4 告警策略通用 As Code 规范](README.md)（`Envelope(Scope) + Rules(When + Typed Then)`）。

5.4 将旧版“自定义依赖屏蔽”、“CMDB 依赖屏蔽”与“关联聚合”统一收敛到**告警收敛策略**，位于时间屏蔽之后、告警处理之前。主告警选举、Redis 窗口原子状态与生命周期联动沿用 Linkd 现有机制，本文不展开底层代码实现细节。

---

## 一、领域内模型（L1）

1. **告警（主告警与子告警）**
   - **对象**：已生成且未被时间屏蔽的 `Alert`
   - **不变量**：输入必须是已生成且未命中时间屏蔽的告警；收敛仅建立主告警与子告警的归属关系，并将子告警置为“收敛中”，不合并销毁子告警记录，也不改写告警核心事实字段。
   - **所属权**：告警生命周期管理生成与维护；收敛策略只读告警字段，仅产出收敛归属关系与收敛状态。
   - **边界**：收敛中的子告警持续抑制同指纹原始告警，不独立进入告警处理；全部子告警恢复时，主告警保持原状态不变。

2. **告警字段**
   - **对象**：`kac_alert_field`
   - **不变量**：筛选条件与关联聚合分组字段只能从 `kac_alert_field` 开放字段中选择；关联聚合的所有分组字段在运行时必须全部有效（缺失、`null`、空白字符串、空数组 `[]`、空对象 `{}` 均视为无效分组，跳过本次聚合，不兜底聚在一起）。
   - **所属权**：告警字段管理，收敛策略只读。
   - **边界**：用户与策略资产均感知不到 Linkd 内部字段映射。

3. **收敛策略**
   - **对象**：`AlertConvergencePolicy`
   - **不变量**：
     - 同一权限空间内策略名称唯一；
     - 必须且仅选择一种收敛方案：`custom_dependency`（自定义依赖收敛）、`cmdb_dependency`（CMDB 依赖收敛）或 `aggregate`（关联聚合）；
     - 收敛时间窗口必填，范围 `1..1440` 分钟（正整数）；
     - 多条策略匹配顺序：**按更新时间倒序；更新时间相同时，按 `custom_dependency → cmdb_dependency → aggregate`，再按策略 ID 升序**；
     - **成功收敛后停止后续策略匹配**；若未找到有效主告警或关联关系，继续尝试后续适用策略；
     - 收敛发生时保留只读策略快照供审计与流转记录回溯。
   - **所属权**：由 KAC 创建、更新、删除、检索并发布到 Linkd 执行。
   - **边界**：Linkd 绝不在运行时自行修改 KAC 发布的收敛策略配置。

4. **对象实例与 CMDB 关联关系**
   - **对象**：`model / model_inst` 及 CMDB 模型关系（`bk_obj_asst_id`）
   - **不变量**：
     - **关联聚合**：模型与实例保持独立非必选，且实例选择（`target`）与高级筛选（`alert`）至少填写一项，同时配置取交集；
     - **CMDB 依赖收敛**：主告警与子告警均须关联 CMDB 实例（具备 `bk_obj_id` 与 `bk_inst_id`），策略必须指定主模型及至少一条合法的「目标子模型 + CMDB 关联关系」（支持配置多条关系目标，与 5.3 能力保持一致，修正原型仅单关系的疏漏）。
   - **所属权**：OneModel / CMDB；收敛策略只读查询。
   - **边界**：策略不修改任何实例属性或 CMDB 拓扑关系。

5. **权限空间**
   - **对象**：`space_code`
   - **不变量**：只能属于某一具体空间或全局空间；空间为必选且单选；属于治理硬边界（`scope.space`），不可被 `when` 条件绕过。
   - **所属权**：CMDB 同步而来，KAC 只读使用。
   - **边界**：只决定策略所属空间与匹配准入范围，不修改告警的 `biz`。

6. **生效时间窗**
   - **对象**：`schedule.windows`
   - **不变量**：必选且至少包含一个有效时段；多时段取并集；按策略时区（默认 `Asia/Shanghai`）判定；周期时段禁止跨午夜（结构上预留共享日历 `calendar` 扩展口）。
   - **所属权**：收敛策略内联定义。
   - **边界**：仅决定策略何时生效，不修改告警时间。

---

## 二、三种收敛方案与生命周期边界

1. **自定义依赖收敛（`custom_dependency`）**：
   - 分别配置**主告警（触发告警）条件**与**子告警（被收敛告警）条件**及匹配时间窗口；
   - 子告警条件与 5.3 能力保持一致：既可使用固定值，也可通过整值引用（`valueRef: "$primary.<field>"`）或字符串模板拼接（`valueTemplate: "依赖宿主 ${primary.object} 不可达"`，支持固定文案与多个主告警字段拼接）引用主告警字段值。
2. **CMDB 依赖收敛（`cmdb_dependency`）**：
   - 指定主告警对象模型 + 触发筛选条件，以及**一条或多条**下游目标分支（每条分支包含目标子模型、CMDB 关联关系及可选分支级子告警筛选条件）与匹配时间窗口（与 5.3 多关系能力保持一致）；
   - 主告警发生后，按主告警的 CMDB 实例沿所选各条关系查找直接关联的目标实例，在窗口内命中任一目标分支的告警收敛到该主告警下。
   - > **待产品确认项**（详见 [implementations/08-decisions.md](implementations/08-decisions.md)）：① 5.3 依赖屏蔽的前后双时间窗（`time_range_before` / `time_range_after`）与 5.4 单时间窗 `window` 的取舍；② 5.3 依赖屏蔽的屏蔽原因与告警标签在 5.4 收敛中是否保留。
3. **关联聚合（`aggregate`）**：
   - 配置适用范围（`target` / `alert` 至少一项）、关联分组字段列表（`groupBy`）与时间窗口；
   - 窗口内符合范围且所有选定分组字段均有效且值完全相同的告警，以首个有效告警为主告警，其余收敛为其子告警。
4. **生命周期流转边界**：
   - `收敛中` 为非终态，`被收敛` 为终态；
   - 子告警自身恢复或关闭后，转为 `被收敛` 终态；
   - 主告警恢复或关闭后，其下仍处于 `收敛中` 的子告警统一转为 `被收敛` 终态；
   - 全部子告警恢复时，主告警不受影响，保持原状态。

---

## 三、As Code 设计（`AlertConvergencePolicy`）

遵循 [通用规范](README.md) 的 `Envelope(Scope) + Rules(When + Typed Then)` 结构。策略级公共范围与生效时间保留在 `when`，三种方案的专有收敛语义通过 `then.scheme` 强分型表达。

### 3.1 方案一：自定义依赖收敛（双告警 + `$primary.*` 引用与模板拼接）

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy

metadata:
  id: host-down-converge-heartbeat
  name: 主机宕机收敛心跳丢失
  enabled: true
  description: 主机宕机后 5 分钟内同实例 Agent 心跳丢失或关联内容告警自动收敛

scope:
  space: bkcc__2

spec:
  timezone: Asia/Shanghai

  rules:
    - id: host-down-to-heartbeat
      when:
        schedule:
          windows:
            - type: daily
              startTime: "00:00:00"
              endTime: "23:59:59"
      then:
        decision: converge
        scheme:
          type: custom_dependency
          window:
            value: 5
            unit: minute
          primary:
            alert:
              all:
                - field: name
                  op: contains
                  value: "主机宕机"
          child:
            alert:
              all:
                - field: name
                  op: contains
                  value: "Agent 心跳丢失"
                - field: model_inst_id
                  op: eq
                  valueRef: "$primary.model_inst_id"
                # 同时支持与 5.3 一致的字符串模板拼接（固定文案 + 多个主告警字段）
                # - field: content
                #   op: contains
                #   valueTemplate: "依赖宿主 ${primary.object} 不可达"
```

### 3.2 方案二：CMDB 依赖收敛（支持多条 CMDB 关联关系）

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy

metadata:
  id: switch-down-converge-server
  name: 交换机不可达收敛关联下游设备告警
  enabled: true

scope:
  space: bkcc__2

spec:
  timezone: Asia/Shanghai

  rules:
    - id: switch-to-downstream-cmdb
      when:
        schedule:
          windows:
            - type: daily
              startTime: "00:00:00"
              endTime: "23:59:59"
      then:
        decision: converge
        scheme:
          type: cmdb_dependency
          window:
            value: 5
            unit: minute
          primary:
            model: cw-Switch
            alert:
              all:
                - field: name
                  op: contains
                  value: "设备不可达"
          # 支持一条或多条下游关联目标（多目标之间取逻辑或，与 5.3 多关系能力保持一致）
          targets:
            - model: cw-Host
              relation:
                asstId: "switch_connect_host"     # CMDB canonical 关联关系 ID（含方向语义）
              alert:
                all:
                  - field: name
                    op: contains
                    value: "网络不可达"
            - model: cw-Firewall
              relation:
                asstId: "switch_connect_firewall"
              alert:
                all:
                  - field: name
                    op: contains
                    value: "端口中断"
```

### 3.3 方案三：关联聚合

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertConvergencePolicy

metadata:
  id: prod-host-metric-aggregate
  name: 生产主机告警关联聚合
  enabled: true

scope:
  space: bkcc__0

spec:
  timezone: Asia/Shanghai

  rules:
    - id: host-source-aggregate
      when:
        # 关联聚合复用统一 target + alert 范围（至少填写一项）
        target:
          model: cw-Host
          selector: null
        schedule:
          windows:
            - type: daily
              startTime: "00:00:00"
              endTime: "23:59:59"
      then:
        decision: converge
        scheme:
          type: aggregate
          window:
            value: 5
            unit: minute
          groupBy: ["model_inst_id", "source_name"]
```

### 3.4 `AlertConvergencePolicy` 专属约束与静态校验规则

| 校验项 | 约束规则 | 失败处理 |
| --- | --- | --- |
| `scope.space` | 必填、单值，且为当前租户内合法的具体空间或全局空间 | 拒绝保存/发布 |
| `metadata.name` | 去首尾空白后非空，长度 `1..50`，同一权限空间内唯一 | 拒绝保存/发布 |
| `when.schedule.windows` | 必填且至少 1 条；周期时段 `startTime < endTime`（禁止跨午夜） | 拒绝保存/发布 |
| `then.decision` | 固定枚举 `converge` | 拒绝保存/发布 |
| `then.scheme.window` | `value` 为 `1..1440` 整数，`unit` 为 `minute`（或等价秒/分钟换算在 `1..1440` 分钟内） | 拒绝保存/发布 |
| `custom_dependency` | `primary.alert` 与 `child.alert` 均必填且非空；`valueRef` 仅允许 `$primary.<kac_alert_field>`，`valueTemplate` 中所有 `${primary.<field>}` 变量须属于 `kac_alert_field` 白名单，禁止嵌套自引用；同一叶子中 `value` / `valueRef` / `valueTemplate` 互斥 | 拒绝保存/发布 |
| `cmdb_dependency` | `primary.model`、`primary.alert` 必填；`targets` 非空（支持 1 条或多条），每项须包含合法的 `model`、`relation.asstId`（在当前租户 OneModel 目录中存在合法关联）及非空 `alert` | 拒绝保存/发布 |
| `aggregate` | `when.target` 与 `when.alert` 至少填一项；`groupBy` 至少包含 1 个 `kac_alert_field` 白名单字段且无重复 | 拒绝保存/发布 |

### 3.5 策略可测试性示意（双告警回归测试）

```yaml
tests:
  - name: 同实例心跳丢失在 5 分钟内收敛到主机宕机主告警
    input:
      evaluatedAt: "2026-12-01T10:02:00+08:00"
      activePrimaryAlerts:
        - alertId: ALARM-001
          space: bkcc__2
          alertTime: "2026-12-01T10:00:00+08:00"
          name: "主机宕机"
          model_inst_id: "host-101"
      incomingAlert:
        alertId: ALARM-002
        space: bkcc__2
        alertTime: "2026-12-01T10:02:00+08:00"
        name: "Agent 心跳丢失"
        model_inst_id: "host-101"
    expect:
      matched: true
      decision: converge
      primaryAlertId: ALARM-001
      childStatus: converging

  - name: 不同实例心跳丢失不收敛
    input:
      evaluatedAt: "2026-12-01T10:02:00+08:00"
      activePrimaryAlerts:
        - alertId: ALARM-001
          space: bkcc__2
          alertTime: "2026-12-01T10:00:00+08:00"
          name: "主机宕机"
          model_inst_id: "host-101"
      incomingAlert:
        alertId: ALARM-003
        space: bkcc__2
        alertTime: "2026-12-01T10:02:00+08:00"
        name: "Agent 心跳丢失"
        model_inst_id: "host-102"
    expect:
      matched: false
```
