---
title: 5.4 告警丰富策略
module: kac
updated: 2026-12-01
---

# 告警丰富策略

本规格定义 5.4 告警丰富策略的 L1 领域模型、功能边界及 As Code 定义，遵循 [5.4 告警策略通用 As Code 规范](README.md)（`Envelope(Scope) + Rules(When + Typed Then)`）。

设计聚焦 L1 领域边界与声明式策略契约；补丁工作对象与 OneModel 查询执行沿用 Linkd 现有自定义丰富机制，本文不展开底层代码实现细节。

---

## 一、领域内模型（L1）

1. **原始告警**
   - **对象**：`Raw Alert`（监控系统推送或拉取进入的原始告警）
   - **不变量**：告警丰富处于全链路最前端（接收原始告警 → **告警丰富** → 指纹匹配去重 → 告警抑制）；丰富结果以有序补丁叠加到工作视图，原始告警不可变事实始终保留。
   - **所属权**：告警接入管道生成；告警丰富只读原始事实，并仅对受控可写字段产生丰富补丁。
   - **边界**：禁止改写系统保留与身份字段（如租户、告警源、原始指纹、原始维度、严重度、生命周期状态及受控系统标签）。

2. **告警源接入任务**
   - **对象**：`alert_source_id`
   - **不变量**：每份丰富策略必选且单选绑定一个告警源接入任务（`scope.source`）；同一告警源至多拥有一份丰富策略；策略的管理与可见权限继承该告警源所属的权限空间。
   - **所属权**：告警源接入管理；告警丰富策略仅引用，不修改告警源配置。
   - **边界**：不跨告警源共享同一份丰富规则集（跨源复用通过复制或独立策略资产实现）。

3. **告警字段**
   - **对象**：`kac_alert_field`
   - **不变量**：条件匹配字段与丰富写入目标字段均只能从 `kac_alert_field` 中选择，且写入目标必须属于允许丰富的可写字段白名单。
   - **所属权**：告警字段管理，丰富策略只读引用。
   - **边界**：策略资产不感知 Linkd 底层字段映射与存储路径细节。

4. **对象模型与实例（CMDB）**
   - **对象**：`model / model_inst`（OneModel / CMDB）
   - **不变量**：CMDB 丰富方案必须指定目标对象模型；原始告警缺失 `bk_obj_id` 或 `bk_inst_id` 时，必须分别配置模型匹配或实例匹配条件以定位唯一实例，未定位到唯一实例时不提交半套身份与属性映射。
   - **所属权**：OneModel / CMDB；丰富策略只读查询，绝不修改模型、实例或属性值。
   - **边界**：仅将查得的业务身份与选定实例属性写入告警可写字段，不反向回写 CMDB。

5. **丰富策略与方案**
   - **对象**：`AlertEnrichPolicy`（包含 `cmdb` 与 `normal` 两类有序丰富方案）
   - **不变量**：
     - 同一策略内方案名称唯一（长度上限 30 字符）；
     - 执行顺序固定为**先执行 CMDB 丰富，再执行常规丰富**；各组内按配置顺序从上到下依次执行；
     - 前序方案成功提交的输出作为后序方案的输入视图；
     - 规则的 `when` 在该方案入口判定一次，不因本方案内部字段改写而反复重入。
   - **所属权**：由 KAC 创建、更新、排序、删除并发布到 Linkd 执行。
   - **边界**：Linkd 绝不在运行时自行修改 KAC 发布的丰富配置。

---

## 二、功能与行为边界

1. **两类丰富方案与有序叠加**：
   - **CMDB 丰富（`stage: cmdb`）**：
     - 当原始告警的 `bk_obj_id` 等于所选模型或为空时进入该方案；
     - 若缺失 `bk_obj_id` 需通过 `when.alert`（模型匹配条件）命中；若缺失 `bk_inst_id` 需通过实例匹配条件（告警字段与 CMDB 模型属性比对）定位到唯一实例；
     - 定位成功后，按配置的映射列表将 CMDB 实例属性回填到目标告警字段；默认覆盖已有值（可显式声明 `overwrite: false` 仅在目标为空时回填）。
   - **常规丰富（`stage: normal`）**：
     - 通过 `when.alert` 定义方案应用范围；条件为空表示作用于该告警源的全部告警；
     - 单个方案内可编排多条有序丰富方式（如固定值/模板字段调整 `set`、正则提取 `extract`、文字替换 `replace` 等），按配置顺序提交补丁。
2. **失败隔离与原子提交**：
   - 单个操作或单条方案失败（如未匹配到唯一实例、正则提取未命中）不回滚前序已成功方案的结果，记录诊断信息并继续执行后续独立方案；
   - 单个操作内的多目标写入保持原子提交，不允许同一操作内重复或父子重叠写入同一目标字段。
