---
title: 表单、声明式 AST 与静态校验
module: kac
updated: 2026-12-01
---

# 表单、声明式 AST 与静态校验

页面、导入文件、草稿预览和发布使用同一个策略对象。以下层名和 v2 数据结构为 5.4 拟实现接口。现有表单的字段名、详情响应和权限错误继续在 Web 边界处理。

## 一次保存经过哪些层

策略静态校验在 **KAC 把表单转成 Canonical Policy AST 之后、数据库事务写入之前**。页面提交和 As Code 导入在这里汇合。KAC 检查结构、业务约束和引用，Linkd 用线上同版编译器验证执行语义，例如正则能否编译。两边都通过，Policy Service 才保存。下面是 5.4 设计流程。

```mermaid
flowchart TD
    UI["旧页面表单"] --> DTO["Serializer / DTO Adapter<br/>取请求租户、鉴权、解析入参"]
    DTO --> TR["Translator<br/>条件行和逻辑式转为 AST，保留表单位置"]
    AC["As Code 文件"] --> PARSE["解析 YAML 或 JSON<br/>保留源文件位置"]
    TR --> V["KAC Static Validator<br/>公共 Schema、策略专属规则、租户内资产引用"]
    PARSE --> V
    V -->|通过| C["Linkd 同版编译器<br/>只读检查正则、字段绑定和动作参数"]
    TR -->|表达式错误| ERR["返回错误及修改位置"]
    PARSE -->|文件语法错误| ERR
    V -->|配置不合法| ERR
    C -->|编译错误| ERR
    C -->|通过| S["KAC Policy Service<br/>事务保存正文、索引列、不可变修订"]
    S -->|提交成功| OK["返回策略 ID 和本地修订"]
    S -->|on_commit| P["Publisher 进入发布流程"]
```

文件导入与页面保存执行相同的租户和 IAM 检查。依赖服务超时与规则本身有错分开处理。写入事务中的并发修改、唯一约束冲突也由 Policy Service 单独报告。[提交和失败处理](03-publication.md)

## 用户会看到什么错误

Web 保留现有 `RequestParamsError` 外层包装，5.4 拟在 `errors[]` 中返回稳定的 `code`、文字 `message` 和可定位的位置。页面直接显示“一处位置 + 原因 + 改法”；API、CI 和日志按错误码和路径处理。位置映射由翻译层生成，规则名和 A/B/C 只用于本次展示。[现有入参错误入口](../../../../../../src/kingeye/kac/alarm/serializers/base.py)

| 输入或故障 | 页面显示示例 | API / 编辑器定位 |
| --- | --- | --- |
| 已删除条件 B，关系式仍为 `A and B` | 逻辑关系中引用了不存在的条件 B。请删除 B，或重新添加这条条件。 | `unknown_condition_alias`，`dto_path=/policy/expression`，标出 B 的字符位置。此时还没有完整 AST。 |
| 第二个时段选择“每天”，开始 23:00，结束 02:00 | 第 2 个生效时段跨越午夜。请拆成前一天和次日两个时段。 | `period_crosses_midnight`，指向规则 ID 及 `/spec/rules/0/when/schedule/windows/1/endTime`，页面定位第 2 行。 |
| `then.debounce.threshold` 为 1 | 抑制策略“主机抖动”的防抖触发次数为 1。请输入 2 到 9999 之间的整数。 | `debounce_threshold_out_of_range`，页面路由到对应方案的次数输入框；As Code 编辑器定位该叶子。 |
| 无法读取日历目录 | 暂时无法验证关联日历。请稍后重试。 | 依赖失败并标记可重试。目录成功返回但引用不可用时，提示重新选择本租户可用的日历。 |

一条字段错误的结构示例（拟）：

```json
{
  "code": "debounce_threshold_out_of_range",
  "rule_id": "host-flap",
  "path": "/spec/rules/0/then/debounce/threshold",
  "dto_path": "/scheme/0/count",
  "message": "抑制策略“主机抖动”的防抖触发次数为 1。请输入 2 到 9999 之间的整数。"
}
```

