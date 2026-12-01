---
title: 5.4 告警抑制策略
module: kac
updated: 2026-12-01
---

# 告警抑制策略

本规格定义 5.4 告警抑制策略的 L1 领域模型、功能边界及 As Code 定义，遵循 [5.4 告警策略通用 As Code 规范](README.md)（`Envelope(Scope) + Rules(When + Typed Then)`）。

5.4 已将旧版“关联聚合”迁入 [告警收敛策略](alert-convergence.md)，告警抑制阶段收敛为**内置同指纹去重 + 可配置防抖抑制**。底层滑动窗口与原子计数沿用 Linkd 现有防抖机制，本文不展开具体实现细节。

---

## 一、领域内模型（L1）

1. **原始告警**
   - **对象**：经告警丰富后的 `Raw Alert`
   - **不变量**：仅对**未匹配到已有未关闭有效告警（`Alert`）的新触发原始告警**执行防抖策略评估；同指纹已有未关闭有效告警时，直接由系统内置去重归并/抑制，不进入防抖策略；抑制策略只读原始告警字段，不改写原始告警本体。
   - **所属权**：告警接入与丰富管道输出；抑制策略只读使用。
   - **边界**：被抑制的原始告警仍保留原始记录与流转记录，但**不生成新的 `Alert`**，也不进入后续屏蔽、收敛与处理阶段。

2. **告警指纹**
   - **对象**：`fingerprint`（结合告警源身份）
   - **不变量**：防抖计数以“来源 + 告警指纹”为稳定身份维度；不同来源即使指纹文本相同也独立计数；同一条原始告警重投时复用首次判定结果，不重复累计。
   - **所属权**：告警接入与清洗阶段生成，抑制策略只读。
   - **边界**：抑制策略不改写或伪造指纹。

3. **告警字段**
   - **对象**：`kac_alert_field`
   - **不变量**：高级筛选只能从 `kac_alert_field` 开放字段中选择；实例选择（`target`）和高级筛选（`alert`）至少填写一项，同时配置时取交集。
   - **所属权**：告警字段管理，抑制策略只读。
   - **边界**：用户与策略资产均感知不到 Linkd 标准字段和映射关系。

4. **抑制策略**
   - **对象**：`AlertSuppressionPolicy`
   - **不变量**：
     - 5.4 仅保留**防抖抑制（`debounce`）**一种算法；
     - 同一权限空间内策略名称唯一；
     - 统计时间窗口与触发次数阈值均为必填正整数，范围与 5.3 保持一致（触发次数 `1..10000`；时间窗口 `>= 1`，单位 `second / minute / hour`，换算总时长不超过 30 天；原型中的 `2..9999` / `1..9999` 为简化误标）；
     - 多条策略匹配时，按**更新时间倒序**匹配已启用且当前生效的策略，**仅执行首条命中的策略**。
   - **所属权**：由 KAC 创建、更新、删除、检索并发布到 Linkd 执行。
   - **边界**：Linkd 绝不在运行时自行修改 KAC 发布的抑制策略配置。

5. **对象实例**
   - **对象**：`model / model_inst`（OneModel）
   - **不变量**：模型和实例保持独立非必选；未选模型不可单选实例；实例选择和高级筛选至少填写一项，同时配置时取交集。
   - **所属权**：OneModel。
   - **边界**：策略不修改 `model / model_inst` 的唯一标识和属性。

6. **权限空间**
   - **对象**：`space_code`
   - **不变量**：只能属于某一具体空间或全局空间；空间为必选且单选；属于治理硬边界（`scope.space`），不可被 `when` 条件绕过。
   - **所属权**：CMDB 同步而来，KAC 只读使用。
   - **边界**：只决定策略的所属空间与匹配范围，不修改告警的 `biz`。

7. **生效时间窗**
   - **对象**：`schedule.windows`
   - **不变量**：必选且至少包含一个有效时段；多时段取并集；按策略时区（默认 `Asia/Shanghai`）判定；周期时段禁止跨午夜。
   - **所属权**：抑制策略内联定义（结构上预留共享日历 `calendar` 扩展口）。
   - **边界**：仅控制策略何时参与评估，不改写原始告警时间戳。

---

## 二、功能与行为边界

1. **两段式执行顺序（先去重，再防抖）**：
   - **自动同指纹去重（系统内置，无需策略配置）**：同一来源、同一指纹若已存在未关闭的有效告警 `Alert`，本次原始告警直接归并并抑制，不再生成新告警；
   - **防抖抑制（策略驱动）**：未匹配到活动 `Alert` 的新触发原始告警，按更新时间倒序匹配已启用且当前生效的 `AlertSuppressionPolicy`，**仅执行首条命中策略**；未命中任何抑制策略时直接放行生成 `Alert`。
