# Linkd 校验边界梳理与过度校验瘦身计划

## 1. 背景与基本原则

- **调研日期**：2026-11-30
- **基线提交**：`06ddbfdc5`
- **覆盖范围**：`pkg/linkd` 全部非测试 Go 源码（638 个文件，112,042 行）
- **不在本次范围**：测试辅助代码与 `*_test.go` 中的测试夹具；已经确定的外部 HTTP/配置/原始消息契约不削弱。

### 核心工程原则

1. **边界校验（保留）**：只在系统与外部交互或产出非确定性动态结果的边界执行完整校验，包括配置文件与动态配置、原始 Kafka 消息接入与动态清洗产出、动态丰富脚本/补丁与合并模板结果、HTTP API / CLI 外部入参，以及外部依赖（BlueKing / CMDB / OneModel）响应。
2. **内部流转默认可信（瘦身）**：已经通过边界规范化并进入 Linkd 内部（或由 Linkd 自身构造并写入自家存储/Redis）的数据，不再在模块交接、循环遍历、读写回环中层层重复执行全量 `Validate()`（尤其是会重解析和重序列化动态 JSON 的重型 `Alert.Validate()`）。
3. **保留必要的轻量不变量与安全防线**：租户归属比对（`BKTenantID != tenant`）、CAS 版本存在性（`Version.IsZero()`）、状态机关键前置条件（如终态/待完成意图判断）和外部存储硬约束（如文档字节上限、索引/路由安全边界）继续保留，避免用全量深校验替代明确的状态判断。

---

## 2. 现状量化盘点

对基线 `06ddbfdc5` 下 `pkg/linkd` 非测试 Go 代码扫描结果：

- 含 `validate`（不区分大小写）的文件：**304 / 638（47.6%）**
- `validate*` 函数/方法定义：**237 个**，函数体总计 **5,459 行（占全库非测试代码的 4.87%）**
- `validate*` 调用点：**874 处**（未计入 `valid*`、`check*` 及内联防御检查）
- `domain.ValidateIdentityPart` 调用 **101 次**，加上 ES / MySQL / OneModel 各自维护的 `validateIdentity*` 变体，身份正则/长度校验总计 **150+ 处**。

主要热点包分布：

| 包路径 | `validate` 行数 | 定义数 | 性质判断 |
| --- | ---: | ---: | --- |
| `internal/config` | 185 | 53 | 外部配置边界，基本合理 |
| `internal/domain` | 174 | 45 | 核心校验实现；其中重型 `Alert.Validate()` 被内部高频误用 |
| `internal/merge` | 95 | 11 | 内部流转与重试控制过度校验重灾区 |
| `internal/policy/redisstate` | 76 | 9 | 内部 Redis/Lua 读写双向重复校验 |
| `internal/store/elasticsearch` | 63 | 9 | 读写边界与上层重复校验 |
| `internal/store` | 62 | 17 | 内部计划、游标、策略决策重复校验 |
| `internal/controlplane/api` | 44 | 0 | 除入参外，还对自家 Service/Store 返回值二次校验 |
| `internal/policy` + `policy/runtime` | 63 | 7 | 内部快照、决策、策略范围反复校验 |
| `internal/store/mysql` | 34 | 3 | 与上层重复校验 |
| `internal/lifecycle` | 31 | 4 | 主链路及合并/屏蔽操作重复校验 |
| `internal/suppressioncheck` / `suppressioncleanup` / `shieldcheck` | 68 | 10 | 与 `merge/retry_*` 相同的多层重复校验模式 |

---

## 3. 五大过度校验问题清单

### 问题一：重型 `Alert.Validate()` 在内部链路与循环中滥用（性能风险最高）

- **代码证据**：
  - `internal/domain/alert.go:156-167`：`Alert.Validate()` 在 `ValidateState()` 之后会调用 `a.ExtraData.Normalize()` 与 `a.Enrich.Normalize()` 并丢弃返回值。
  - `internal/domain/value.go:196-216`：`JSONObject.Normalize()` 对每个 key 执行完整 token 级 JSON 反序列化 + `json.Marshal` 重编码。
