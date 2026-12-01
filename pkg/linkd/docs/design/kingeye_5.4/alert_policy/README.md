---
title: 5.4 告警策略通用 As Code 规范
module: kac
updated: 2026-12-01
---

# 5.4 告警策略通用 As Code 规范

本文件是 Kingeye 5.4 告警策略家族（告警丰富、告警抑制、告警屏蔽、告警收敛、告警处理）的公共父规范，用于统一策略的领域抽象、As Code 声明式定义、公共匹配原语与工程校验契约。

具体策略的领域模型、业务不变量与动作定义见各子规格文档；本文不涉及 Linkd / KAC 底层代码实现细节。

---

## 一、设计原则：三类工程资产分离

告警策略 As Code 的目标不是“把页面表单字段写成 YAML”，而是将策略从 UI 表单和引擎代码中解耦，沉淀为可版本化、可 Diff、可静态校验、可试算预览的一等工程资产。

整个策略体系明确拆分为三类资产：

| 资产类型 | 回答的问题 | 在 5.4 告警体系中的对应对象 | 所属权与变更边界 |
| --- | --- | --- | --- |
| **Data Asset（数据资产）** | 当前事实与共享参数是什么？ | 告警字段目录（`kac_alert_field`）、OneModel 模型与实例/拓扑/动态分组、权限空间（`space_code`）、告警标签目录（`alarm_tag`）、共享日历（`Calendar`） | 由各自权威域维护；策略对其**只读引用**，绝不修改原数据 |
| **Policy Asset（策略资产）** | 什么条件下应做出什么决策？ | 本文定义的声明式策略规范（YAML / JSON AST），作为唯一事实源（SSOT） | 由 KAC 管理（创建/更新/删除/校验/发布）；UI 表单与 As Code 文件是同一份 AST 的双向投影 |
| **Engine Asset（执行引擎）** | 如何调度、求值与落盘？ | Linkd 策略流水线执行器、静态校验器、Dry-Run 预览求值器 | 提供稳定、可复用的求值与执行机制；**运行时绝不反向修改 KAC 发布的策略定义** |

---

## 二、5.4 告警流水线与五类策略分型

5.4 将告警策略明确划分为 **Raw Alert（原始告警）** 与 **Alert（告警）** 两个处理域，共五类策略按固定流水线顺序协作：

```text
[Raw Alert 域]
  接收原始告警 ─▶ 告警丰富 (AlertEnrichPolicy) ─▶ 指纹匹配去重 ─▶ 告警抑制 (AlertSuppressionPolicy) ─▶ 生成告警 (Alert)

[Alert 域]
  生成告警 ─▶ 告警屏蔽 (AlertShieldPolicy) ─▶ 告警收敛 (AlertConvergencePolicy) ─▶ 活动告警 ─▶ 告警处理 (AlertHandlePolicy)
```

五类策略共享同一套声明式外壳与 `when` 匹配原语，按 `kind` 隔离治理归属与 `then` 动作边界：

| 策略 `kind` | 中文名称 | 作用对象域 | `scope` 归属 | 多策略匹配机制 | `when` 启用的谓词 | `then` 领域动作（强分型） |
| --- | --- | --- | --- | --- | --- | --- |
| `AlertEnrichPolicy` | 告警丰富 | Raw Alert | `source`（告警源） | 策略内规则顺序叠加 | `alert` | CMDB 丰富、常规字段转换补丁（有序步骤） |
| `AlertSuppressionPolicy` | 告警抑制 | Raw Alert | `space`（权限空间） | 按更新时间倒序，首条命中 | `target` + `alert` + `schedule` | 防抖抑制（`debounce`） |
| `AlertShieldPolicy` | 告警屏蔽 | Alert | `space`（权限空间） | 按更新时间倒序，首条命中 | `target` + `alert` + `schedule`（必填） | 时间屏蔽决策（`shield`）、屏蔽原因、告警标签 |
| `AlertConvergencePolicy` | 告警收敛 | Alert | `space`（权限空间） | 按更新时间倒序（同时间按自定义依赖 → CMDB 依赖 → 关联聚合 → ID 升序），直至收敛成功 | `target` + `alert` + `schedule` | 关联聚合、自定义依赖收敛、CMDB 依赖收敛 |
| `AlertHandlePolicy` | 告警处理 | Alert | `space`（权限空间） | 按优先级（`1..999`）及方案优先级（自动关闭 → 自愈 → 转工单 → 分派）仲裁 | `target` + `alert` + `schedule`（含日历） | `action`: 自动关闭、告警分派、告警转工单、自愈处理 |

