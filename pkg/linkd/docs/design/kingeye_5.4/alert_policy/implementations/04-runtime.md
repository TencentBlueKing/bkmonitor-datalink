---
title: Linkd 策略求值内核
module: kac
updated: 2026-12-01
---

# Linkd 策略求值内核

Linkd 已经有两种条件实现。旧屏蔽、抑制和合并的 `policy.CompileExpression` 解析 A/B 条件行与布尔表达式，丰富的 `custom.Condition` 已经支持 `all / any / not` 树。5.4 需要补的是对统一 `rules[].when.alert` 的直接编译、白名单字段绑定和逐节点三值求值，让 Lifecycle、Enrich、Handle 和预览使用同一套匹配语义。

## 现有条件实现怎样接入 5.4

| 位置 | 现有输入和执行 | 5.4 如何处理 |
| --- | --- | --- |
| `internal/policy/expression.go`、`internal/policy/condition.go` | `policy.CompileExpression` 将每个 `target_key/condition/target_value` 编译成叶子。`expressionParser` 以 AND 优先于 OR 解析括号及变量，产出 `booleanNode`。组合只含 AND/OR，`must_not_*` 在叶上取反。`Expression.match` 记录各叶结果，任一必要读取出错会令整式不可求值；普通缺字段时负操作可能为 true。 | 保留 v1 解析器服务旧发布。v2 接收 Canonical AST，省掉字符串解析。复用字段读取、类型工具、已编译的正则与候选索引。补节点级 NOT 和 unknown，改造可能因旧布尔语义提前排除候选的索引分支。 |
| `internal/enrich/custom/config.go`、`internal/enrich/custom/run.go` | `custom.Condition` 有 `All/Any/Not`，叶子是 `Left/Operator/Right`；两端可用 JSONPath、模板或转换值。`Program.compileCondition` 递归校验并编译常量正则。`run.condition` 返回 `(bool,error)`，普通叶遇 `ErrMissing` 可返回 false，再经外层 NOT 得 true。另一个 `custom.Predicate` 用于实例属性查询。 | 保留读取丰富工作视图、查询实例、顺序补丁和每步原子提交。在新策略的规则入口用同一个 `AlertTreeMatcher` 读取**当前**有效视图。OneModel 的实例匹配仍由查询谓词负责。无需把任意 JSONPath、模板或实例查询暴露给 `when.alert`。 |
| `internal/policy/evaluate.go`、`internal/policy/preview.go` | `EvaluateConditions` 在已有 Event/Alert 视图上组合当前启停/时段、空间、目标与表达式，线上和 `Previewer` 已共享部分求值代码。 | 将租户/scope、target、alert、schedule 拆成可复用步骤。新型策略入口保留各自的匹配顺序和状态机。进入相同阶段、使用相同视图和快照时，正式执行与完整模拟调用同一编译器及阶段函数。 |

**从屏蔽条件到一次裁决。** 假设租户已把自定义字段 `maint_note` 登记为可筛选文本，并提供其在 Alert 视图中的读路径。表单条件 A 为 `level = fatal`，B 为 `name = CPU`，C 为 `maint_note 不匹配正则 ^test`，关系为 `A and (B or C)`。

1. KAC 把条件翻成 `all[A, any[B, not[C正则叶]]]`，其中 A、B 已展开为 `field/op/value`，C 的正则叶为 `{field: maint_note, op: regex, value: "^test"}`。括号结构和负正则留在 AST，页面代号到此结束。[DTO 到 AST](02-form-validation.md)
2. KAC 按租户及字段用途准备绑定。Linkd 编译固定 `level` 的等级读取、`name` 的标题读取与 `maint_note` 的目录读路径，用 `textregexp.Compile("^test")` 预编译模式。生成的 release 记录规则身份、字段绑定及编译版本。进程加载此 release 时依版本重建或复用编译树。[编译发布](03-publication.md)
3. 在 scope 和时间窗均通过时，输入 `level=fatal, name=CPU`、缺少 `maint_note`，三叶结果为 true、true、unknown，规则命中。仅把 `name` 改成 IO，B 为 false，根为 unknown，不执行屏蔽。即使 B 为 true，换到不符合 scope 的空间也不会进入这棵树。历史范围预览共享树和视图；完整模拟额外重放时段与阶段状态。

以上现状以 Linkd `feat/linkd-2.x-dev@06ddbfdc` 为基线。`AlertTreeMatcher`、`ScheduleCalendarEvaluator` 为拟改造的内部接口。前四类状态推进见[策略执行阶段](04-stages.md)，独立 Handle 分支的接入点见[Handle 进程](05-handle.md)。