- **问题表现**：全库仅 7 处使用轻量 `Alert.ValidateState()`，却有约 **29 处**直接对内部已流转或已落库的 `Alert` 调用重型 `Alert.Validate()`，大量落在分页/成员批处理循环内：
  - `internal/merge/`（15 处）：`executor.go:79,120,213,627`、`journal.go:321,388,473`、`ending.go:136`、`relations.go:87,235`、`release.go:76`、`member_pool.go:166`、`batch.go:33`、`renderer.go:68`、`lost_wait.go:32`
  - `internal/lifecycle/`（7 处）：`shield.go:118`、`shield_check.go:70`、`merge_link.go:42`、`merge_member_batch.go:47`、`merge_recover.go:57`、`kachook/message.go:55`、`process/shield_requests.go:82`
  - `internal/controlplane/`（4 处）：`api/shield_runtime.go:186,216`、`process/shield.go:97`、`process/shield_hints.go:192`
  - `internal/store/merge_work.go:102`、`internal/suppressioncheck/engine.go:132`
  - 注：`internal/policy/preview.go:208` 属于外部预览边界，保留完整校验。

### 问题二：Cleaner → ES → Lifecycle → Enrich 主链路相邻重复校验

- `internal/cleaner/raw_event.go:96` 与 `internal/cleaner/event_factory.go:150`：同一份 `message.Payload` 连续执行两次 `validateJSONObject`（随后 `event.Normalize()` 还会对 `SourceRawData` 执行第三次 JSON token 解析与重编）。
- `internal/cleaner/event_factory.go:190,228,232`：`ValidateEvaluations` → `event.Normalize()`（内部已调 `e.validate(false)`，再次校验 evaluations/dimensions/labels/values）→ 紧接着 4 行后 `domain.ValidateNormalizedNewEvent(normalized)` 又执行一遍 `e.validate(false)`。
- `internal/store/elasticsearch/event.go:139-151`：即便走 `CreateNormalizedEvents`，`prepareNormalizedBulkEvent` 仍重跑完整 `domain.ValidateNormalizedNewEvent` + `validateIdentity`。
- `internal/lifecycle/plan.go:56,154,377,451,461` 与 `internal/enrich/{enricher,content,scope}.go`：
  - `Process` 入口校验 `ValidateIdentity()`，紧接着 Enrich 内部在 `enricher.go:78`、`scope.go:356`、`content.go:61` 重复调用 `ValidateIdentity()` 与 `ValidateEvaluations()`；
  - `preparePlan` 返回前刚执行 `plan.Validate()`（第 377 行），下一行 `executePlan` 立刻调用 `store.ValidateEventPlan()`（第 461 行，内部再跑一遍 `plan.Validate()`）；
  - `planNewAlert` 刚执行 `alert.Normalize()`（第 451 行），落库 `CreateAlertAfterActiveLookup` 在 `store/elasticsearch/alert.go:75` 再次执行 `alert.Normalize()`。

### 问题三：控制面请求子系统单次请求跨层校验 5~7 次

以 `POST` merge retry 为例：
`controlplane/api/merge_retries.go:110` (`c.Validate`) → `merge/retry_controller.go:65` (`command.Validate`) → `merge/retry_journal.go:66` (`EnqueueRetry`) → `retry_journal.go:51` (`FindRetry`) → `retry_journal.go:39` (`saveRetry` 内 `r.Validate`) → `retry_journal.go:96`（写后立即读回 `FindRetry` + `decodeRetry` 再 `r.Validate`）→ `api/merge_retries.go:119`（API 层对自家 Service 返回值再调 `result.Validate`）。

同一套模式同时存在于：
- `internal/merge/retry_*` + `controlplane/api/merge_retries.go`
- `internal/suppressioncheck/*` + `controlplane/api/suppression_checks.go`
- `internal/shieldcheck/*` + `controlplane/api/shield_checks.go`
- `internal/suppressioncleanup/*` + `controlplane/api/suppression_cleanups.go`

### 问题四：自家存储与 Redis 状态读写双向校验

- `internal/policy/redisstate/`：每个操作写前全量校验入参，写后对自家 Lua 脚本返回的 JSON 再全量 `validate()`，甚至构造假结构体 `(Identity{TenantID: "validation", ...}).Validate()`。
- `internal/store/elasticsearch/codec.go` 与 `internal/store/mysql/codec.go`：读取自家落库文档后仍执行全量 `Normalize()`/`Validate()`，上层拿到后继续重复校验。
- 各 `Journal`（`StartRetry`、`FinishRetry`、`EnqueueRetry` 等）在写入后立刻读回并 `Validate()` + `reflect.DeepEqual`。

### 问题五：内部身份校验泛滥与依赖检查错位

