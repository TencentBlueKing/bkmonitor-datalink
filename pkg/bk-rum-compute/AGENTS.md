# AGENTS.md

减少 LLM 常见编码错误的行为指南，结合 `rum-compute` 项目约束整理。

**权衡：** 这些指南偏向谨慎而非速度。对于琐碎任务，请自行判断。

## 1. 先思考，后编码

**不要假设。不要隐藏困惑。把权衡摆到台面上。**

在实现之前：
- 明确陈述假设；如有不确定或多种解释，列出来主动提问，不要暗自挑选。
- 如果有更简单的方法，直接说出来；该反对时就反对。
- 发现已有代码被用户改动过、与预期不一致时，先向用户确认，不要直接覆盖。

## 2. 简单优先

**用最少的代码解决问题。不要写投机代码。**

- 不要超出需求范围的功能、只用一次的抽象，或未被要求的"灵活性"/"可配置性"。
- 不要为不可能发生的场景写防御性兜底逻辑；每个取值操作直接反映数据来源的真实结构，已明确获取的 key 不要假设它不存在。
- 如果你写了 200 行代码，而它本来可以只写 50 行，那就重写。

问自己："资深工程师会说这个过于复杂吗？"如果是，就简化。

## 3. 手术式修改

**只动必须动的地方。只清理自己造成的混乱。**

- 不"改进"相邻代码、注释或格式，不重构没坏的东西，匹配现有风格。
- 删除因本次修改而未使用的导入/变量/函数；不相关的死代码可提一句，但不要顺手删。
- 检验标准：每一行改动都能追溯到用户的具体需求。

## 4. 目标驱动执行

**定义成功标准。循环执行直到验证通过。**

- "添加校验" → 先写针对无效输入的测试，再让它们通过
- "修复 bug" → 先写能复现该 bug 的测试，再让测试通过
- "重构 X" → 确保重构前后测试全通过

多步骤任务给出简短计划（`[步骤] → 验证：[检查点]`），迭代直至全部检查点通过。

## 5. 本项目架构与红线（强制）

- **版本与语法**：Flink `2.2.1`（Sink 必须使用 Sink V2 `Sink` / `SinkWriter`，无 `SinkFunction`）；JDK 21 toolchain 但编译目标为 **Java 11**（禁止使用 `record`、text blocks、pattern matching `instanceof` 等 Java 17+ 语法）。
- **时间单位**：链路内 `RumEvent` 为**微秒（μs）**；Flink Watermark / 窗口为**毫秒（ms）**；VictoriaMetrics InfluxDB 协议为**纳秒（ns，配 `precision=ns`）**。
- **对象复用**：作业全局开启 `enableObjectReuse()`，下游算子/Sink 只读输入事件、禁止就地修改；向 `Collector` 发射共享集合时须用只读包装（如 `Collections.unmodifiableMap`），避免串数据。
- **Flink 配置顺序**：`env.configure(...)` 会覆盖 `CheckpointConfig`，必须在 `env.enableCheckpointing(...)` 及 `CheckpointConfig` 细项设置**之前**调用。
- **配置单一入口**：所有启动参数集中在 `RumJobConfig` 解析并 fail-fast 校验，拓扑与算子不直接读 `ParameterTool`（ES Sink 适配器除外）。
- **状态与兼容性**：不得随意修改已有算子 `uid()`；窗口 Accumulator 与流转模型必须为标准 POJO，避免退化为 Kryo。

## 6. 编码规范速查（强制）

优先遵守下方硬规则速查；涉及细节（并发、序列化、测试风格等）时按需查阅：
- `docs/specification/code-style.md` — Java 代码风格
- `docs/specification/review.md` — Review 检查清单

**硬规则速查**（每次提交前对照自检）：

- **零警告**：不引入新的编译器警告；无法消除的警告用 `@SuppressWarnings("xxx")` 并附理由注释。
- **日志**：用占位符 `LOG.info("x={}", x)`，禁止字符串拼接；热路径用 `if (LOG.isDebugEnabled())` 包裹日志构造。
- **分支与嵌套**：反转 `if` 条件并提前返回，避免深层嵌套。
- **不可变 + 立即初始化**：类字段尽量 `final`；构造完成后即刻可用，不要 `init()` / `setup()`；用作 Map 键的类必须严格不可变。
- **可空性**：字段、参数、返回值默认非空；可空用 `@javax.annotation.Nullable` 或 `Optional`；`Optional` 仅作返回类型，不作参数或字段。
- **避免重复**：相同字面量提为类顶部 `private static final` 常量；功能重复的代码应抽取而非复制。
- **可测试性**：构造函数不 `new` 外部依赖；不依赖反射 / PowerMock / "Whitebox" 测试。
- **数据处理路径**（每条记录执行的代码，如 `ProcessFunction`、`FlatMap`、`Source`、`Sink`、`Serializer`、`Format`）：
  - 减少每条记录的对象分配（如消除不必要的 Map 拷贝、正则 `Matcher`、中间大字符串）
  - 优先基本类型 / 基本类型数组 / `MemorySegment`
  - 通过 buffer / batch 把昂贵操作（分配、查找、网络 I/O）摊销到多条记录
- **注释**：解释"为什么"，不重复"是什么"/"怎么做"；JavaDoc 写契约与意图。
- **依赖**：不为单个方法加新依赖，优先 JDK 自带能力（如 `java.net.http.HttpClient`、`GZIPOutputStream`）。
- **并发**：避免自建线程 / `CompletableFuture`，优先使用 Flink 已有抽象（如 `ProcessingTimeService`）。
- **集合**：`ArrayList` / `ArrayDeque` 优于 `LinkedList`；Map 多次查找合并为一次（`computeIfAbsent` / `entrySet()`）。
- **Lambda / Stream**：优先非捕获 Lambda 和方法引用；数据处理路径不用 Stream，Stream 仅用于协调型代码并限定在方法内。
- **测试**：JUnit 5 + AssertJ + Arrange-Act-Assert；优先可复用测试实现，避免 Mockito；不设本地 timeout，依赖 CI 全局超时。

## 7. 提交前自检清单

- [ ] `mvn compile` 无新增编译器警告
- [ ] `mvn test` 全通过
- [ ] 公共 API 有意义的 JavaDoc，可空字段/参数/返回值已标注 `@Nullable`
- [ ] 数据处理路径未引入不必要的对象分配，且遵守 `enableObjectReuse()` 只读约束
- [ ] 未破坏已有算子 `uid`（若涉及状态变更，已说明 Savepoint 兼容性）
- [ ] 新增或变更启动参数时，已同步更新 `RumPrecomputeJob` 启动日志与 `docs/overview/parameters.md`