## 调用边界

| 调用方 | 读取的事实 | 调用方式及结果 |
| --- | --- | --- |
| Enrich | 租户、来源、原始 Event、当前 evaluation 的可变补丁视图、字段映射和 OneModel 结果 | 核对 `scope.source`，每个方案入口在工作视图上判断一次。动作把成功补丁交给 Enrich 工作对象 |
| Lifecycle | 丰富后的 Event evaluation 或已生成的 Alert，阶段需要的候选、窗口和主子关系 | 先按阶段筛选适用的策略，执行公共匹配与相应的状态转移。只有状态所有者能提交计数、绑定、流转或下一阶段触发 |
| Handle | 有处置资格的 Alert、触发处置的事件、冻结策略和目录版本 | 使用 Alert 视图和相同的 scope、target、alert、schedule 组件。Handle 执行仲裁和处置，保存胜出规则及任务快照 |
| 历史范围 `range` | 当次选择的同租户历史样本、草稿与只读目录 | 只执行 scope、target、alert。返回条件命中，不要求历史样本仍活动。历史范围列表不会伪造阈值放行、主子绑定或处置成功 |
| 完整试算 `simulate`、丰富调试 `enrich_debug` | 同一编译器生成的草稿或发布版、显式时刻、依赖快照、请求私有状态 | 完整试算执行与线上相同的阶段函数。丰富调试运行同一有序补丁程序。只向调用者返回转移、补丁与预期副作用 |

### 拟定内部调用合同

| 组件 | 输入 | 输出与不变量 |
| --- | --- | --- |
| 阶段入口 | `context.Context`、可信租户、来源、阶段、不可变 release/rule、评估视图、时间、只读资产和必要的阶段状态 | 首先核对租户与 scope。外层选择是否应用启用状态及时间窗。该选择由入口模式决定，策略正文无法覆盖 |
| `TargetResolver` | 租户、实际空间、可选 model/selector、告警的模型与实例引用 | 完整的作用域与成员判断，附所用依赖版本或内容摘要。命中前核实空间和实例来自同一快照 |
| `AlertTreeMatcher` | 编译树、类型化字段读取器、可选同租户主告警读取器、预算 | `true / false / unknown`，以及规则 ID、AST 路径及原因码。读字段、编译器版本和具体正则语义与预览一致 |
| `ScheduleCalendarEvaluator` | 已编译窗口、策略时区、有效时刻、可选的租户日历快照 | 是否生效、覆盖该时刻的区间及依赖版本。屏蔽绑定可据此安排下次复查 |
| 阶段状态转移 | 公共求值结果、该阶段的事实、操作身份、上一状态及版本 | 候选放行、屏蔽绑定、主子关系或处置意图。线上通过该阶段的幂等写端口提交，试算使用请求私有状态和记录意图的适配器 |

将公共代码放在现有 `internal/policy` 边界。OneModel 实现留在 `internal/onemodel`，调度、时钟、状态写入、网络动作放在各自的 runtime。每次调用显式传租户和时刻。Handle 使用同一 Go 包，可以通过已有控制面读取依赖或发布物，无需把每次决策发回 KAC。排序、时间和三值逻辑由 Linkd 维护一份实现。

## 事实与范围

- **Raw Alert** 在既有代码中由 `domain.Event` 加对应的 `EventEvaluation` 承接。Enrich 读原始事实并叠加本等级的补丁。抑制读冻结后的 `policy.EventView`。跨等级选候选可先取可匹配策略的并集，最后按实际 evaluation 分开求值。同一 EventID 在同一防抖窗只计一次。原始告警页面折成一行时显示哪个等级，不能反过来决定引擎只评估一个等级。
- **Alert** 用 `policy.AlertView` 为基础。现状以 opening Event 的丰富快照为底，当前状态、等级取 Alert。发布的字段映射需指出字段所用阶段和版本。如果产品字段约定读取最新触发值，应补对应的事实读取和历史版本，不能让 Alert 阶段沿用当次输入 Event 代替。候选索引同样要按该阶段事实构建。
- **租户与来源** 由可信消息/请求提供。先比较发布租户与事实租户。丰富要求实际告警源与 `scope.source` 对应同一租户接入任务，且来源 ID 的两侧身份映射已经确定。标签、日历、目标、关系、锁、索引和运行实例的键均带租户。租户不符是访问错误，不进入条件表达式。
- **空间** 使用真实空间目录。现有 `ResolvePolicyScope` 为普通空间返回对应业务（非 BKCC 可用目录给出的负主键），具体空间通过当前告警业务归属检查；全局作用域由本租户空间的 global 标志决定，告警无需具备业务 ID。显式实例选择仍限定在当前租户及允许业务中。不能将 `bkcc__0` 或任意空空间编码为全局。