- 内部已知租户/实体 ID 在 `store/elasticsearch`、`store/mysql`、`policy/redisstate`、`onemodel` 等底层读写方法中反复执行正则与长度检查（150+ 处）。
- `internal/merge/executor.go:64-69` 等将结构体依赖非空检查放在每个方法入口反复调用，而不是在构造函数一次性校验。

---

## 4. 应保留的边界清单

以下校验位于外部输入或动态规则产出边界，**不在删除范围**：

1. **配置与动态配置**：`internal/config`、`internal/dynamicconfig`、`internal/eventsource`、`internal/cli` 启动与配置热加载校验。
2. **原始消息接入与清洗出口**：`internal/cleaner` 外部原始 payload 的一次 JSON 校验与清洗结果最终规范化。
3. **动态丰富与策略模板产出**：`internal/enrich/result.go`、`internal/domain/enrich_patch.go`、`internal/policy/merge_template.go`、`internal/policy/config.go`。
4. **外部 HTTP API / CLI 入参**：`internal/controlplane/api` 请求解析与参数校验、`internal/policy/preview.go`、`internal/aicli`、`internal/eventgen`。
5. **外部系统响应**：`internal/blueking`、`internal/cmdb`、`internal/onemodel` 的外部响应与查询边界。

---

## 5. 分阶段瘦身计划

### P0：热路径去重 + 清理内部重型 `Alert.Validate()`（高收益、低风险）

1. **替换/移除内部链路上约 28 处重型 `Alert.Validate()`**：
   - 将 `internal/merge`、`internal/lifecycle`、`internal/controlplane`、`internal/store/merge_work.go`、`internal/suppressioncheck/engine.go` 中对内部/已落库 `Alert` 的 `Alert.Validate()` 降级为轻量 `Alert.ValidateState()` 或移除冗余校验（保留 `Version.IsZero()` 与租户/ID 归属检查；外部预览 `internal/policy/preview.go:208` 保留 `Alert.Validate()`）。
   - 同时评估 `internal/store/elasticsearch/codec.go` 的 `decodeAlertSnapshot`：读回自家写入的 ES 文档时避免对未改动 `ExtraData`/`Enrich` 重复做 JSON 解析与重编码（在确认不破坏现有存储契约测试的前提下收敛）。
2. **消除 Cleaner → ES → Lifecycle → Enrich 主链路相邻重复校验**：
   - `internal/cleaner/event_factory.go`：`event.Normalize()` 已完整执行 `e.validate(false)`，随后仅需检查新建事件状态（`ValidateNewEventState` 逻辑），不再重复跑一遍 `e.validate(false)`；`StandardCleaner` 与 `EventFactory` 不再对同一 `message.Payload` 连续执行两次 `validateJSONObject`（避免重复 token 级扫描）。
   - `internal/store/elasticsearch/event.go`：`CreateNormalizedEvents`（明确仅供 Cleaner 刚规范化后的热路径使用）不再对已规范化事件整套重跑 `event.validate(false)`，仅保留 ES 存储必需的新建状态、路由桶与时间范围检查。
   - `internal/lifecycle/plan.go`：`executePlan` 与 `preparePlan` 在同一 `Process` 调用链内不再连续执行两次 `plan.Validate()`；`CreateAlertAfterActiveLookup` 针对已规范化的新告警避免二次 `alert.Normalize()` 重扫 JSON；Enrich 内部避免在 `enricher.go` / `scope.go` / `content.go` 对已校验事件反复 `ValidateIdentity()` / `ValidateEvaluations()`。
3. **验证要求**：
   - 保持现有所有单元测试与契约测试通过（若个别测试依赖对坏内部状态的拦截行为，明确核对是否属于外部边界测试并做相应判断与记录）。
   - 运行 `go test` / `go vet`（条件允许时执行 `make check`）。

### P1：控制面请求子系统与 `policy/redisstate` 瘦身

1. 收敛 `merge/retry_*`、`suppressioncheck`、`shieldcheck`、`suppressioncleanup` 四套子系统：
   - 校验统一收口在 HTTP API 入口和外部反序列化边界；
   - 移除 API 层对自家 Service 返回值的 `result.Validate()`；
   - 移除 Controller → Journal → `save*` 之间的重复 `Command.Validate()` / `Request.Validate()`；
   - 评估并移除 `Start*`/`Finish*` 的写后立刻读回 + `Validate()` + `DeepEqual`（保留 CAS 版本与必要状态转移检查）。
2. 收敛 `internal/policy/redisstate`：
   - 精简对自家 Lua 脚本返回结构的全量重复校验与“构造假结构体调 `Validate()`”写法；
   - 保留防协议损坏的最小结构检查（字段类型/状态标签/版本匹配）。