`path` 用 JSON Pointer，`dto_path` 指现有表单字段。表达式语法错用原串的字符位置，文件导入可用同次解析产生的行列；某种位置不可用时省略该项。文案模板由 `code` 选取，可插入本用户可见的规则、条件行和约束；不直接展示远端异常、堆栈、凭据或其他租户的资产名称。一次提交想让用户一并修改的独立错误按规则顺序返回。树形解析失败时只报已确定的问题。

## 各层与专属校验

| 层 | 输入 → 输出 | 负责的事 |
| --- | --- | --- |
| Serializer / DTO Adapter | 旧表单 + 已鉴权请求 → 有类型的 DTO 和原字段位置 | 沿用每个页面的 URL、请求包装、选项值和列表形状。取请求租户；详情、修改按租户和 IAM 加载。服务端生成或回填稳定 ID。 |
| Translator | DTO 或 YAML/JSON → Canonical Policy AST + 路径映射 | 解出 `metadata/scope/spec.rules`。As Code 输入直接读数据结构，拒绝重复映射键、自定义构造和未知字段。不执行用户代码。旧条件只在此层出现临时字母。 |
| Static Validator / Compiler | AST + 当前租户可见的引用及引擎能力 → 分型 AST、目录绑定或带路径的错误 | 先做结构和分型校验，再按用途批查字段、模型、标签、流程、日历。调用与 Linkd 同版的只读编译入口验证路径、正则、捕获组和模板；保存、预览、发布及离线 CI 共用校验规则和样例。 |
| Policy Service | 已校验 AST + 原修订 → 本地修订 | 在单次事务中检查并发编辑和唯一性，写 `document`、派生索引、审计及快照。批量操作、克隆、导入也从此处进入。 |
| Publisher | 已提交的身份与修订 → Linkd Release | 重读当前意图，按发布协议冻结编译输入。Linkd 作最终版本校验。详见[发布协议](03-publication.md)。 |

现有 `ExpressionValidator` 和 `ExpressionCompiler` 处理旧语法和 ES 查询，`linkd.enrich.expression_tree` 已有按白名单构造组合节点的实现。复用字段解包、转换测试和只读目录查询；5.4 的策略 AST 编解码只保留一个实现。当前屏蔽、抑制、合并分别向旧 `policy_spec` 传入 `policy` 或条件组；处理页面还会补监控项条件。适配器读页面实际提交的整棵条件，不能剥掉第一行或按固定字符串长度删除 `A and (...)`。[KAC 旧条件实现](../../../../../../src/kingeye/kac/common/policy_utils.py) · [丰富转换](../../../../../../src/kingeye/kac/linkd/enrich.py) · [旧发布转换](../../../../../../src/kingeye/kac/linkd/configuration.py) · [处理表单](../../../../../../src/web/src/projects/kac/src/views/alarm-config/components/edit-handling-strategy.vue)

公共校验按 `apiVersion + kind` 选择显式 Schema。校验唯一稳定的对象/规则 ID、单选所属范围、非空与名称唯一性、互斥的节点形状、一个叶子只选一种值载体、字段/操作符/值类型、`valueRef` 上下文、目录权限与资产有效性。组合嵌套、正则运行预算由约定的引擎能力表提供；不把旧页面行数或某个模拟端点的上限写成各 kind 的业务限制。`target.selector` 依赖 `target.model`。`timezone` 使用策略 IANA 时区，`once` 比较两个绝对时刻，周期开始早于结束；weekly 的 1..7、monthly 的 1..31 均非空。缺省可选块与存在但无有效时段分别处理。两端包含、当月缺日跳过。规则层 `target/alert/schedule` 固定 AND，`scope` 独立置前。