---

## 三、通用策略骨架：`Envelope(Scope) + Rules(When + Typed Then)`

所有告警策略统一遵循四段式结构：**元数据信封（`metadata`）+ 治理硬边界（`scope`）+ 评估上下文（`spec` 级参数）+ 规则集（`rules[].when` + `rules[].then`）**。

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: <PolicyKind>

metadata:
  id: <stable-id>               # 稳定语义标识（Git Diff / 同步 / 审计锚点）
  name: <策略名称>               # 展示名称（归属范围内唯一）
  enabled: true                 # 策略启停状态
  description: <可选说明>        # 业务背景说明
  labels:                       # 可选：策略自身的治理标签（区别于告警标签）
    owner: <team>

# 治理与隔离硬边界：由引擎前置强制 AND 校验，永远不可被 when 中的 OR / NOT 绕过
scope:
  space: <space_code>           # 抑制/屏蔽/收敛/处理：必选且单选（具体空间或全局空间）
  # source: <alert_source_id>   # 告警丰富专用：按告警源归属

spec:
  timezone: Asia/Shanghai       # 策略级默认时区（周期时段按此时区求值，不依赖运行节点时区）
  timeBasis: ingested_at        # 时间判定基准（按各策略契约约束可选值）

  rules:
    - id: <rule-id>             # 规则在策略内的稳定标识
      when:                     # 统一领域谓词（target / alert / schedule 彼此固定取交集）
        target: ...             # 对象与实例范围（OneModel）
        alert: ...              # 告警字段逻辑树（kac_alert_field）
        schedule: ...           # 生效时间窗 + 可选共享日历引用
      then: ...                 # 强类型决策与动作（受 kind 白名单约束）
```

### 关键边界约定

1. **标识稳定性（`metadata.id` 与 `rules[].id`）**：不强制人类可读格式，允许 UUID/ULID 或合法 slug；页面创建由后端自动生成稳定唯一 ID，修改 `metadata.name` 时 `id` 保持不变。`metadata.id` 在 `(bk_tenant_id, kind)` 下唯一，`rules[].id` 在单条策略内唯一。
2. **多租户隔离**：`bk_tenant_id` 属于发布与运行时传输信封的强制上下文，策略正文内不允许跨租户引用空间、实例、日历或标签。
3. **`scope` 与 `when` 严格分离**：`space` / `source` 决定策略的权限归属与数据隔离边界，不放入 `when` 条件树，避免逻辑表达式绕过权限范围。
4. **支持单规则与多规则同构**：简单策略（如屏蔽、抑制）通常包含单条 `rule`；丰富、收敛、处理等天然支持多条有序 `rules`，所有策略共用同一骨架。
5. **单一真相源（SSOT）与前端兼容**：持久化层仅保留**单一声明式策略表**（完整 `document` `models.JSONField` 作为唯一配置真源，外层索引列在同一事务内从 `document` 提取派生，禁止绕过 `document` 单独修改外层列）；现有 `alarm_xxx` 存量策略经升级迁移一次性转入后退役，**禁止新旧两套表并存双写**。Web 接口层通过后端 `UI Form DTO ⇄ Canonical Policy AST` 转换层兼容现有前端表单传参，不强迫前端推翻既有控件。

---

## 四、公共 `when` 领域谓词规范

`when` 由三个正交的领域谓词组成；同时配置多项时，引擎按 `target AND alert AND schedule` 求值。各策略 `kind` 通过子规格声明哪些子块可用、必填或禁用。

### 4.1 `when.target`：对象与实例范围（OneModel）

```yaml
target:
  model: cw-Host                # 对象模型 ID；省略或 null 表示不限制模型
  selector: null                # 实例选择器；省略或 null 表示不筛选具体实例（即该模型下全部实例）
