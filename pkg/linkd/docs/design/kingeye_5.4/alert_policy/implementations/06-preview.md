---
title: 结果预览、状态试算与共享日历
module: kac
updated: 2026-12-01
---

# 结果预览、状态试算与共享日历

**这条策略能筛到哪些告警？在指定时刻执行，它会做什么？** 页面上的范围预览和完整试算分别回答这两个问题。 “日历历史时间”是第二个问题的一项输入。丰富页面另有草稿调试，关注的是一条原始告警被改了哪些字段。这些操作共用正式引擎的求值逻辑，试算期间不改告警、不发通知、不建工单。[父规格的预览约定](../README.md)

| 用户想知道什么 | 例子与页面结果 |
| --- | --- |
| **结果预览**　我的范围和条件选对了吗？ | 草稿选“生产空间、主机、严重告警”。昨天的严重主机告警出现在列表，即使草稿还未启用、昨天也不在生效时段。此处只验证空间、目标和告警条件。 |
| **完整试算**　把这条告警放在那个时间，会分派给值班组吗？ | 同一草稿还有“工作日 09:00–18:00，排除维护日历”。取周一 10:00，假设策略启用、其余条件命中且无更高优先策略，维护日不分派，普通工作日给出拟分派动作。若要还原当时结果，还需当时版本的日历、候选策略和告警状态。 |
| **丰富草稿调试**　新规则把原始告警改成什么样？ | 输入一条样本 Event，返回每条规则是否命中、字段前后值及最终工作视图。 |

范围列表略过启停和时段，列表条数只表示有多少告警符合所选条件。验证“预览命中等于线上命中”时，范围列表与线上范围判断比，完整试算与线上最终裁决比。两端使用相同的告警事实、配置、时钟和依赖快照。若把一条十月告警拿到今天的日历上试算，页面应注明“按当前日历试算”；只有取得十月所用的版本和初态，才可以说复现了当时的裁决。用户无需操作三个预览引擎，也无需单开日历预览页。

## 入口与现状

KAC 的 `AlarmPolicyMatchPreviewView` 目前开放 shield/alarm_snapshot；`preview_shield` 从租户内可见 `AlarmEvent` 按 IAM 或本人当前处理权限取候选，按 `-alarm_time, alarm_id` 排序，分批调用 Linkd `POST /api/v1/policies/preview-batch`。现有结果页取至多十个匹配、每批至多 32 个候选，并返回 `next/scanned/unavailable_count`。它校验 `at`，并限定 `ORIGIN` 状态，不能原样充当 5.4 的跨历史状态、忽略时间的范围预览。旧 alarm_snapshot 继续由原功能负责。[现有 Web 视图](../../../../../../src/kingeye/kac/alarm/views/policy.py) · [屏蔽候选枚举](../../../../../../src/kingeye/kac/linkd/shield_preview.py)

Linkd `internal/policy/preview.go`、`preview_batch.go` 已支持真实事实读取、候选或指定版本编译；`internal/policy/simulation/service.go` 复用 Lifecycle、内存存储与虚拟时钟，目前只接受 suppression/merge。`POST /api/v1/enrich/preview` 已可接受候选 enrich 配置、样例/已有 Event 并返回每等级的变化和 trace。KAC `EnrichPreviewSession` 记录的是观察真实处理结果的调试窗口。这张既有表不存试算和测试集。[来源观察窗口](../../../../../../src/kingeye/kac/alarm_collect/enrich_preview/models.py)

## 5.4 请求与响应（拟）

沿用原页面入口及 `count/alarms/next` 等响应字段；扩展类型适配器后，在受信内部边界调用 `POST /api/v2/policies/preview`。只发已授权的样本、草稿或指定版本引用。`id/version` 指 Linkd 的不可变 Release.version；需要试算 KAC 某个本地修订时用 `policy_id/source_revision` 加载当时的 AST，并标出本次实际采用的绑定摘要。指定已发布版直接读其已编译规则及冻结映射，不用今天的目录重新校验历史选择；当前 IAM 仍对历史读取生效。对同一试算会话，分页游标绑定租户、查询/草稿摘要和排序位置，每页重新验明当前访问权限。没有可见权限的关联主告警不在结果中暴露身份或字段。

| mode | 请求补充项 | 参与的计算 | 返回值 |
| --- | --- | --- | --- |
| `range` | kind + 草稿或 `id/version`、候选 Event/Alert 身份、选择的显示字段；告警源或空间由请求资源解析 | 取可见历史样本，用与生产同一编译器、视图、`scope AND target AND alert`；忽略 enabled/schedule，不驱动状态机。依赖方案按主、子角色说明范围；需要 `$primary` 时给定有权访问的主候选。 | 每条含角色、rule_id、`matched/evaluated`、无法求值原因；响应列出本次略过的维度。单次结果不宣称已达到阈值、已绑定或已派单。 |
| `simulate` | `evaluated_at`、时区、Event 序列或 Alert、初始活动告警/绑定/计数和引用快照；支持指定待仲裁的已发布集合加草稿替换同 ID | 与线上一致地评估启停、时间窗/日历、首次触发、级别升级、完整策略排序及各阶段转移；对单一草稿也可只验证其规则，返回模拟范围。 | 返回实际评估时间、Release 或草稿摘要、规则、胜出及未胜出原因、窗口/状态前后、计划的副作用；缺少上下文显示不可复原项。 |
| `enrich_debug` | `scope.source`、输入 Event（或历史 Event 身份）及草稿，必要时指定等级、来源版本 | 使用真实丰富引擎和独立的工作视图，按 CMDB/normal 顺序执行、按步骤提交，保留此前成功的补丁。历史样本应取原始/输入事实，避免对已叠加事实再次重复补丁。 | 每等级逐规则/步骤命中、跳过、错误、字段 before/after 及存在标志、最终工作视图和依赖版本。 |