### P2：底层存储身份校验收敛与构造期依赖检查

1. 统一并收敛 `store/elasticsearch`、`store/mysql`、`onemodel` 内部底层查询中的重复 `validateIdentity*` / 正则校验，仅在边界保留非空与路由/编码安全防线。
2. 将 `merge.Executor` 等组件的依赖非空检查统一收口至 `New*` 构造函数，移除方法入口重复 `e.validate()`。

---

## 6. 风险与注意事项

- **契约测试约束**：`internal/store/storetest` 及部分单测可能会直接构造非法 `Alert`/`Event` 传入内部方法以测试错误返回。执行 P0 时必须先核查相关单测语义：属于公开/外部契约的保持不变，属于纯内部冗余防御的再收敛。
- **不削弱租户隔离**：所有阶段严格保留 `BKTenantID` 比对、文档 ID 与路由归属核对以及 CAS 版本检查，确保多租户隔离与幂等语义不受影响。

---

## 7. P0 实施记录与 Benchmark 前后对比

### 7.1 已完成改动

1. **内部重型 `Alert.Validate()` 降级/去重（28 处）**：
   - `internal/merge/`（15 处）：`batch.go`、`ending.go`、`executor.go`（4 处）、`journal.go`（3 处）、`lost_wait.go`、`member_pool.go`、`relations.go`（2 处）、`release.go`、`renderer.go` 改为 `ValidateState()`。
   - `internal/lifecycle/`（7 处）：`shield.go`、`shield_check.go`、`merge_link.go`、`merge_member_batch.go`、`process/shield_requests.go`、`kachook/message.go` 改为 `ValidateState()`；`merge_recover.go` 移除与 `readMergeAlert` 完全重复的二次校验块。
   - `internal/controlplane/`（4 处）：`api/shield_runtime.go`（2 处）、`process/shield.go`、`process/shield_hints.go` 改为 `ValidateState()`。
   - `internal/store/merge_work.go`（1 处）与 `internal/suppressioncheck/engine.go`（1 处）改为 `ValidateState()`。
2. **Cleaner → ES → Lifecycle 主链路去重**：
   - `internal/domain/event.go`：`ValidateNormalizedNewEvent` 只校验新建状态（`validateNewEventState`），不再在 `Event.Normalize()` 后重复执行 `event.validate(false)`（同步受益于 `cleaner/event_factory.go`、`merge/renderer.go` 与 `store/elasticsearch/event.go`）。
   - `internal/cleaner/mapper.go` & `event_factory.go`：`StandardCleaner` 已校验过 `message.Payload` 时，`EventFactory` 不再执行第二遍 `validateJSONObject`，并移除 `event.Normalize()` 前重复的 `ValidateEvaluations`。
   - `internal/lifecycle/plan.go`：`preparePlan` 移除与 `executePlan`（`store.ValidateEventPlan`）重复的 `plan.Validate()`；`planNewAlert` 改为 `alert.NormalizeState()`，避免对已规范化的 `ExtraData`/`Enrich` 再次解析重编。
   - `internal/store/elasticsearch/alert.go`：`CreateAlertAfterActiveLookup` 改为走 `alert.NormalizeState()`（外部通用入口 `CreateAlert` 保持完整 `alert.Normalize()`）。

### 7.2 Benchmark 前后对比（Apple M4 Pro，Go 1.26，`-benchmem -count=3` 取中位数）

| Benchmark | Before (ns/op) | After (ns/op) | 耗时变化 | Before → After (B/op) | Before → After (allocs/op) |
| --- | ---: | ---: | --- | --- | --- |
| `AlertValidate/4KB` (`full` → `state`) | 29,274 | 324.1 | **-98.9%（90.3x）** | 32,408 → 0（-100%） | 208 → 0（-100%） |
| `AlertValidate/64KB` (`full` → `state`) | 347,931 | 324.9 | **-99.9%（1071x）** | 463,605 → 0（-100%） | 217 → 0（-100%） |
| `MergeWorkPageFromAlerts`（16 条告警页） | 500,728 | 29,248 | **-94.2%（17.1x）** | 639,303 → 126,228（-80.3%） | 3,382 → 277（-91.8%） |
| `LifecyclePlanAndExecute/prepare_plan_create` | 78,953 | 15,108 | **-80.9%（5.2x）** | 101,520 → 37,812（-62.8%） | 485 → 129（-73.4%） |
| `LifecyclePlanAndExecute/plan_and_execute_create` | 80,197 | 18,574 | **-76.8%（4.3x）** | 110,752 → 46,968（-57.6%） | 506 → 150（-70.4%） |
| `MapperMapMessage`（Cleaner 单条清洗） | 116,674 | 97,979 | **-16.0%** | 127,582 → 111,549（-12.6%） | 1,513 → 1,126（-25.6%） |
| `PrepareNormalizedBulkEvent`（ES 32 条批次） | 295,801 | 273,416 | **-7.6%** | 139,722 → 139,661 | 705 → 704 |
| `ConvertKACMessage`（KAC Hook 转换） | 496,317 | 471,171 | **-5.1%** | 378,261 → 348,202（-7.9%） | 1,073 → 935（-12.9%） |