```

- **独立非必选不变量**：支持三种合法形态——① 不配 `target`（不限模型与实例）；② 指定 `model` 且 `selector: null`（限定模型、不筛实例）；③ 同时指定 `model` 与 `selector`（限定模型及目标集合）。禁止未指定 `model` 却单独填写 `selector`。
- **选择器形态（复用 OneModel 目标语义）**：`selector` 支持显式实例列表、拓扑节点、动态分组等标准方式；多个选择器取并集后，再与 `scope.space` 权限范围取交集。
- **空范围门禁（适用于抑制/屏蔽/收敛/处理）**：`when.target` 与 `when.alert` **至少填写一项**，同时配置时取交集，防止误配全量无条件策略。

### 4.2 `when.alert`：告警字段条件逻辑树

采用**结构化逻辑树（AST）**作为唯一规范形态，不引入自研通用表达式脚本引擎，确保强类型静态校验及与 UI 表单的无损双向转换。

```yaml
alert:
  all:                          # 逻辑与（AND）
    - field: name               # 必须来自 kac_alert_field 允许筛选的字段 key
      op: eq
      value: "CPU 使用率超过阈值"
    - any:                      # 逻辑或（OR）
        - field: level
          op: in
          values: ["fatal", "warning"]
        - not:                  # 逻辑非（NOT）
            field: content
            op: regex
            value: "timeout$"
```

- **节点定义**：
  - 组合节点：`all: [...]`（全部成立）、`any: [...]`（任一成立）、`not: {...}`（对明确求值结果取反）；允许有界嵌套。
  - 叶子节点：`{ field, op, value }` 或 `{ field, op, values }`（用于集合类操作符）。
- **字段白名单**：`field` 只能引用 `kac_alert_field` 中开放给策略筛选的标准 key；用户与策略资产均不感知 Linkd 内部字段映射。
- **统一操作符集合**（公共组件与引擎共用同一套超集，避免各策略分裂）：

| `op` | 中文语义 | 值形态 | 语义要点 |
| --- | --- | --- | --- |
| `eq` | 等于 | `value`（标量） | 精确匹配；区分缺失、`null`、`""`、`0`、`false` |
| `neq` | 不等于 | `value`（标量） | 对明确求值结果取反 |
| `in` | IN | `values`（非空数组） | 命中集合中任一值即成立 |
| `not_in` | NOT IN | `values`（非空数组） | 对明确求值结果取反 |
| `contains` | 包含 | `value`（字符串） | 子串/词组包含匹配 |
| `not_contains` | 不包含 | `value`（字符串） | 对明确求值结果取反 |
| `regex` | 正则匹配 | `value`（正则串） | 静态校验正则合法性，统一使用引擎标准正则语义 |

- **三值安全语义**：字段不可评估或求值异常不是 `false`，不得通过 `not` / `neq` / `not_in` / `not_contains` 反转成命中。
- **与 UI 表单的双向映射约定**：页面上的 `A/B/C 条件行 + 逻辑关系表达式 (and / or / 括号)` 仅是交互视图。保存时将表达式确定性解析为上述 `all` / `any` / `not` 逻辑树入库与发布；回显时由逻辑树确定性还原为条件行与括号表达式。**As Code 与执行引擎均不包含 `alias A/B` 等 UI 临时编号。**
- **双告警上下文引用与模板拼接（供收敛策略使用）**：叶子节点的值支持整值引用（`valueRef: "$primary.model_inst_id"`）与字符串模板拼接（`valueTemplate: "依赖宿主 ${primary.object} 不可达"`，允许混写固定文本与多个 `${primary.<field>}` 变量，与 5.3 自定义依赖能力保持一致），无需改动逻辑树骨架。

### 4.3 `when.schedule`：生效时间窗与共享日历

```yaml
schedule:
  windows:                      # 多时段取并集；任一窗口命中即在基础生效时段内
    - type: once                # 单次：明确起止日期时间（带时区或遵循 spec.timezone）
      startAt: "2026-11-08T20:00:00+08:00"
      endAt: "2026-11-09T02:00:00+08:00"
    - type: daily               # 每天：同一天内的起止时刻
      startTime: "00:00:00"
      endTime: "06:00:00"
    - type: weekly              # 每周：daysOfWeek 采用 ISO-8601（1=周一 ... 7=周日）
      daysOfWeek: [1, 2, 3, 4, 5]
      startTime: "09:00:00"
      endTime: "18:00:00"
    - type: monthly             # 每月：daysOfMonth 为 1..31，当月不存在的日期自动跳过
      daysOfMonth: [1, 15, 31]
      startTime: "00:00:00"
      endTime: "04:00:00"
  calendar:                     # 可选：引用共享日历资产（Data Asset）
    ref: "cal-prod-maintenance"
    mode: include               # include：与 windows 取交集；exclude：从 windows 中排除日历时段