| 分型校验器 | 保存及发布须能解释的约束 |
| --- | --- |
| `AlertEnrichPolicy` | 单来源至多一份。方案名去空白后 1..30 且策略内唯一。`cmdb / lookup_cmdb` 和 `normal / transform` 对应，CMDB 先行，组内有序，只许 `when.alert`。对象属性/实例匹配、映射类型、至少一条映射或步骤、可写目标、保留字段和单步骤重复/祖先路径冲突分别检查。`set/extract/replace` 检查实际引用、模式和捕获组。告警是否已有业务身份在执行时判断。 |
| `AlertSuppressionPolicy` | 单空间，名称去空白后 1..50 且归属内唯一。target 或 alert 至少一项。非空 windows。`decision=debounce`，窗口为正整数（second/minute/hour）且换算总时长不超过 30 天，阈值整数 1..10000（与 5.3 一致）。时钟 `processed_at`。 |
| `AlertShieldPolicy` | 空间、名称、范围、非空 windows 同子规格；首期单规则表单。`timeBasis=ingested_at`、`decision=shield`。reason 去空白后 1..500。按租户解析全部有效 addTags，按首次出现去重；不更改告警治理字段。 |
| `AlertConvergencePolicy` | 单空间、名称、非空 windows、`decision=converge`；同一份策略只能选择三种方案中的一种，所有规则的 `scheme.type` 一致。窗口等价 1..1440 分钟。aggregate 需要范围和非空且无重复的 groupBy。custom_dependency 须有非空主、子树，子树同时支持白名单 `valueRef` 与字符串模板拼接 `valueTemplate`（与 5.3 一致）；cmdb_dependency 须有主模型及非空 `targets[]`（支持一条或多条下游目标模型与具备明确方向的 CMDB 直接关系，与 5.3 一致）。依赖子例未写外层条件的分歧见[待确认事项](08-decisions.md)。 |
| `AlertHandlePolicy` | 单空间、名称、范围、非空 windows、整数 priority 1..999；calendar 配置时 ref 可解析且 mode 为 include/exclude。一份策略只选一种主动作，多规则不得做不同主动作。以动作选择参数 schema；流程、值班组、机器人、模板按租户及可见范围验证；审批打开时审批人非空，重试次数非负；运行中资产失效由 Handle 转手动。 |

## 条件行和逻辑树的双向编解码

**编码。** 读取每行实际别名，先建 `alias → (typedLeaf, dtoPath)`。扫描表达式时记录 token 起止位置，整词识别代号、`and`、`or` 和括号。扩展 DTO 的一元 `not` 走同一解析器。旧页面仍可只输入 `and/or`。语法为 `or := and ("or" and)*`，`and := unary ("and" unary)*`，`unary := "not" unary | "(" or ")" | alias`。左到右解析，同层连续运算生成有序 `all` 或 `any`，保留子树的逻辑次序。禁止把表达式传入 Python、JavaScript 或 Go 运行时执行。表达式结束时必须消费全部 token。多行不能推测隐式连接词；别名错误同时报位置和行，不擅自补条件。

| 表单操作符 | 5.4 叶子 | 旧数据注意事项 |
| --- | --- | --- |
| `term / must_not_term` | `eq / neq` + 单一类型值 | 旧 `term` 数组或隐式字符串化需要比较原语义，不直接拆成字符串。 |
| `terms / must_not_terms` | `in / not_in` + 有序录入的非空 `values` | 依字段目录验证元素类型，禁止以逗号拆任意原字符串。 |
| `wildcard / must_not_wildcard` | `contains / not_contains` | 这是新合同的 UI 投影。旧 Go 会按字段类型采用分词或精确相等，迁移必须对照样例。 |
| `regexp / must_not_regexp` | `regex` 或 `not: {field, op: regex, value}` | 原样保存正则和转义。只在执行边界对明确布尔值取反。 |
| 旧依赖行中的完整 `${field}` | 合法位置的 `valueRef: "$primary.field"` | 混合字面量模板、跨模型关联比较和丰富专用提取不能一律改成相等。见[迁移清单](01-legacy-mapping.md)。 |