2. **防抖滑动窗口语义**：
   - 以原始告警首次参与本策略裁决的处理时间 `t` 为基准，在闭区间 `[t - window, t]` 内统计同身份（来源 + 指纹）的不同原始告警数；
   - 未达到 `threshold` 时：抑制本次原始告警，不创建 `Alert`，记录防抖抑制流转记录；
   - 达到 `threshold` 时：放行本次原始告警，生成一条有效告警 `Alert`；
   - 未达阈值期间收到同身份恢复或关闭事件时：清理当前防抖统计，后续新触发重新开始计数。
3. **策略结果预览（Dry-Run）**：
   - 支持按当前权限空间、实例范围与高级筛选试算历史原始告警命中情况，不受生效时间与启停影响，不改动线上防抖计数状态。

---

## 三、As Code 设计（`AlertSuppressionPolicy`）

遵循 [通用规范](README.md) 的 `Envelope(Scope) + Rules(When + Typed Then)` 结构。

### 3.1 完整规范示例

```yaml
apiVersion: kac.kingeye.io/v1alpha1
kind: AlertSuppressionPolicy

metadata:
  id: prod-host-cpu-debounce
  name: 生产主机 CPU 短时波动抑制
  enabled: true
  description: 防止生产主机 CPU 瞬时毛刺产生无效告警
  labels:
    owner: sre-team

scope:
  space: bkcc__2                    # 必选且单选：权限空间硬边界

spec:
  timezone: Asia/Shanghai           # 策略级时区，缺省 Asia/Shanghai
  timeBasis: processed_at           # 防抖窗口与生效时段按处理时间评估

  rules:
    - id: cpu-spike-debounce
      when:
        # 1. 对象与实例范围（与 alert 至少填一项，同时配置取交集）
        target:
          model: cw-Host
          selector: null            # 不筛选实例（该模型下全部实例）

        # 2. 告警字段逻辑树（仅允许 kac_alert_field）
        alert:
          all:
            - field: name
              op: contains
              value: "CPU"

        # 3. 生效时间窗（必填；多时段取并集；工作日/周末统一规范为 weekly）
        schedule:
          windows:
            - type: daily
              startTime: "00:00:00"
              endTime: "23:59:59"
          # calendar:
          #   ref: "cal-work-hours"
          #   mode: include

      then:
        decision: debounce          # 显式防抖决策
        debounce:
          window:
            value: 5                # 正整数，换算总时长不超过 30 天（与 5.3 一致）
            unit: minute            # second | minute | hour
          threshold: 3              # 整数 1..10000（窗口内达到该次数放行生成 Alert，与 5.3 一致）
```

### 3.2 `AlertSuppressionPolicy` 专属约束与静态校验规则

| 校验项 | 约束规则 | 失败处理 |
| --- | --- | --- |
| `scope.space` | 必填、单值，且必须为当前租户内合法的具体空间或全局空间 | 拒绝保存/发布 |
| `metadata.name` | 去首尾空白后非空，长度 `1..50`，同一权限空间内唯一 | 拒绝保存/发布 |
| `when.target` 与 `when.alert` | 至少填写一项；同时配置时取交集；配置 `target.selector` 时必须同时指定 `target.model` | 拒绝保存/发布 |
| `when.alert` | 所有叶子 `field` 必须在 `kac_alert_field` 白名单内；`op` 属于公共统一操作符集；`regex` 必须编译通过 | 拒绝保存/发布 |
| `when.schedule.windows` | 必填且至少 1 条；周期时段 `startTime < endTime`（禁止跨午夜）；`weekly`/`monthly` 日期集合非空 | 拒绝保存/发布 |
| `then.decision` | 固定枚举 `debounce`（禁止在抑制阶段配置关联聚合、屏蔽或处置类动作） | 拒绝保存/发布 |
| `then.debounce.window` | `value >= 1` 正整数，`unit` 枚举 `second \| minute \| hour`，且换算总时长不超过 30 天（与 5.3 一致） | 拒绝保存/发布 |
| `then.debounce.threshold` | `1..10000` 整数（与 5.3 一致；为 1 时首条即放行） | 拒绝保存/发布 |

### 3.3 策略可测试性示意（序列 Dry-Run）

```yaml
tests:
  - name: 5 分钟内第 1、2 次抑制，第 3 次放行生成 Alert
    input:
      sequence:
        - eventId: E1
          processedAt: "2026-12-01T10:00:00+08:00"
          rawAlert: { space: bkcc__2, model: cw-Host, name: "CPU 使用率过高", fingerprint: "fp-1" }
        - eventId: E2
          processedAt: "2026-12-01T10:02:00+08:00"
          rawAlert: { space: bkcc__2, model: cw-Host, name: "CPU 使用率过高", fingerprint: "fp-1" }
        - eventId: E3
          processedAt: "2026-12-01T10:04:00+08:00"
          rawAlert: { space: bkcc__2, model: cw-Host, name: "CPU 使用率过高", fingerprint: "fp-1" }
    expect:
      results:
        - { eventId: E1, decision: suppressed, createAlert: false }
        - { eventId: E2, decision: suppressed, createAlert: false }
        - { eventId: E3, decision: allow, createAlert: true }
```