```

- **时间窗公共约束**：
  - 区间判定采用**两端包含**；`windows` 为空集合时策略不生效；
  - 周期时段（`daily` / `weekly` / `monthly`）要求 `startTime < endTime`，**禁止跨午夜**（跨天场景必须拆分为两个时段）；
  - `once` 要求 `startAt < endAt`；
  - `weekly` 的 `daysOfWeek` 和 `monthly` 的 `daysOfMonth` 均不能为空；
  - “工作日 / 周末”等页面快捷选项在 As Code 层规范化为 `weekly`（`[1,2,3,4,5]` / `[6,7]`），不额外制造重复的周期枚举。
- **日历组合语义**：未配置 `calendar` 时，最终生效时段等于 `windows` 并集；配置 `calendar` 后，按 `include`（交集）或 `exclude`（差集）二次裁剪。

---

## 五、强分型 `then` 约定

`then` 必须严格受所在策略的 `kind` 约束，确保各阶段领域不变量不被破坏：

- 每类 `kind` 仅声明属于本阶段的决策类型与原子动作，**拒绝跨阶段越权动作**（例如 `AlertShieldPolicy` 不允许修改告警标题、等级或触发工单）；
- 决策语义必须**显式表达**（如 `decision: shield`、`decision: debounce`），不依赖“缺省隐含行为”；
- 副作用边界由子规格明确定义（只读本体 vs 生成补丁 vs 附加元数据 vs 外部联动）。

---

## 六、As Code 工程契约

区别于普通配置序列化，凡遵循本规范的策略资产均应满足以下三项工程契约：

1. **Static Validate（静态校验）**：
   - 在策略保存、Git PR 检查及发布到 Linkd 前，执行确定性的静态校验：Schema 完整性（拒绝未知字段）、`scope` 合法性、`kac_alert_field` 白名单与操作符兼容性、正则表达式语法、时间窗合法性（含禁止跨午夜）、以及各 `kind` 的专属不变量；
   - 任何不合法配置必须精准定位到字段路径并拒绝发布，**严禁静默忽略条件或退化为全量匹配**。
2. **Dry-Run / Preview（试算与预览）**：
   - 支持不落盘、不产生真实副作用的试算能力；
   - 页面“结果预览”按 `scope + when.target + when.alert` 匹配已入库告警样本（忽略策略启停与生效时间）；完整模拟试算可额外指定模拟评估时间与输入告警，输出命中与决策详情。
3. **Testability（可单元测试，离线/规格契约）**：
   - 策略的输入（告警视图 + 评估时间 + 引用的数据快照）与输出（是否命中、`then` 决策及附加效果）均为确定性结构；各子规格末尾的 `tests` 作为可执行验收样例与未来 GitOps/CI 离线单测格式，**不落业务数据库表**。

---

## 七、子策略规格目录

- **告警丰富策略**：[alert-enrich.md](alert-enrich.md)（`AlertEnrichPolicy`，Raw Alert 域）
- **告警抑制策略**：[alert-suppression.md](alert-suppression.md)（`AlertSuppressionPolicy`，Raw Alert 域）
- **告警屏蔽策略**：[alert-shield.md](alert-shield.md)（`AlertShieldPolicy`，Alert 域）
- **告警收敛策略**：[alert-convergence.md](alert-convergence.md)（`AlertConvergencePolicy`，Alert 域）
- **告警处理策略**：[alert-handle.md](alert-handle.md)（`AlertHandlePolicy`，Alert 域）