KAC 从 Web 上下文取得 `bk_tenant_id`，其下所有请求显式传递。抑制范围预览取 Raw Alert 对应的已入库 Event 和评估等级（包括从未生成 Alert 的样本）；屏蔽/收敛/处理取已建 Alert，不能用一个聚合后的 KAC 文档替代原始事件。跨样本分页沿用各事实源的稳定排序和身份，逐项核对 Linkd 返回的 tenant / ID。分页中 `scanned` 统计实际消费的候选，`count` 为本页返回数；零命中且有 next 时继续，读取失败不能记成零命中。Raw Alert 历史权限和索引所需的配套见[风险清单](08-decisions.md)。

## 共用哪些代码

1. KAC 执行与保存同一 DTO 翻译和字段编译，仅将草稿交给只读编译器。试算不保存修订、发布配置、分配真实 Release，也不开真实来源调试窗口。
2. Linkd 统一入口接收 `policy/release + frozen inputs + evaluation mode`。调用与生产相同的 `TargetResolver`、`AlertTreeMatcher`、`ScheduleCalendarEvaluator` 和分型决策函数。范围模式在调用端明确跳过时段；不得改草稿为全天、生造启用配置，或把 ES DSL 作为第二套匹配器。
3. 状态模拟先还原请求内初始状态。以稳定身份处理重复步骤，推进虚拟时钟，运行同一阈值、绑定、到期与 Handle 仲裁逻辑。狭义“从空状态开始”的模拟在结果中标明；历史缺少初始成员、告警级别或当次 OneModel 快照时不能声称复现线上。无线上状态可写端口，窗口和任务均为请求内对象；输出拟执行的命令，不接工单、自愈、发信、审批、关闭或待办队列。
4. 同样的 `unknown` 在两端保留路径及原因，外部资产无法解析时返回 `evaluated=false` 或部分可判定的轨迹。预览用既有独立并发/时限预算，明确区分请求过载、资源不存在、无权访问和单条不可评估。日志只留租户、策略、规则、版本、错误分类和依赖名称。
5. 离线 fixture 给时钟、原始事实、前态、目录及日历快照；分别调用线上决策函数和模拟端口，逐项比较候选、匹配、仲裁、动作参数。副作用用记录器；单独断言真实状态库、队列和远程写调用计数为零。子规格 `tests` 放在代码仓的规格测试输入，不进入业务表。

## 日历的现有能力与新契约

`CalendarModel`、`CalendarItemModel` 对应 `calendar`、`calendar_item`，按租户持有整数日历 ID、事项起止、`repeat`、`parent_id` 与时区。`CalendarViewSet.strategy_calendar_list` 已提供选择入口，`get_calendar` 支持按 ID 或名称查；`list_item` 支持时段/重复事项，但其中“当天秒数”的路径用 `datetime.now(UTC)` 筛选和展开。`notify_calendar_changed` 在提交后通知进程内监听者。它们能提供资产和复用重复规则；目前未核实有可供 Linkd 跨进程调用、指定历史时间并冻结版本的合同。[日历模型](../../../../../../src/kingeye/base/domains/calendar/models.py) · [查询和展开](../../../../../../src/kingeye/base/domains/calendar/operations/item.py) · [变更监听](../../../../../../src/kingeye/base/domains/calendar/listeners.py)

**拟由日历所有者提供租户内只读展开接口。** 请求为 `(bk_tenant_id, ref, from, through, 可选历史 revision)`，以带偏移时刻限定区间。响应为 `resolved_id, revision/digest, covered_from, covered_through, intervals[]`，区间用 UTC 绝对时刻，保留来源 IANA 时区及闭区间语义。平台已有重复与例外定义，在资产侧按显式输入区间及事项自身时区展开，覆盖改期/删除单次、父子事项和 DST。区间多时可分页，完整覆盖与部分/失败分开。策略使用者不能把日历 `ref` 当可修改名称，也不能把 `calendar_ids=[0]` 的“全选”当一份资产。优先沿用已有 ID 的稳定序列化；示例 `cal-holiday` 对整数目录如何解析待确认。

Linkd 按租户、日历身份、修订及覆盖区间缓存不可变结果。日历变更使后续评估按新修订取数；提交监听可触发刷新，同时通过按版本读取或对账处理遗漏。覆盖为空且请求完整时，include 不命中、exclude 保留基础窗；版本不明、数据过期或取数失败不能视作空区间，尤其不能在 exclude 下变成命中。首先计算策略 windows 的并集 W，再求 `W ∩ C` 或 `W ∖ C`。多个相交时段只产一次命中。处置实例冻结触发时判定所用的日历修订；是否追溯历史由日历留存能力决定。回放取不到该版时，可另用当前快照试算并显式标出该差别。