## OneModel 目标解析与缓存

| 配置 | 运行步骤 |
| --- | --- |
| 无有效 target | 做 scope 检查，继续判断 alert。不会为了判断字段条件访问实例目录 |
| 仅 model | 检查候选事实的明确模型身份。无需实例 ID，也无需枚举模型全部实例 |
| model + selector | 转换为现有 `onemodel.TargetDescriptor`。显式 `instances`、`topo_node`、`dynamic_group` 各自解析。成员按 canonical `(model_id, model_inst_id)` 求并集，和真实空间范围求交，再判断当前实例是否属于该集合 |

现有 `onemodel.TargetResolver.Resolve` 读取模型、空间、动态组定义，走有界分页。主机与服务实例已有不同的拓扑读取路径。一次完整解析的现有预算包括 256 页、20,000 候选、32 MiB 数据、10,000 最终实例。单个 descriptor 最多 64 个 selector。这些是实现预算。超出返回可诊断的不可求值，不能把截取前 N 条的结果用于匹配。若现网规模超出，在同一个解析适配器内评估分片读取或按实例查成员的实现与成本。页面、Handle 无需再定义一套人数门槛。

复用 `runtime.Dependencies.PrepareTargets`。它以含租户、空间和完整 descriptor 的依赖请求复用首次并发装载；完整快照带 `LoadedAt / ChangedAt` 和成员集合，`ContainsTarget` 为常数成本。当前成功快照最多用一分钟、30 秒开始刷新，刷新并发 4。请求失败或过期不能变成空成功。运行预算应按部署可配置并暴露命中、超时及超预算计数。全局空间无具体目标时只读取空间定义，有 selector 才走受限业务展开。

请求或一次规则评估固定同一依赖快照。线上与试算比较时，携带资产版本或内容摘要，输入同一批成员。若资源端只能提供当前值，响应注明读取时间与当前快照；无法据此还原历史拓扑。

## 字段逻辑树

编译器递归产生 `all(children)`、`any(children)`、`not(child)` 和叶子。每个叶子绑定 `kac_alert_field` 的标准 key、类型、当前阶段合法的读路径、操作符和类型化值。常量和正则在发布/草稿编译时准备完毕。运行时按结构解释 AST；表达式里的 A/B/C、原始告警正文任意路径和脚本均不进入求值。

| 运算 | 为 true | 为 false | 为 unknown |
| --- | --- | --- | --- |
| all | 所有子项为 true | 至少一项为 false | 其余含 unknown |
| any | 至少一项为 true | 所有子项为 false | 其余含 unknown |
| not | 子项为 false | 子项为 true | 子项为 unknown |

根节点只有 true 能执行动作。scope 在树外，与 target、alert、schedule 强制取交集。访问身份错误、请求取消和存储故障通过独立错误通道传播，不能被树短路吞掉。普通叶子因字段缺失、类型不兼容或正则执行失败而不可评估，结果为 unknown，trace 定位到该叶。上表采用三值逻辑，已明确的分支可以独立决定结果，例如 `any(true, unknown)` 为 true。候选索引只用于找可能命中的超集；未建索引的字段、否定节点、主值引用、允许 null 的等值等，都要保守保留可能候选。

| 叶子 | 判定 |
| --- | --- |
| `eq / neq` | 按目录定义的类型比较。合法可空字段显式 null 可以与显式 null 比较；缺失读数是 unknown。空串、0、false 均是各自类型的值。负操作只对明确结果取反 |
| `in / not_in` | 与非空的类型化备选值比较。读取多值字段按字段目录定义的元素语义判断，保留类型；不能把字符串按逗号拆开，也不能将对象序列化为字符串后碰巧命中 |
| `contains / not_contains` | 在明确的字符串值中按子串/词组合同匹配。旧 `wildcard` 对 text 做分词连续匹配、对其他类型走相等，旧口径与新口径逐字段对照；不能一律改个操作符名就发版 |
| `regex` | 复用 `textregexp.Compile / MatchString`。现行实现基于 `regexp2`，支持 .NET 风格和 Unicode，每次匹配超时 100 ms，实际精度受引擎时钟周期影响。复用编译对象。保留现有输入字节预算、节点总预算和整次求值截止，遍历中检查取消，不打印输入文本。超时返回 unknown |
| `valueRef` | 仅在自定义依赖的 child 叶子绑定同租户主 Alert 的白名单字段。按主字段真实类型取值，不进行第二次模板展开。缺失或无法读取主字段返回 unknown。旧 `reference.go` 的 `${field}` 会对部分类型做 Python 风格字符串化，不能复用这一转换 |