**解码。** 按深度优先、子项原顺序分配页面代号（A…Z，随后按控件支持的编号序列），行内容相同也可按出现位置独立编号；逻辑引用重复等价。输出小写连接词、单空格和保证子组边界的括号。单行省略关系时回填该行别名。不修改字段值做转义代号替换。叶子的 `value`、`values`、`valueRef` 和显式 `null` 分开传输。

**带 `not` 的旧控件。** 现有 `rules-match` 的输入校验只辨认 `and/or/()`，单行还会覆盖表达式；直接返回 `not A` 会丢失取反。后端按极性递归投影：遇 `not` 翻转极性，负极性的 `all/any` 互换，在叶子交换 `eq ↔ neq`、`in ↔ not_in`、`contains ↔ not_contains`、`regex ↔ must_not_regexp`。例如 `not(any[A, not B])` 显示为“负 A `and` 正 B”。三值逻辑也满足这组德摩根律。`must_not_regexp` 已在旧抑制后端验证器中，不能据此断言每个页面下拉框均已暴露该值。首选沿用原下拉框补充后端选项及局部校验；多字母编号等可表示性同样用实际控件回传测试。[条件控件](../../../../../../src/web/src/projects/kac/src/components/rules-match/index.vue) · [抑制校验器](../../../../../../src/kingeye/kac/alarm_converge/validation.py)

**无损的边界。** `decode(encode(DTO))` 可规范化空格、括号、行号，同一输入下判定和值类型须相同。只靠现有行和字符串不能区分 `all:[A]` 与 `A`、`not(any[A,B])` 与 `all:[not A,not B]`，也无法保留未显示的动作参数。拟让详情带原修订号（或 ETag），服务端从该修订重新生成原投影和临时的“行位置 → AST 路径、极性”映射。无编辑或只改名时直接沿用原树；只改叶值时按路径反投影，保留组合节点、显式 `not` 和单项分组；对表达式、新增/删除或运算符作了修改的子树按新输入重建，其余规则和未展示字段原样保留。导入导出 AST 直接读写 `document`，无需先过表单，保留用户编排。编辑冲突返回原修订过期，避免把旧表单覆盖到新树。路径映射随请求计算，不落第二份 DTO。需要脱离修订往返的 DTO 在响应中带 `form_projection`，由 API 包装层原样回传，原控件继续操作行和表达式。该临时元数据仅记每个组的原始节点类型及子项次序、叶的原始 op 与行号、解码极性及原投影表达式。例如原树 `not(any[eq(A),regex(B)])` 在控件显示为两条负条件以 and 相连，结构说明仍记 `not(any[row A:eq,row B:regex])`。编码时若组关系未改，将每行的新值及运算符按相应极性反解并填回原位，因此也区分 `not(eq)` 与 `neq`。组关系变动则根据新表达式重建改动的组，未触及的子树按原映射还原。未携带此说明的既有页面由后端按被编辑修订生成相同的信息。两条路径共用同一编解码器；结构说明不参与授权、发布或持久化，收到客户端输入仍由完整 Schema 校验。

| 输入或编辑场景 | 应得到的结果 |
| --- | --- |
| 0 行、空表达式 | 缺省 `when.alert`；普通丰富可作用于该来源全部。其余按 kind 检查模型/实例、主子条件等。拒绝已写表达式却缺行。 |
| A 一行未填表达式；A=0 / false / null / 空串 | 单叶 A；保留值及类型，不按“假值”过滤。 |
| `A or B and C`；`(A or B) and C` | 分别为 `any[A,all[B,C]]`、`all[any[A,B],C]`。多余括号不改变匹配。 |
| `A and (A or B)`；未知 A1；未用行 | 重复引用同一行有确定含义；不存在的整词或有输入却未参与条件的行定位报错。不能把 A1 读成 A。 |
| 删除 B 仍留 `A and B`；新增 C 未接入；`A or ()` | 返回悬空代号、未用行或空操作数的具体路径。更新了关系式后重新编码。 |
| AST 改名/调序；`not(any[regex(A),eq(B)])`；嵌套同类组、一个孩子 | 前两种编辑保持业务 ID；负正则及负等于可用两行 `and` 表达。原修订无编辑往返必须得到原 AST，不靠语义等效掩盖 diff。 |