### 7.3 阶段状态

- **P0**：已完成并通过受影响包单元测试、`go test -race`、`go vet`、`gofmt`、`golangci-lint` 与 benchmark 验证。
- **P1**：已完成并通过受影响包单元测试、`go test -race`、`go vet`、`gofmt`、`golangci-lint` 与 benchmark 验证（详见第 8 节）。
- **P2**：已完成并通过受影响包单元测试、`go test -race`、`go vet`、`gofmt`、`golangci-lint` 与 benchmark 验证（详见第 9 节）。

---

## 8. P1 实施记录与 Benchmark 前后对比

### 8.1 已完成改动

1. **四套控制面请求子系统跨层去重（P1-A）**：
   - `internal/merge/{retry_journal,retry_controller,retry_model}.go`：`EnqueueRetry`/`StartRetry`/`FinishRetry` 引入内部 `enqueueRetryValidated`/`findRetry`/`getRetry`/`validateBody`，消除 `Command.Validate()`/`RetryRequest.Validate()`/`RetryResult.Validate()` 在 Controller → Journal → `saveRetry` → 写后读回之间的重复校验（保留 CAS 读回与 `reflect.DeepEqual` 冲突检测）。
   - `internal/suppressioncheck/{journal,controller,model}.go`：同模式消除 `Enqueue`/`Start`/`Finish`/`Request`/`Execute` 多层重复校验，并移除 `validWindow` 中的伪结构体 `(suppressioncleanup.Window{Epoch: "validate"}).Validate(kind)`。
   - `internal/shieldcheck/journal.go`：消除 `Enqueue` 3 次重复 `Command.Validate()` 与 `Finish` 重复 `Request.Validate()`；写后读回跳过二次全量校验。
   - `internal/suppressioncleanup/{window,journal,batch}.go`：提取 `ValidWindowID` 移除伪结构体 `Epoch: "filter"`；`Run`/`RunBatch` 消除 `r.Validate()` 与 `save()` 内重复校验（单次 `Run` 从 5 次校验降至 1 次 `Cause.Validate` + 1 次 `Result.validate`）。
   - `internal/controlplane/api/{merge_retries,suppression_checks,shield_checks}.go`：保留全部租户/目标/命令作用域比对，移除对自家 Service/Journal 已校验返回值的二次 `.Validate()`（`suppression_cleanups.go` 与 `suppression_runtime.go` 因存在显式 mock 损坏单测保护，保持边界兼容）。
2. **`internal/policy/redisstate` 收敛（P1-B）**：
   - `clip.go` / `aggregation.go` / `merge.go`：提取共享 `validateSourceFingerprint` 与零分配 `isHex64`，消除 `AggregationDecision.validate()` 中构造假租户 `(Identity{TenantID: "validation", ...}).Validate()` 以及 `AggregationRequest.validate()` 中构造假 `ClipRequest` 的写法；`CommitAggregationOwner` 复用已校验的 `AggregationRequest` 字段。
   - `suppression_query.go`：拆分 `SuppressionWindow.validateBody()`，消除 `ReadSuppressionWindow` 中 `Descriptor.validate()` 与 `v.Validate()` 连续两次执行策略校验 + SHA-256 摘要计算的重复；`ListSuppressionMembers` 循环内不再重复校验已校验过的 `tenant`。

### 8.2 Benchmark 前后对比（Apple M4 Pro，Go 1.26，`-benchmem -count=3` 取中位数）