当前 `policy.compiledCondition.match` 在缺失或 null 时可由 `must_not_*` 返回 true，`Expression.match` 在任一叶出错时又可能使整树不可求值。5.4 修改节点的结果类型和组合运算。旧 `policy.Value{Present,Data}` 可保留，字段视图需确保每种来源都能区分“未出现”和“显式 null”。候选筛选也要用同一字段类型和版本，否则完整求值可能根本拿不到应判断的策略。业务字段数组、text 分词与空值的精确适用类型见字段编译，覆盖不到的旧条件进入迁移差异报告。

## 生效时间与共享日历

1. 在编译阶段装载 `spec.timezone`（子规格默认 `Asia/Shanghai`），编译 `once/daily/weekly/monthly`。绝对时刻按显式偏移或策略时区解释。周期按本地日历运行，周一为 1，月内不存在的日期跳过。工作日、周末快捷项在 DTO 层展开为 weekly。
2. 每个区间两端包含，多区间取并集。周期不跨午夜，起止必须严格递增；单次可跨日，也要求起点早于终点。现有 `CompileSchedule` 对相等端点只检查“更早”，需收紧到子规格的严格比较。现有 `Schedule.Active` 是整秒语义，最后一秒的子秒有效；`Occurrence / Periods` 可用于冻结覆盖区间及区分夏令时折叠。带歧义的本地绝对时刻由显式偏移消歧。
3. `base = union(windows)`。已配置而列表为空，基础结果为 false；子规格要求 times 非空的在保存时提示。Enrich 没有 schedule，不给它套空集合。无日历时直接取 base，include 算 `base ∩ calendar`，exclude 算 `base − calendar`。基础不命中时无需访问日历。
4. 日历读取端口接受租户、ref、评估范围、策略时区及版本，返回覆盖范围内完整的时段/日期、资源时区和版本。服务不可用且 base 命中时返回 unknown，尤其不可让 exclude 把缺失日历当成空集。缓存键包含租户、ref、版本及查询范围，保存实际数据的时区。具体日历来源、历史版本、全天/DST 精度由资产所有者确认。通用库实现 include/exclude，首期 Handle 使用，其他子规格预留此结构。
5. 分清**首次裁决时刻**和**已建窗口的到期推进时刻**。抑制按首次 `processed_at`，Shield 首次按 `ingested_at`。屏蔽复查看当前定时触发时刻与绑定的冻结时段，不能一直拿首次入库时间判断已经到期的屏蔽。收敛和 Handle 的时基需明确后写入编译产物，不能使用各机器本地时区或每次重试的当前时间。

## 基线代码索引

以下路径均相对 Linkd 的 `pkg/linkd/`。从 datalink 仓库根可用 `git show 06ddbfdc:pkg/linkd/<路径>` 复核，避免工作树后来改变。

| 代码位置 | 可核对的现状 |
| --- | --- |
| `internal/policy/config.go`、`internal/policy/catalog.go` | `Kind.Valid` 仅有 suppression/shield/merge，`Compile` 识别旧 spec。Catalog 按 updated_at 倒序、ID、kind 排序 |
| `internal/policy/evaluate.go`、`internal/policy/candidate.go`、`internal/policy/view.go` | `EvaluateConditions` 包含 firing /启停/时段资格。候选只用必要正向项。EventView 与 AlertView 为两种事实来源 |
| `internal/onemodel/selection.go`、`internal/onemodel/target_resolver.go`、`internal/onemodel/target_live.go` | selector 结构、权限域、分页与数量/字节预算、实时拓扑和服务实例 |
| `internal/policy/runtime/dependencies.go`、`internal/policy/runtime/runtime.go`、`internal/onemodel/query.go` | 依赖缓存及关系读取。旧 relationReader 指定 both，底层 Related 接受 out/in/both |
| `internal/policy/condition.go`、`internal/policy/expression.go`、`internal/policy/reference.go`、`internal/textregexp/regexp.go` | 旧变量表达式和否定、引用模板的字符串化、正则超时实现 |
| `internal/policy/schedule.go`、`internal/policy/preview.go`、`internal/policy/simulation/service.go` | 时间窗、无写入逐样本求值、当前仅 suppression 和 merge 的私有状态模拟 |