## 附录：持久化字段与表单适配

`metadata.id` 在租户和 kind 内唯一，`rules[].id` 在该策略内唯一。页面新建时由后端分配 UUID，As Code 接受 UUID、ULID 或合法 slug。编辑以既有 ID 寻址，改名、调序、启停保留 ID。复制生成新策略身份；规则的身份作用域随新策略变化。提交有 ID 的多规则表单时，按 ID 匹配增删改；旧单规则页面从已加载的修订继承 rule ID；旧丰富的一条 AlarmEnrich 记录含两组规则数组，行身份结合来源定位策略。首次导入按冻结版本、stage、原序号登记各 rule ID，后续由显式 ID 定位规则。页面新增多行后再次编辑必须回传后端给出的隐藏 rule ID，不能用行号、名称或内容猜身份。提交未携带身份又重排/重命名的初版多规则表单存在歧义，见[待确认事项](08-decisions.md)。

| DTO 的来源 | 对应 AST | 注意事项 |
| --- | --- | --- |
| `name/is_enable`、现有描述 | `metadata.name/enabled/description` | 页面不显示的 `labels` 等字段从同一已加载修订保留。区别 PATCH 的省略与显式清空。 |
| `space_code` 或来源路由和告警源 ID | `scope.space` 或 `scope.source` | 丰富的管理空间从来源解析，普通策略的全局空间取当前租户目录中的真实身份。 |
| `model_id/target_descriptor` | `when.target.model/selector` | 无目标、仅模型、模型+选择器分别回显；空实例选择不能变成所有租户或拒绝“该模型全部”。选择器按 OneModel 真实形状转换。 |
| `policy` 中以字母为键的行与 `expression` | `when.alert` | `target_key/condition/target_value` 分别转为 `field/op/value(s)`。关系型旧子条件还需走收敛方案翻译。 |
| `activate_times` 中周期、时区、起止、星期/月日 | `spec.timezone`、`when.schedule.windows` | 逐段转换。工作日和周末转 ISO 星期集。多时区别取第一段覆盖其他段。 |
| 防抖 `scheme`、屏蔽 `reason/alarm_tags`、处理 `execute_type` 和动作参数、来源丰富规则 | 对应 kind 的 `then` | 数值和资产标识保留真实类型及租户归属；完整迁移去向见[旧表清单](01-legacy-mapping.md)。 |

**处理页面的两个适配点。** 请求字段是 `execute_type`，页面控件内部才叫 `type`。映射为 `auto_close → auto_close`、`auto_dispatch → dispatch`、`auto_order → create_ticket`、`auto_execute → auto_heal`；旧 `weight` 对应 `spec.priority`。对 `create_source=monitor`，按原绑定返回不可编辑的监控条件行 A（保留 strategy_id 的字段和值及 `is_monitor` 标记），只有绑定时关系为 `A`，附加筛选为 `A and (<其余子树>)`。旧页面会截取这层包装，服务端须用解析树识别，不能按字符偏移猜出绑定；任意 AST 中偶然出现的 strategy_id 也不能当成真实 KMC 绑定。

旧控件的 `emptyCheck`、新增行逻辑用 `!target_value` 判断，处理参数还有 `value || ''` 路径。单靠服务端不能恢复提交前丢失的 0 或显式 null。保留原输入控件，最小调整这几处序列化/校验：按字段及操作符检查属性是否存在，零与 false 值原样回传，null 与空串按该字段合同分别处理。发布前必须测试真实页面回显再保存，不能只测后端字典。[现有条件控件](../../../../../../src/web/src/projects/kac/src/components/rules-match/index.vue)