| Benchmark | Before (ns/op) | After (ns/op) | 耗时变化 | Before → After (B/op) | Before → After (allocs/op) |
| --- | ---: | ---: | --- | --- | --- |
| `MergeRetryJournalLifecycle` | 52,142 | 36,267 | **-30.4%** | 36,066 → 28,087（**-22.1%**） | 456 → 308（**-32.5%**） |
| `SuppressionCheckJournalLifecycle` | 37,456 | 28,573 | **-23.7%** | 26,977 → 21,006（**-22.1%**） | 374 → 262（**-29.9%**） |
| `SuppressionCleanupJournal/single` | 18,403 | 13,717 | **-25.5%** | 11,515 → 8,780（**-23.8%**） | 181 → 124（**-31.5%**） |
| `SuppressionCleanupJournal/batch16` | 184,234 | 166,563 | **-9.6%** | 152,991 → 141,181（**-7.7%**） | 1,660 → 1,404（**-15.4%**） |
| `RedisStateValidation/aggregation_decision_validate` | 239.4 | 136.3 | **-43.1%** | 32 → 0（**-100%**） | 1 → 0（**-100%**） |
| `RedisStateValidation/decode_suppression_window` | 5,810 | 5,101 | **-12.2%** | 2,653 → 2,084（**-21.4%**） | 35 → 25（**-28.6%**） |

---

## 9. P2 实施记录与 Benchmark 前后对比

### 9.1 已完成改动

1. **`internal/domain` 身份与 64 位摘要校验零正则、零分配化**：
   - `identity.go` / `event.go` / `alert.go`：用纯 ASCII 字节检查 `isIdentityPart` 替代 `identityPartPattern` 与 `eventSourceIDPattern` 两个正则（惠及全库 101+ 处 `ValidateIdentityPart` 与全部 `Event`/`Alert` 身份校验）。
   - `alert_policy.go` / `alert_merge.go` / `merge_relation.go` / `merge_origin.go` / `merge_identity.go`：用零分配 `isHex64` / `isLowerHex64` 替代 15 处 `hex.DecodeString` 摘要格式检查，消除 `Alert.ValidateState()` 在携带 `Merge`/`Shield` 时的临时切片堆分配。
2. **存储层与外部客户端冗余身份校验清理**：
   - `internal/store/elasticsearch/alert.go`：移除 `normalizeNewAlert` 与 `compareAndSetAlertFromSnapshot` 中在 `Normalize`/`PrepareAlertReplacementFromSnapshot` 之后重复执行并分配 `map[string]string` 的 `validateAlertIdentity`；`FindActiveAlert` 改为直接字段判空与长度检查，消除临时 map 分配。
   - `internal/store/mysql/alert.go` & `event.go`：移除 `CreateAlert` 中冗余的 `validateAlertIdentityColumns`、`FindActiveAlert` 中的临时 map 循环；`createEvent` 将 `event.Normalize()` 后的 `domain.ValidateNewEvent` 改为 `domain.ValidateNormalizedNewEvent` 并移除冗余 `validateIdentity`，消除 MySQL 事件写入时的二次 JSON 重解析。
   - `internal/onemodel/doris.go`：将 `NewDorisClient` 内按调用编译的表名正则提升为包级 `dorisTablePattern`。
3. **构造期依赖校验收口**：
   - `internal/merge/executor.go` & `internal/controlplane/process/merge.go`：新增 `NewExecutor` 在构造期一次性校验必需依赖，移除 5 个运行时方法入口重复的 `e.validate()`。

### 9.2 Benchmark 前后对比（Apple M4 Pro，Go 1.26，`-benchmem -count=3` 取中位数）

| Benchmark | P2 Before (ns/op) | P2 After (ns/op) | 耗时变化 | Before → After (B/op) | Before → After (allocs/op) |
| --- | ---: | ---: | --- | --- | --- |
| `IdentityAndStateValidation/validate_identity_part` | 138.2 | 7.31 | **-94.7%（18.9x）** | 0 → 0 | 0 → 0 |
| `IdentityAndStateValidation/event_validate_identity` | 219.3 | 14.59 | **-93.3%（15.0x）** | 0 → 0 | 0 → 0 |
| `IdentityAndStateValidation/alert_validate_state_merge_shield` | 941.1 | 351.0 | **-62.7%（2.7x）** | 192 → 0（**-100%**） | 6 → 0（**-100%**） |
| `MergeWorkPageFromAlerts`（16 条告警页） | 28,253 | 22,638 | **-19.9%**（较最初 500,728 ns 累计 **-95.5% / 22.1x**） | 126,228 → 124,608 | 277 → 229（**-17.3%**） |
| `ESNormalizeNewAlert` | 1,154 | 807.4 | **-30.0%** | 1,801 → 1,800 | 10 → 10 |