3. **丰富调试预览（Dry-Run）**：
   - 支持输入样例原始告警或历史原始告警，按当前草稿顺序试算并展示每条方案的命中/跳过/失败状态、产生的字段补丁与最终丰富结果，不落盘、不修改正式配置。

---

## 三、As Code 设计（`AlertEnrichPolicy`）

遵循 [通用规范](README.md) 的 `Envelope(Scope) + Rules(When + Typed Then)` 结构。由于告警丰富处于 `Raw Alert` 接入入口，**`scope` 按告警源绑定（`scope.source`），`when` 仅启用 `alert`（不启用 `target` 与 `schedule`）**。

### 3.1 完整规范示例

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertEnrichPolicy

metadata:
  id: zabbix-prod-enrich
  name: Zabbix 生产接入丰富策略
  enabled: true
  description: 为 Zabbix 生产告警源补充 CMDB 实例属性与标准化字段

scope:
  source: zabbix-prod-01            # 必选单选：告警源接入任务 ID

spec:
  rules:
    # 阶段 1：CMDB 丰富（按数组顺序执行，先于 normal 阶段）
    - id: host-cmdb-enrich
      name: 主机丰富方案
      stage: cmdb
      enabled: true
      when:
        # 仅当原始告警缺失 bk_obj_id 时用于模型匹配；已有 bk_obj_id 则需等于目标模型
        alert:
          all:
            - field: object
              op: contains
              value: "10."
      then:
        mode: lookup_cmdb
        model: cw-Host
        instanceMatch:
          # 当原始告警缺失 bk_inst_id 时，按告警字段与模型属性定位唯一实例
          all:
            - alertField: object
              op: eq
              modelAttr: bk_host_innerip
        mappings:
          - targetField: object
            modelAttr: bk_host_innerip
            overwrite: true
          - targetField: bk_biz_id
            modelAttr: bk_biz_name
            overwrite: true

    # 阶段 2：常规丰富（按数组顺序执行，可读取前序 CMDB 丰富后的视图）
    - id: normalize-db-alert-fields
      name: 数据库告警字段标准化
      stage: normal
      enabled: true
      when:
        # 省略或为空表示作用于该告警源全部告警
        alert:
          all:
            - field: name
              op: contains
              value: "MySQL"
      then:
        mode: transform
        steps:
          - id: set-component
            type: set
            targetField: custom_component
            value: "mysql-cluster"
            overwrite: true
          - id: extract-instance-port
            type: extract
            sourceField: content
            pattern: "port=(\\d+)"
            group: 1
            targetField: custom_port
            overwrite: true
          - id: clean-title-prefix
            type: replace
            sourceField: name
            pattern: "^\\[TEST\\]\\s*"
            replacement: ""
            targetField: name
            overwrite: true
```

### 3.2 `AlertEnrichPolicy` 专属约束与静态校验规则

| 校验项 | 约束规则 | 失败处理 |
| --- | --- | --- |
| `scope.source` | 必填、单值，且必须为当前租户内有效的告警源接入任务；同一告警源仅允许绑定一份丰富策略 | 拒绝保存/发布 |
| `spec.rules[].name` | 去首尾空白后非空，长度 `1..30`，同一策略内唯一 | 拒绝保存/发布 |
| `spec.rules[].stage` | 固定枚举 `cmdb \| normal`；执行顺序按 `cmdb` 组优先、`normal` 组在后，组内按数组顺序 | 拒绝保存/发布 |
| `when` 谓词边界 | 仅允许配置 `when.alert`；禁止配置 `when.target` 与 `when.schedule` | 拒绝保存/发布 |
| `then`（`stage: cmdb`） | `mode` 固定为 `lookup_cmdb`；`model` 必填；`mappings` 至少 1 条，且 `targetField` 必须在可写字段白名单内、禁止写入系统只读身份字段 | 拒绝保存/发布 |
| `then`（`stage: normal`） | `mode` 固定为 `transform`；`steps` 至少 1 条；每条 step 的 `targetField` 必须在可写字段白名单内；`extract` / `replace` 的正则必须编译通过 | 拒绝保存/发布 |
| 同步骤写冲突 | 单个原子步骤内不允许重复或父子重叠写入同一 `targetField` | 拒绝保存/发布 |

### 3.3 策略可测试性示意（Dry-Run / 回归校验）

```yaml
tests:
  - name: CMDB 命中唯一主机并继续执行常规丰富
    input:
      rawAlert:
        source: zabbix-prod-01
        object: "10.0.1.11"
        name: "[TEST] MySQL 连接数高"
        content: "instance port=3306 active connections 95%"
      cmdbFixture:
        - model: cw-Host
          bk_host_innerip: "10.0.1.11"
          bk_biz_name: "核心交易"
    expect:
      ruleStates:
        host-cmdb-enrich: succeeded
        normalize-db-alert-fields: succeeded
      output:
        bk_biz_id: "核心交易"
        custom_component: "mysql-cluster"
        custom_port: "3306"
        name: "MySQL 连接数高"
```
