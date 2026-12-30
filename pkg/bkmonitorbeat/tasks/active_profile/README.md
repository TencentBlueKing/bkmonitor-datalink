# Active Profile: Perf / Native CPU、Golang / Go CPU、Go Heap、Java / CPU、Allocation、Python / CPU、Wall

Active Profile 由 `bkmonitorbeat` 在目标 Linux 机器上完成采集，不包含也不启动自研常驻
helper。当前实现覆盖四种采集方式：

| `collection_method` | `collection_type` | 采集手段 |
| --- | --- | --- |
| `perf` | `native_cpu` | 直接执行系统 `perf record` / `perf script`，再转换并符号化为 pprof |
| `golang` | `go_cpu` / `go_heap` | HTTP 读取目标进程的 `net/http/pprof` endpoint，产物已带符号 |
| `java` | `java_cpu` / `java_allocation` | 用内嵌的 async-profiler 4.6 attach 目标 JVM 录制 JFR，在子进程里转换为 pprof |
| `python` | `python_cpu` / `python_wall` | 用内嵌的 py-spy 0.4.4 从进程外读取解释器的调用栈（非阻塞），Beat 进程内转换为 pprof |

各采集方式的调度、并发保护、取消、Event 与终态指标完全一致，差异只在采集与产物获取方式。

协议基线见 [`active-profiling-technical-sharing.md`](../../../../docs/active-profiling-technical-sharing.md)
与 [`active-profiling-data-model.md`](../../../../docs/active-profiling-data-model.md)。

## 代码结构

| 目录 | 职责 |
| --- | --- |
| `tasks/active_profile/` | 编排层：调度、进程选择、执行键与运行目录、取消、Event 与上报、轻量 CLI。`collector.go` 按 `collection_method` 注册采集方式 |
| `executor/` | 各采集方式共用的内核：`Request` / `Result`、错误标记、资源保护、子进程治理、产物上限、样本标签与落盘 |
| `executor/perf/` | perf record / perf script、profile 构建与符号化；`perf/pollfix/` 是给 perf record 预加载的 poll 垫片，C 源码、构建脚本与按架构编好的库一起入库 |
| `executor/gopprof/` | Go pprof endpoint |
| `executor/java/` | Java attach 流水线、安全预检、库投放；`java/asyncprofiler/` 内嵌官方 tarball，`java/jfr/` 是 JFR 预检与转换（转换子进程的入口） |
| `executor/python/` | 每进程一条 py-spy、落后截止与提醒、raw 转 pprof、非 Python 进程剔除；`python/pyspy/` 内嵌 PyPI 发布的 wheel |
| `executor/elffile/` | 读取被采集进程的 ELF 文件，不把整张符号表读进内存：地址换算、符号表大小、debuginfo 位置、按地址查函数名 |
| `executor/procfs/` | 目标进程身份（starttime、euid、NStgid、mount namespace、SIGQUIT）、映射文件（`map_files`）与 `/proc/<pid>/root` 下的安全访问，容器场景通用 |
| `executor/internal/executortest/` | 测试辅助：假资源探针、任务配置构造 |

依赖是单向的：各采集方式子包依赖共享内核与 `procfs`，共享内核不依赖任何子包，按采集方式分发
放在编排层。

新增一种采集方式要改的地方：

1. `configs/active_profile.go`：`collection_method` / `collection_type` 常量与 `collector_config` 清洗。
2. `executor/<方式>/`：实现采集并返回 `executor.Result`，通用能力从共享内核与 `procfs` 取，不复制。
3. `collector.go`：实现 `collector`（目标解析、采集、部分成功收敛）并注册到 `collectors`，
   `collector_test.go` 的覆盖测试补上新方式。
4. `event.go` 的配置快照、`execution.go` 的 `errorTypeFor`（有新的错误标记时），以及资源保护的启动余量。
5. 下发模板 `write_active_profile_conf_tpl.sh` 增加该方式的 `collector_config` 分支，重新生成
   support-files；README 补章节，并写明与 SaaS 的上线顺序。

## 两个执行入口

| 入口 | 调度类型 | started | finished | 取消 |
| --- | --- | --- | --- | --- |
| 常驻 Beat（NodeMan 下发） | `once_at` / `cron` | Beat 上报 | Beat 上报 | 支持 |
| 轻量 CLI（BK-JOB 下发） | `immediate` | SaaS 直接写执行表 | CLI 上报 | 支持 |

两个入口共用 `execution.go` 的公共编排层：进程解析、资源保护、采集、上报、取消与终态 Event
完全一致，入口差异只有"是否上报 started"、上报的传输载体，以及终态运营指标只由常驻 Beat 上报
（轻量 CLI 是一次性进程，静默跳过，见"终态运营指标"）。

轻量 CLI 用 build tag `activeprofile` 或 `basetask` 注册，配置从 stdin 读入，避免命令行
长度限制，也不会把整段执行配置留在 `ps` 输出里：

```bash
bkmonitorbeat -c <主配置> -active-profile-run    < single_host_config.json
bkmonitorbeat -c <主配置> -active-profile-cancel < execution_key.json
bkmonitorbeat                -active-profile-match  < process_selector.json
```

前两个子命令必须显式传 `-c`：运行目录由主配置的 `path.data` 推导，这是常驻 Beat 与轻量 CLI
唯一的共同真值来源。`-active-profile-cancel` 对立即执行和计划任务通用。

另有一个内部子命令 `-active-profile-jfr2pprof`，只由 Java 采集经 `/proc/self/exe` 拉起，
平台不调用，见「Java 采集」。

## 匹配预览

`-active-profile-match` 供页面在提交前确认采集目标：JOB 在目标主机执行它并回收 stdout，
SaaS 直接解析。它只读不写——不解析主配置、不创建运行目录、不连 GSE，因此**不需要 `-c`**。

```json
{"process_selector": {"type": "command", "match_pattern": "java", "exclude_pattern": "grep"}}
```

```json
{"processes":[{"pid":2341,"process_name":"java","command":"java -jar app.jar","started_at":1789032616000}]}
```

三种进程定位方式（`command` / `pid_file` / `pid`）返回同一种结构。`command` 是命令行的字面
包含，`exclude_pattern` 是**先排除、后包含**的正则，与采集时的判断顺序一致。

做成 Beat 子命令而不是外部脚本，是因为它与采集共用 `resolveProcesses` 和
`ActiveProfileProcessSelector.Clean()`：预览结果与真正执行时的匹配规则不可能分叉。特别是
`exclude_pattern` 用 Go 的 `regexp`（RE2 语法，不支持 lookahead 与反向引用），平台侧校验必须
按同一套语法——否则通过了平台校验的表达式在 Beat 上编译失败，该任务每轮都以
`config_invalid` 失败上报（同一主机上的其他任务不受影响，见下文"非法任务与向下兼容"）。

输出约定：

- stdout 是**单个 JSON 对象**。这一模式下日志被丢弃（`DevNull`），避免单个进程的 WARN 混进
  结果；失败由非零退出码表达，此时 stdout 是 `{"error_type": ..., "message": ...}`，
  `error_type` 与 finished 同一套取值。
- 匹配不到进程时 `processes` 是空数组，退出码 0——页面要能显示"没有匹配到进程"。采集端把
  同样的情况当失败，是因为那时已经没有可采对象，两者语义不同。
- `command` 是完整命令行，不截断。它会进入 JOB 日志，而进程参数里可能带口令或令牌，这是
  这个接口固有的暴露面，由 JOB 日志的权限与保留期约束。
- `started_at` 是进程启动时间（Unix 毫秒）。PID 会被系统回收，页面冻结用户选择时靠它与
  `pid` 一起确认是同一个进程。
- `command` 与 `started_at` 只服务预览，**不进 Event**：Event 的 `processes` 按协议严格只有
  `pid` 与 `process_name`。

`command` 模式的预览只是当时的快照。协议要求每次执行重新匹配，页面真正冻结下来的是用户
勾选后的 `pid` 列表。

调用方还要处理两件与二进制本身有关的事：

- **不要把 Agent 安装路径写死。** 同一套环境里 `/usr/local/gse` 与 `/usr/local/gse2_*` 都
  可能存在，按固定路径拼出来的 `plugins/bin/bkmonitorbeat` 在部分主机上不存在，脚本会以
  `No such file or directory` 失败。最稳的定位方式是取正在运行的插件进程：
  `readlink -f /proc/$(pgrep -x bkmonitorbeat | head -1)/exe`，取不到再回落到配置路径。
- **老版本二进制没有这个子命令。** 此时 Go 的 flag 包打印 `flag provided but not defined:
  -active-profile-match` 并以**退出码 2** 结束，与"匹配失败"不是一回事，调用方应当识别成
  采集器版本过低。灰度期间新旧混布必然遇到。

## 节点管理下发模板

计划任务（`once_at` / `cron`）的子配置由节点管理渲染 `bkmonitorbeat_active_profile.conf.tpl`
写入 include 目录。模板在插件包的 `project.yaml` 里注册，只注册 Linux 三个架构——freebsd 包是
预编译二进制，不含这个任务类型。模板随插件包做版本管理：打包时 `config_templates[].version`
被改写成插件版本，SaaS 订阅时引用 `latest`。模板由 `script/generate_support_files/
write_active_profile_conf_tpl.sh` 生成，改结构要改生成脚本，不要直接改 `support-files` 下的
产物。

**字段结构由模板定义，SaaS 只按主机拼装值。** 契约是订阅 `params.context.host_tasks` 与
`params.context.target_hosts`：

```json
{
  "host_tasks": {
    "456": [
      {
        "task_id": 1206, "bk_tenant_id": "system", "bk_biz_id": 11, "bk_host_id": 456,
        "name": "native-once-demo", "creator": "admin", "collection_method": "perf", "collection_type": "native_cpu",
        "schedule": {"type": "once_at", "execute_at": 4070880000000, "timezone": "Asia/Shanghai"},
        "process_selector": {"type": "pid", "pids": "2341"},
        "collector_config": {"duration_sec": 15, "frequency_hz": 99, "stack_unwind": "fp"},
        "resource_guard_config": {"auto_stop_on_resource_pressure": true, "max_disk_usage": 1024, "min_mem_level": 100},
        "event_data_id": 110001, "profile_data_id": 110002,
        "profile_app_name": "builtin_profile_app", "profile_service_name": "builtin_profile_app"
      }
    ]
  },
  "target_hosts": [{"bk_host_id": 456, "ip": "10.0.0.1"}, {"bk_host_id": 457, "ip": ""}]
}
```

- key 是 `bk_host_id` 的**字符串**形式。模板用 `cmdb_instance.host.bk_host_id` 取当前主机那一组；
  取不到就下发 `tasks: []`，该主机上的主动 Profiling 计划任务随之全部移出调度。
- 模板按 `collection_method` / `collection_type` / `schedule.type` 只渲染协议规定的字段子集：
  golang 不渲染 `process_selector`，`go_heap` 不渲染 `duration_sec`，java 与 python 的
  `collector_config` 只渲染 `duration_sec`，`once_at` 只有 `execute_at`，`cron` 才有 `cron_expression` 与可选的
  生效窗口；`resource_guard_config` 整段可省略。task 里多出来的键不会进入子配置。
- 不带 java / python 分支的旧模板遇到对应任务会渲染失败（缺少的 perf 字段经 `tojson` 报错），
  整份子配置下发不了，同主机的其他任务也受影响。所以上线顺序是先发布带对应支持的插件包，
  再在 SaaS 开放 Java / Python 类型。
- `target_hosts` 是计划全部目标主机的快照，`ip` 为下发时 CMDB 内网 IP、查不到为空串。全部主机
  共用一份，放在公共上下文而不是每台主机的 task 里，避免订阅参数随主机数平方增长；模板把它原样
  渲染进每个 task，Beat 不用于采集，只写入 Event content。
- 本地运行参数 `perf_path` / `keep_artifacts` / `inline_symbolization` **不在模板里**：平台不
  下发，Beat 用默认值。
- 标量统一经 `tojson` 输出为 JSON 字面量（YAML 的合法子集），命令行规则、cron 表达式和任务名里
  的引号、冒号、`#`、`*` 都不会破坏 YAML。

模板依赖的三样能力都有节点管理的生产先例：在模板里直接取 `cmdb_instance.host.*` 并调用字典
`.get()`（bkmonitorbeat 主配置模板），`tojson` 过滤器（bk-collector 的
`bk-collector-application.conf.tpl`），以及在 context 里放按 `bk_host_id` 分组的映射（监控平台
PingServer 订阅的 `ip_to_items`，一台主机一个订阅）。

### 非法任务与向下兼容

本机全部计划任务都在同一份子配置里，Beat 逐条校验，一条任务不合法只影响它自己：

| 失败 | 例子 | 处理 |
| --- | --- | --- |
| 无法定位执行 | 缺 `task_id` / `bk_host_id` / `event_data_id`，cron 表达式错误，未知 `schedule.type` | 跳过该任务并记 Error 日志：排不进调度，也发不出下游能归属的 Event |
| 本版本不认识的取值 | 后续阶段才实现的 `collection_method`，新的 `process_selector.type` / `stack_unwind` | 保留调度，每轮不采集，只上报 `failed` + `version_unsupported`，`message` 带当前 Beat 版本 |
| 采集配置取值不合法 | `exclude_pattern` 不是 RE2 语法、采集时长超上限 | 保留调度，每轮上报 `failed` + `config_invalid` |

立即执行同样分类：后两类由 CLI 照常连本机 GSE Agent 上报一条 `failed`，送达后退出码 0；第一类
直接报错退出。匹配预览遇到不认识的 `process_selector.type` 返回 `version_unsupported`。

模板引用 `latest`，灰度升级期间"新模板 + 旧 Beat"是常态，协议演进遵守以下约束：

- 新增可选字段：旧 Beat 解析时忽略未知字段，安全。
- 新增枚举值（采集方式、进程选择方式等）：旧 Beat 按上表上报 `version_unsupported`，安全。
- 不修改已有字段的类型：类型不匹配在解析阶段就会让整份子配置失败，逐条校验也兜不住。
- 新增 `schedule.type` 需要 SaaS 按 Beat 版本控制下发：旧 Beat 排不进调度，只能跳过并记日志。

## 执行定位与产物标签

不使用 `run_id` / `profile_id`。一次主机执行由执行键定位：

```text
bk_tenant_id + bk_biz_id + task_id + scheduled_at + bk_host_id
```

三类执行都必须带正数 `task_id`：计划任务为计划 ID，立即执行为 SaaS 提交时建的执行行 ID。

pprof 每个样本携带执行定位与进程标签：`bk_biz_id`、`task_id`、`scheduled_at`、`bk_host_id`、
`ip`（解析不到时省略）、`pid`、`comm`（Go 路径反查不到时省略 `pid`/`comm`）。采集方式和
采集类型不重复写入样本，它们已经保存在对应 Event 中。

## Event

`dimension` 只保留页面筛选、分桶与聚合需要的字段：`bk_tenant_id`、`bk_biz_id`、
`task_id`、`task_name`、`creator`、`bk_host_id`、`schedule_type`、`scheduled_at`、
`collection_method`、`collection_type`、`status`，finished 再加 `process_names`、`process_pids`。
`target` 是执行时 IP，`timestamp` 是事件实际发生时间，不用 `scheduled_at` 冒充。

所有 dimension 值必须是标量字符串。自定义事件 schema 不接受数组，上报数组会被接收端以
`400 dimension '...' value expected string type` 直接拒绝，整条 Event 都不会落库。因此实际
匹配到的进程以逗号拼接成 `process_names` 与 `process_pids` 两个字符串上报（如
`java,java,nginx` 与 `1234,1235,812`）：按 PID 升序，同一 PID 只保留一次，同名进程不去重，
两者按位置一一对应，SaaS 据此还原进程名与 PID。页面对两个维度都做包含匹配，不加首尾分隔符。

进程名里的分隔符在写入 dimension 前归一化为 `_`（`comm` 由进程自行设置，可能含逗号），否则
进程名与 PID 的位置会错开；`event.content.processes` 保留真实进程名。`delivery_test.go` 里有
针对 dimension 类型约束、位置对应和进程名归一化的防回归断言。

其余信息进入 `event.content` 的紧凑 JSON：`schema_version`、`started_at`，finished 再加
`finished_at`、`execution_duration_ms`、`processes`、`message`，两者都携带本次实际
配置快照 `config`，计划任务再携带目标主机快照 `target_hosts`（立即执行的 CLI 不带，由 SaaS
上报的 Event 携带）。`target_hosts` 随目标主机数增长，不计入下面的上限，也不会被降级丢弃；
`event.content` 在 ES 中是 text 字段，没有 keyword 的长度限制。其余部分有 32 KiB 序列化上限，超限时丢弃
`processes` 并在 `message` 中说明原因，结果仍是一段可解析的合法 JSON。配置快照不会被丢弃：选择器各字段
都有大小上限，开启动态采集的 command 不保留 `host_pids`，丢弃 `processes` 后一定放得下。

PID 模式的配置快照在每台主机上携带 `process_selector.config.pids`，下游消费端按
`bk_host_id` 合并出完整的多主机 `host_pids` 配置。

采集端只上报 `succeed/partial_succeed/failed/timeout/cancelled`；`running` 与 `unknown`
由 SaaS 从 started/finished 派生，不写回 Event。符号化统计、执行阶段和结果码都不进入
Event，只留在本机日志。

finished 的 `event.content.error_type` 归类失败原因，SaaS 按类型给出展示文案，`message`
保留原始错误；成功、超时与取消不归类，为空串。归类依据错误链上的标记（`executor.MarkError`
附加，不改变错误文本），没有标记的归为 `collect_failed`：

| error_type | 归入的失败 |
| --- | --- |
| `schedule_expired` | once_at 配置到达本机时已过执行时间 |
| `task_busy` | 同一计划上一轮仍在执行 |
| `process_not_found` | 没有匹配到进程，或采集开始前目标进程全部退出 |
| `empty_profile` | 采集正常结束但没有样本 |
| `perf_unavailable` | 找不到 perf、`perf version` 失败、事件探测失败、字段集不支持、非 Linux |
| `go_endpoint_failed` | Go pprof endpoint 取数或解析失败 |
| `java_attach_failed` | attach JVM 或运行 async-profiler 失败，见「Java 采集」 |
| `python_attach_failed` | py-spy 读取目标失败（权限、解释器版本不支持、py-spy 不可用、截止后不退出），见「Python 采集」 |
| `memory_limit` / `disk_limit` | 资源保护：可用内存低于阈值 / 临时文件超过上限 |
| `report_failed` | 产物投递失败 |
| `config_invalid` | 采集配置取值不合法，如 `exclude_pattern` 不是 RE2 语法、参数越界 |
| `version_unsupported` | 配置使用了当前采集器版本不认识的取值（如后续阶段才实现的采集方式），需要升级采集器 |
| `processes_exited` | `partial_succeed` 的原因：部分进程在采集开始前退出 |
| `collect_failed` | 其余失败 |

perf 采集的 `empty_profile`，`message` 会带上目标进程在采样窗口内实际消耗的 CPU 时间和
单个样本的门槛，例如 `target processes used 23.8ms of CPU during the 30s sampling window;
at 99hz a sample needs 10.1ms of CPU from one thread on one CPU; ...`，用来区分"进程太闲"
和采集故障。CPU 时间读自进程级 CPU 时钟，读不到时（如整机采集）只保留门槛和调参方向。
目标在采样窗口内全部退出时与频率无关，`message` 只说明
`target processes exited during the 30s sampling window`，不给调参建议。进程不存在的
两种情况（没有匹配到、采集开始前已全部退出）在这之前就以 `process_not_found` 失败，
不会走到这里。

目标在采样窗口内全部退出时，perf 会提前结束录制，用 SIGTERM 结束计时用的 `sleep`，再把同一
信号转给自己，因此表现为被 SIGTERM 终止，但 perf.data 已经完整写好。Beat 把这种情况按正常结束
处理：转换退出前采到的样本，终态为 `succeed`，`message` 写明目标大约在采样窗口第几秒退出（成功
终态只有这种情况带 `message`）；一个样本都没有时按上文的 `empty_profile` 失败。本次执行被取消、
超时或资源保护熔断时不属于这种情况。perf 结束录制后还要等 sideband 线程最多 1 秒才退出（见
“perf 版本兼容”），录制耗时不能代表退出时刻，因此 Beat 在录制期间每 200ms 检查一次目标是否已
全部退出：这个秒数和产物的时长都从启动 perf record 算到看到全部退出，比实际退出最多晚一个检查
间隔，并包含 perf 的启动时间。

### once_at 过期

配置在 `execute_at` 之后才到达本机时不再采集，但仍上报一条 `status=failed` 的 finished
（不发 started），`scheduled_at` 取原计划时间，`message` 说明配置晚到。否则用户在
任务历史里只能看到一片空白，无法区分"下发晚了"和"主机根本没起来"。

## 进程定位

`process_selector` 三种模式，每次执行重新解析，不设进程数量上限：

- `command`：`match_pattern` 是命令行的**直接包含字符串**（不是正则），`exclude_pattern`
  是可选排除正则。判断顺序与现有进程采集一致：先按排除正则跳过，再判断包含条件。
- `pid_file`：去空白后解析单个 PID。只读普通文件且不超过 4 KB，FIFO、设备文件和超长
  文件直接按非法跳过；错误信息只带路径，不回显文件内容，因为路径由平台用户填写而 Beat
  以 root 读取。
- `pid`：SaaS 已按主机拆分，只携带当前主机的 `pids`。

匹配结果为空即在解析阶段失败，不启动采集器。preflight 会把目标收敛为当前仍可采集的
进程：解析之后退出的进程被移除，只要还有一个目标就继续采集，此时主机终态为
`partial_succeed`，`message` 列出退出的进程（最多 5 个，其余只给个数）；全部不可用则为 `failed`。

perf 启动时要逐个读取线程、打开事件、整理进程信息，约 0.3 秒，机器忙时更久。期间只要有一个目标退出，perf 就可能
整个启动失败：5.4 报 `exit status 129`，6.6 报 244 或 255。会回收 worker 的服务（php-fpm、设了 `max_requests` 的
gunicorn 等）随时有进程退出，所以每次启动 perf 之前都再剔除一次已退出的目标（含父进程还没回收的僵尸进程），因目标
退出而启动失败时剔除后重试，最多 3 次，探测与录制都如此。仍失败时 `message` 写明退出的 PID。实测 20 个 worker、每秒
约退出 1 个时，不重试几乎每次都失败，重试后 perf 5.4 与 6.6 都没有再失败。开始采样之后退出的目标不影响采集。

多进程用一次 `perf record -p pid1,pid2,...` 覆盖，一次 `perf script` 转成单个合并 pprof，
样本靠 `pid/comm` 区分。转换流式读取 `perf script` 的输出：帧缓冲在样本之间复用，聚合键在
复用缓冲里拼接，同一进程的唯一样本共用一份标签，Location 缓存按结构体键查找，常驻内存主要由
唯一样本数决定。

`process_selector.type: system` 是不进下发协议的本地调试能力，平台不会下发。

## Golang 采集

Go 不使用 `process_selector`，协议要求配置中省略该段；目标由 `collector_config` 的
`ip_address` 与 `port` 决定，指向目标主机上的 `net/http/pprof` endpoint：

| `collection_type` | 请求 | `collector_config` |
| --- | --- | --- |
| `go_cpu` | `GET /debug/pprof/profile?seconds=<duration_sec>` | `ip_address`、`port`、`duration_sec` |
| `go_heap` | `GET /debug/pprof/heap` | `ip_address`、`port` |

`go_heap` 取的是瞬时快照，协议中没有 `duration_sec`；下发该字段会被清零，执行预算退化为
后处理余量，HTTP 请求单独使用 30 秒预算。`frequency_hz` 与 `stack_unwind` 属于 perf，
Golang 采集会清零，不进入 Event 配置快照。

`ip_address` 不做范围限制，按下发值直连（不走环境变量里的 HTTP 代理，否则本机请求会被
发到无关出口）。

响应本身就是带符号的 pprof，因此 Go 路径不涉及 `perf script` 转换与外部符号化，只补齐执行
定位标签。

**产物全程在内存里，正常路径不落盘。** endpoint 的响应读完时整份数据已经在内存中，解析后
的对象图比它还大，写盘再读回来上报不降低内存峰值、只多一次写读。开启资源保护时响应体不能超过
64 MiB，解析前还要过内存预算，见「资源保护」。只有 `keep_artifacts` 打开时才为了事后检查在运行目录里留一份
`profile.pprof`，内容与内存中的完全一致。

因为不写文件，`max_disk_usage` 这项配额对它恒不触发；`min_mem_level` 仍然生效，见「资源
保护」。

运行目录本身仍然会创建：取消标记 `cancel.request` 依赖它。

产物标签与 perf 路径完全一致：`pid/comm` 由 endpoint 的监听地址与端口在**执行采集的主机上**
反查监听进程得到，是**尽力而为**的：

- 只在 endpoint 指向本机时反查：`ip_address` 是回环地址、未指定地址或本机网卡地址；填主机名
  时解析结果必须全部是本机地址。跨主机采集（Beat 在 B、进程在 A）直接跳过，否则会把 B 上
  恰好监听同端口的无关进程标进产物。
- 只认能接收发往 `ip_address` 连接的监听 socket：绑在该地址或通配地址上，同端口绑在其他
  本机地址上的进程不算。
- 权限不足、endpoint 由其他网络命名空间提供、或端口被多个进程以 `SO_REUSEPORT` 共享时同样
  拿不到唯一结果。

拿不到时 `pid/comm` 两个标签保持不存在、Event `processes` 为空，采集本身仍然成功。不写占位值。
跨主机时不改用 `/debug/pprof/cmdline` 补进程名：它拿不到 PID，而 Event `processes` 的每一项
都要求 `pid` 与 `process_name` 同时存在，SaaS 的 PID 候选与筛选都依赖 `pid`。

## Java 采集

Java 和 perf 一样按 `process_selector` 定位目标（不支持本地调试用的 `system`），
`collector_config` 只有 `duration_sec`。Beat 内嵌官方发布的 async-profiler 4.6（linux x64 /
arm64 各一份 tarball，按构建标签只编入当前架构，单测校验 release digest），不依赖目标机器上
的 JDK 工具。其他平台的构建不内嵌，Java 采集以 `java_attach_failed` 失败。async-profiler 以
Apache-2.0 许可发布，tarball 原样入库，其中自带 `LICENSE`。

**前置条件是 Beat 以 root 运行。** 检查放在进程解析和读 maps 之前，非 root 直接以
`java_attach_failed` 失败，提示明确。

### 目标解析

选择器解析出的进程先逐行扫描 `/proc/<pid>/maps`：只有读取成功、内容非空且不含 `libjvm.so` 的
进程才确定不是 JVM（如 shell 包装、grep），直接剔除，不算目标、也不会收到任何信号。升级 JDK
后未重启的 JVM 仍映射着旧库，显示为 `libjvm.so (deleted)` 或 RPM 留下的
`libjvm.so;<8 位十六进制> (deleted)`，同样算 JVM。读不到
或内容为空（已退出、僵尸）的 PID 仍是目标，由下文的预检归为"采集开始前已退出"，否则会被误报
成"都不是 JVM"。一个 JVM 都没有时以 `process_not_found` 失败。

### 每个 JVM 一条流水线

每个 JVM 独立执行 start → 等待 `duration_sec` → stop → 取回，各自计时；同时运行的 asprof
进程最多 8 个，等待采样窗口不占名额，单条命令限 15 秒，超时只让该 JVM 失败。开启资源保护时，等待采样
窗口期间每 2 秒复查一次本轮 JFR、目标 `/tmp` 与目标内存：JFR 超过为它预留的估算体积，或 `/tmp`、内存的
余量低于 32 MiB（预检留出的 64 MiB 被吃掉一半）时提前 stop、删除本轮 JFR，该 JVM 以 attach 失败上报。
预留因此是每个录制的上限，同一文件系统的合计才站得住；不限制 JVM 数量。

1. **预检**，不通过就跳过该 JVM 且不发任何信号：
   - 缓存进程身份：`/proc/<pid>/stat` 第 22 列 `starttime` 的原始 clock ticks（不用只精确到
     秒的 `CreateTime`）、`euid`、`NStgid` 最后一项（4.1 以下内核跨 namespace 时视为未知）。
     start 前、stop 前与失败后都复核 `starttime`，不一致说明 PID 已被复用，**绝不执行 stop**。
   - 在同一次身份检查里再确认 `libjvm.so`：选择器确认之后只传下 PID，执行器稍后才取身份，期间
     PID 可能已被复用成捕获 SIGQUIT 的非 JVM 进程（如 Go 程序，收到 SIGQUIT 会退出），复核
     `starttime` 只会把它当作原目标。取身份之后读 maps（与下面查已加载 async-profiler 是同一次
     扫描），随后核对 `starttime` 未变，这份 maps 就属于这个身份；不再映射 `libjvm.so` 的按采集
     开始前已退出处理，之后每条命令的复核只认这个确认过是 JVM 的身份。
   - 目标没有捕获 SIGQUIT（如 `-Xrs`）时一律跳过，即使已经有 attach socket：jattach 找不到
     socket 时会发 SIGQUIT 拉起 Attach Listener，这个信号会直接杀掉不捕获它的进程。Beat 看到
     socket 也不能放行：jattach 找 socket 的规则（先看 `JATTACH_PATH`，再跟随符号链接 stat
     `/proc/<pid>/root/tmp` 下的文件）与 Beat 看到的未必是同一个，它也没有"只连 socket、绝不发
     信号"的模式。OpenJDK 的 attach API 同样只向捕获 SIGQUIT 的进程发信号（JDK-8342449）。
     每条 asprof 命令拿到执行名额、启动之前还会再核对一次 `starttime` 与此刻的 `SigCgt`，不通过
     就不发命令：排队可能持续数十秒，stop 距预检更是隔着整段录制，期间 PID 可能被复用。只看
     `SigCgt` 不够，Go 程序也捕获 SIGQUIT，收到后却会退出，所以还要核对 `starttime`。核对发生在
     启动 asprof 之前，而不是 jattach 发信号的那一刻，中间隔着 asprof 启动的几毫秒，这期间 PID
     被复用要求 PID 空间绕完一整圈；彻底消除要靠 pidfd（5.3+），3.x 内核上没有。
   - JVM 以 `-XX:+DisableAttachMechanism` 启动时跳过，以 JVM 自己公布的开关为准：它在 JVM 映射的 hsperfdata 里
     （`sun.rt.jvmCapabilities` 的第一位，JDK 的 attach API 也以它为准），经 `map_files` 读取。JVM 关闭了
     hsperfdata（`-XX:-UsePerfData`、`-XX:+PerfDisableSharedMem`）或内核没有 `map_files` 时，才按
     `JAVA_TOOL_OPTIONS`、`JDK_JAVA_OPTIONS`、命令行、`_JAVA_OPTIONS` 的生效顺序识别
     `-XX:[+-]DisableAttachMechanism`，以最后一次出现为准，逐项完整比对。命令行只看主类（或 `-jar` 的文件、
     `-m` 的模块）之前的部分，之后的是应用自己的参数；`JDK_JAVA_OPTIONS` 由 JDK 9 起的 `java` 启动器读取，
     JDK 8（`libjvm.so` 在 `lib/<arch>/server/` 下）不看它。这时只认常见写法，不展开 `@argfile`，也不处理
     环境变量里的引号。
   - maps 里已有不属于本版本的 `libasyncProfiler`（持续 Profiling agent、旧版本 Beat 等）时
     复用它：同一个 JVM 里不能有两份 agent，两份同时录制会争用信号处理器，JDK 8 上的分配采集
     还会同时改写 libjvm 的函数入口。按它在 JVM 里的路径再 load 一次，JVM 会先按路径字符串、
     再按 inode 认出已加载的那份，所以要求映射没有标为 `(deleted)`、且目标根目录下该路径的
     inode 与映射一致；文件已被删除或替换时跳过，要重启 JVM 才能再采。本版本的判定按路径后缀，
     覆盖容器私有 mount namespace、chroot 前缀与 `(deleted)`。本版本的库被清理后会重新投放，
     glibc 按路径名认出已加载的那份；musl（如 Alpine 镜像）只按 inode 认，会装进第二份，这种
     JVM 跳过，要重启才能再采。
   - 目标的内存放得下 async-profiler（只在开启资源保护时检查）：它运行在 JVM 里，占的是业务自己的内存，停止后也不归还，贴着容器
     上限的 JVM 会因此被 OOM killer 杀掉。占用按两部分估算：录制本身 56 MiB（加载与缓冲 8 MiB，调用栈
     按 `memlimit` 32 MiB 的 1.5 倍计，实测峰值合计 42 MiB）；本地库的符号，async-profiler 第一次开始
     录制时会把每个本地库的符号全部复制进 JVM，按各映射文件的字符串表加 4 倍符号表项计（实测 150 万
     符号的库让 JVM 多占 251 MiB，估算 310 MiB）；剥离过的库它改读 debuginfo（`/usr/lib/debug` 下按
     build-id 存放的，或 `.gnu_debuglink` 指向的文件），按 debuginfo 里的符号表计。余量取宿主可用内存与
     JVM 所在 cgroup 各层余量中最小的一个，扣掉占用后至少还要给业务留 64 MiB，否则跳过，`message`
     写明余量、上限与所需。与 `/tmp` 一样按 cgroup 记账，同一容器里的多个 JVM 合计。读不到余量、看不到
     JVM 所在的 cgroup 时同样跳过。
     JVM 里已经有一份 async-profiler（不论版本）时不再要求录制本身的 56 MiB 与已经读入的符号：这些内存停止后
     不归还，已经不在余量里，再要求一遍的话，余量不大的 JVM 采过一次之后就再也采不了。录制还可能涨到上限（最多
     约 42 MiB；调用栈种类极多的程序采 40 秒实测再涨 20 MiB），由留的 64 MiB 与窗口内的复查承担。上次录制之后才
     加载的本地库仍要估算：开始录制的瞬间就会读入它的全部符号，复查来不及（实测采过之后再加载 150 万符号的库，
     下一次采集让 JVM 又多占 248 MiB）。Beat 在每次停止录制前记下该 JVM 已读入的符号量，只要求多出来的部分；记录
     在进程内，按 PID 与启动时间区分，没有记录时分不出哪些库是新的，按全部库要求。
   - 目标 `/tmp` 在内存里（tmpfs、ramfs）时跳过（这一条和下面两条同样只在开启资源保护时检查）：文件占的是 JVM 所在 memory cgroup 的内存，
     准入时放得下，录制期间业务自己的内存涨上来，这份 JFR 仍可能把容器推到 OOM，而录制期间的
     复查只看文件体积与 `/tmp` 余量。`/tmp` 在内存里的部署不多见，不为它在窗口内轮询 cgroup。
   - 目标 `/tmp` 放得下本轮 JFR：按 `duration_sec × 256 KiB/s` 估算体积（至少 16 MiB，至多单个
     JFR 上限 256 MiB；实测最密的 JDK 8 分配录制约 150 KiB/s），`statfs` 的非 root 可用空间在写入
     估算体积后至少还剩 64 MiB。容器可写层的 ephemeral-storage 配额由 kubelet 统计，Beat 看不到，
     只能靠体积估算兜底。
   - 同一文件系统上的录制合计：宿主上的 JVM 都写宿主的 `/tmp`，同一容器的 JVM 共用容器的
     `/tmp`，各自只看当时的剩余空间会一起放行。Beat 进程内有一本按文件系统记的账，预检通过时
     记下估算体积，本轮 JFR 从目标 `/tmp` 删除后才释放；判断时先扣掉同一文件系统上其他在途录制
     的预留，同时运行的多个执行共用这本账。文件系统按 `statfs` 的 `f_fsid` 区分（overlayfs 透传
     上层文件系统的值，各容器的可写层按同一块盘合计），`f_fsid` 为 0 的按 `/tmp` 的设备号区分。
     已写入的部分同时体现在剩余空间与预留里，判断偏保守；轻量 CLI 是独立进程，不共用这本账。
2. **投放库文件**（复用已加载的 async-profiler 时跳过）到目标根目录下的
   `/tmp/bkmonitorbeat-asprof-<sha256 前 12 位>/`。目录 fd 从
   `/proc/<pid>/root` 起逐级打开，`tmp` 起每级都带 `O_NOFOLLOW`；目标 `/tmp` 必须属 root，可被
   他人写时必须带 sticky 位（K8s emptyDir 默认没有，按提示在 initContainer 里 `chmod 1777 /tmp`）。
   库目录与文件只认 root 属主、group/other 不可写，文件还要与内嵌库 sha256 一致才复用，否则
   在已校验的目录里用临时文件加 rename 重建；目录被其他属主占用时直接拒绝，不删除重建。
   库目录按内容寻址、跨执行复用，不清理：被采过的 JVM 仍映射着它。
3. **start / stop 都走 `asprof load <pid> <库路径> true <agent 选项>` 透传给内嵌的 jattach**，
   绕过 asprof 自己在可预测路径上的临时文件读写。两次用同一个库路径（内嵌库或已加载的那份）：
   - start：`start,event=ctimer,interval=10ms`（或 `event=alloc,alloc=524288`）`,jfr,file=<随机 JFR>,timeout=<duration_sec+30>`，开启资源保护时再加 `,memlimit=32m`，
     Beat 崩溃时会话通常也会自己停下（不是硬截止，见「已知边界」）。CPU 用 `ctimer`（每线程一个 CPU 时间定时器），不用 perf_events
     的 `cpu`：后者每个线程占 JVM 一个 fd，线程多、`ulimit -n` 小的业务 JVM 会被挤到 "Too many
     open files"，见「已知边界」；
   - stop：`stop,jfr,file=<同一 JFR>`，只给录制封口，不受取消影响（独立的 15 秒预算）；
   - 每条命令带随机名的 `log=/tmp/asprof-log.bkm-*`，返回后立即读取并删除。失败时日志、
     stderr 与 stdout 都进入错误详情：库加载失败（如目标 `/tmp` 为 noexec）时 agent 不会执行，
     详情只在 stdout 里。
   - "Profiler already started" 是其他任务、人工或复用的那份 agent 自己的会话，本轮不会生成
     自己的 JFR，因此绝不会被 stop。本轮 JFR 已经出现但 start 报错（如超时）时，会话属于本轮，
     照常 stop。
4. **取回**：用同一个目录 fd 以 `O_NOFOLLOW | O_NONBLOCK` 打开 JFR，必须是普通文件且属主是
   目标 JVM 的 `euid`。开启资源保护时单个 JFR 上限 256 MiB，超限该 JVM 失败、不截断。复制进运行目录前加锁做
   磁盘配额预检，超额时取消整次执行。无论成败，目标 `/tmp` 里的本轮 JFR 都会删除。取回结束
   当下记录该 JVM 是否存活，供下文归类。

### 转换子进程

JFR 在目标 JVM 用户可写的目录里，jfr-parser 又会按文件里的计数预分配内存，Go 的内存耗尽
无法 recover，所以转换放在同一二进制的隐藏子命令 `-active-profile-jfr2pprof` 里：参数经
stdin 传入，stdout 只有逐文件状态的摘要 JSON，解析器的任何故障都只会杀掉子进程。

- 子进程启动后先把自己的 `oom_score_adj` 调到 1000：它只是 Beat 的辅助进程，内存紧张时必须先于
  业务进程被 OOM killer 选中。父进程只在开启资源保护时调高子进程，关闭时子进程还会移出 Beat 的
  cgroup、直接面对宿主内存，所以由子进程自己设置，与开关无关。
- 子进程先把 `GOMAXPROCS` 压到 2，再按"当前已映射的虚拟内存 + 预算"设置 `RLIMIT_AS`，预算为
  16 × JFR 总大小、至少 512 MiB、至多 2 GiB。Go runtime 起步就保留了数百 MiB 虚拟地址空间，
  按小的固定值设上限会让它直接崩溃；子进程逐个文件读取、读完即释放，多 JVM 时按总大小放大会
  远超实际需要，所以封顶。关闭资源保护时不设 `RLIMIT_AS`。
- 解析前线性走一遍分帧：chunk 头部、metadata 偏移（合法文件恒为 68）必须指向 metadata 事件、
  事件 size 在 chunk 内严格前进、常量池 delta 链的每一跳都指向常量池事件且不成环，保证
  jfr-parser 的内部循环一定终止。只记下这两类事件的偏移，预检的额外内存与采样事件数无关。
  未封口（录制中的 1GB 占位头）与损坏分别报告。
- jfr-parser 每个 chunk 都会重置 ref 表，所以每个 chunk 独立建 parser。单个文件先在文件内
  暂存，整份解析成功才合入产物，失败的文件不留下任何样本。暂存的调用栈只记文件内帧名表的
  下标并按下标序列去重，合入时才建 Location：长时间录制的唯一栈上万、平均几十层，按完整帧名
  拼接去重键会让转换内存翻倍。
- `java_cpu` 只计 `jdk.ExecutionSample`（跳过 `STATE_SLEEPING`），`java_allocation` 合并 TLAB
  内、外两类事件，只输出出现过的那组列。帧名为 `Class.method`，样本按 `pid + comm + 栈`
  聚合，`comm` 取进程名而不是 JFR 里的线程名。
- 子进程失败时已取回的 JVM 记为 attach 失败；触达转换上限时整次执行失败，不输出部分产物。

### 产物与终态

| `collection_type` | `SampleType` | `PeriodType` / `Period` |
| --- | --- | --- |
| `java_cpu` | `cpu/nanoseconds` | `cpu/nanoseconds`，10ms |
| `java_allocation` | `alloc_in_new_tlab_{objects,bytes}`、`alloc_outside_tlab_{objects,bytes}` 中出现过的列 | `space/bytes`，512 KiB |

命名与 bk-collector 的 JFR 转换一致。逐 JVM 归类后按下表收敛，未采到的 JVM 逐个写进 `message`：

| 情况 | 终态 |
| --- | --- |
| 所有 JVM 都有产物 | `succeed` |
| 部分 JVM 有产物，其余中有 attach 失败 | `partial_succeed` + `java_attach_failed` |
| 部分 JVM 有产物，其余都是退出 | `partial_succeed` + `processes_exited` |
| 没有样本，其中有 attach 失败 | `failed` + `java_attach_failed` |
| 没有样本，attach 成功的 JVM 空闲，或进程在采样窗口内退出 | `failed` + `empty_profile` |
| 全部在采集开始前退出 | `failed` + `process_not_found` |

"未封口 / 损坏"按取回当下的存活快照区分：进程已退出算退出，仍存活算 attach 失败。取消、
资源保护熔断与总超时都直接丢弃已取回的 JFR，不解析、不上报半成品。

## Python 采集

Python 和 perf、Java 一样按 `process_selector` 定位目标（不支持本地调试用的 `system`），
`collector_config` 只有 `duration_sec`，采样频率固定 100Hz（与 py-spy、pyroscope-io 的默认值一致）。
Beat 内嵌 PyPI 发布的 py-spy 0.4.4 manylinux wheel（x86_64 / aarch64 各一份，按构建标签只编入当前
架构，单测校验 PyPI 公布的 sha256），wheel 里的 py-spy 静态链接，不依赖目标机器的 glibc 与 Python
工具。其他平台的构建不内嵌，Python 采集以 `python_attach_failed` 失败。py-spy 以 MIT 许可发布，
wheel 原样入库，其中自带 `LICENSE` 与 SBOM。支持 CPython 2.3–2.7、3.3–3.15，不支持 PyPy。

**前置条件是 Beat 以 root 运行**，与 Java 相同，检查放在进程解析之前。

### 与 Java 的区别

py-spy 从进程外用 `process_vm_readv` 读解释器内存，**固定非阻塞**（`--nonblocking`）：不 ptrace、
不发信号、不往目标写任何文件、不加载任何库，strace 实测对目标只有 `process_vm_readv`。默认的阻塞
模式每个样本都要暂停目标的全部线程（50 线程的目标吞吐下降约 26%），Beat 不使用；`--native`
（C 扩展的原生帧）只能在阻塞模式下用，也不提供。所以 Java 的 SIGQUIT 预检、`/tmp` 投放与配额、
复用已加载 agent 这些都不需要；与业务进程里的 pyroscope-io（内核同为 py-spy）、ddtrace 同时运行
互不影响。

### 目标解析

选择器解析出的进程先剔除确定不是 Python 的（shell 包装、grep 等），它们不算目标：

- 可执行文件名以 `python` 开头，或 maps 里映射了 `libpython` 的，直接算 Python。不能只看 libpython：
  Debian/Ubuntu 的 python3 静态链接 libpython。
- 其余进程用 `py-spy dump --nonblocking` 探测一次（约 7ms，5 秒超时），py-spy 明确报告找不到
  Python 解释器的才剔除；读不到或其他错误的仍算目标，由执行阶段归类。

探测与采集共用本次执行的预算（见「超时」），被取消或预算用尽时立即返回、不再拉起探测；全部探测另有
30 秒的总预算，用完后剩下的进程不再探测、直接算目标，不挤占采集的时间。一个 Python 进程都没有时以
`process_not_found` 失败，message 写明匹配到几个进程、都不是 Python。

选中时记下每个目标的进程身份（`/proc/<pid>/stat` 的 starttime），启动 py-spy 前复核：PID 在这期间
被回收、又分给了别的进程时，按采集开始前已退出处理，不会把新进程的栈归到原目标名下。py-spy 启动后
就绑定在这个进程上，目标退出它会自己停，不会转去采新进程。

### 采集口径

| `collection_type` | py-spy 参数 | 口径 | 产物 `SampleType` / `PeriodType` |
| --- | --- | --- | --- |
| `python_cpu` | `--gil` | 持有 GIL 的线程，即正在执行 Python 字节码的时间 | `cpu/nanoseconds`，10ms |
| `python_wall` | `--idle` | 全部线程，每个线程每个采样周期计一次 | `wall/nanoseconds`，10ms |

`python_cpu` 不用 py-spy 默认的"按 OS 线程状态判断空闲"：它拿 `PyThreadState.native_thread_id` 去
宿主 `/proc/<pid>/task` 里查线程状态，容器里（独立 PID namespace）线程号对不上、Python 3.11 以下
非阻塞模式拿不到线程号，两种情况都默认算活跃，实测会把 `time.sleep` / `Event.wait` 的线程算成 CPU。
`--gil` 只比较 Python 线程 id，宿主与容器、各版本结果一致，也只读一个线程，开销最低。代价是释放
GIL 的 C 扩展计算（numpy、hashlib、zlib 等）不计入，这部分看 `python_wall` 或 `native_cpu`。这与
pyroscope-io 默认的 `gil_only=True` 口径一致。

### 每个进程一条 py-spy

每个目标同时起一个 `py-spy record --pid <pid> --duration <D> --rate 100 --nonblocking --gil|--idle
--format raw --full-filenames`（采样窗口要对齐，不能像 asprof 那样排队），不设进程数上限。py-spy
以 nice 19 运行：宿主 CPU 有空闲时不受影响，紧张时让给业务进程。子进程治理与 perf 相同：独立进程组，
资源保护关闭时移出 Beat 的 cgroup，打开时留在 cgroup 内并把 `oom_score_adj` 调到 1000。

开销随要读的线程数增长（100Hz，RSS 约 10 MB）：`--gil` 只读持有 GIL 的线程，21 个线程的目标约
0.8% 核；`--idle` 每个线程每个周期都读，约每线程 0.7% 核，32 个 21 线程的进程合计约 6.8 核。开销
主要在 py-spy 进程上，但 `--idle` 每个周期跨进程读目标全部线程的内存，业务进程也要分担：压测中宿主
仍有空闲 CPU 时，`python_wall` 期间业务每个请求的 CPU 上升 7% ~ 9%，`python_cpu` 没有可观测影响。
资源保护打开时 py-spy 与 Beat 共用 CPU 配额，配额用满后 py-spy 落后、由下面的截止兜住，不会继续扩大
对业务的干扰。

### 落后截止与提醒

py-spy 的 `--duration` 按采样次数计：被限流或抢不到 CPU 时不跳过采样点，而是不再 sleep、连续
补采，把录制拖长（限流到 5% 核时 `-d 10` 实际录了 33 秒）。落后超过 1 秒时它在 stdout 打印
`<时长> behind in sampling`。Beat 的处理：

- 启动 py-spy 后 `duration_sec + 2 秒 + 4 × √(duration_sec / 100) 秒` 仍未结束（60 秒窗口约 65 秒、
  600 秒约 612 秒）就发 SIGINT 截止：py-spy 写出已采部分后退出，这一部分**照常转换上报**（与取消
  不同）；再过 5 秒不退出就 SIGKILL，该进程按 attach 失败归类。
- 第三项留给录制时长的随机波动。py-spy 的采样间隔服从均值 10 ms 的指数分布（避免与业务的周期性
  节奏混叠），`--duration` 又按采样次数计，所以没有落后时录制时长也围绕窗口波动，标准差约
  √(duration_sec / 100) 秒，实测 60 秒为 0.75 秒。只留固定 2 秒时，600 秒窗口实测 14 次没有落后的
  录制里有 3 次被截止，数据覆盖约 99.7% 却提示"落后"；留 4 个标准差后误截止的概率在万分之一以下。
- 截止时已完成的比例按"已运行时长 - 最后一次报告的落后时长"估算（实测估 36%、实际 35%）。
- 资源保护打开时采样前后各读一次 Beat 所在 resource_limit cgroup 的 `nr_periods` / `nr_throttled`，
  得到采样期间被限流的调度周期占比。不用 `throttled_usec`：它按 CPU 累加，多核上远大于墙钟时间。

终态不因落后改变，`succeed` / `partial_succeed` 的 `message` 里追加提醒：落后截止的进程与完成度、
落后后追上的进程、限流周期占比（达到 10% 才写）、调整建议（`python_wall` 另建议改用
`python_cpu`），读栈错误达到 5% 且不少于 10 次的进程，以及持锁时长明显超过实际 CPU 的进程（见下一节）。目标在窗口内
退出也写在这里。

### 核对持锁时长与真实 CPU

`--gil` 只看线程是否持有 GIL，不看它是否在 CPU 上。持锁线程在排队等 CPU（目标自己被限流、宿主繁忙），
或者持锁阻塞（`ctypes.PyDLL` 这类不释放 GIL 的调用、缺页、C 扩展内部的等待）时，照样计为 CPU 样本。
测试机上各采 10 秒的实测：

| 场景 | 持锁样本折合 | 实际 CPU |
| --- | --- | --- |
| 持锁计算 | 10s | 9.6s |
| C 调用持锁睡眠 | 10s | 0s |
| 目标被限制在 20% CPU | 10s | 2.2s |

所以 `python_cpu` 在 py-spy 启动前、退出后各读一次目标的 `/proc/<pid>/stat`（utime+stime，所有线程
合计，含已退出的线程）。只读这一个文件，不碰目标；启动前读到目标已退出或 PID 被复用时按采集开始前已
退出处理，不再启动 py-spy；其他读错、目标中途退出时跳过核对，采集结果照常上报。

- **持锁时长按标称的 10ms 折算样本**，与 pprof 里展示的时长一致，不受 py-spy 启动、写盘耗时的影响。
  py-spy 实测比标称频率快 4%～10%，折算会略偏多。
- **持锁时长比实际 CPU 多出 1 秒以上、且多出 20% 以上才提醒**，20% 覆盖上面的频率偏差。实际 CPU 还
  包括释放 GIL 的 C 代码、其他线程与内核态，读数区间也包含 py-spy 启动与写盘，比采样窗口长，正常只会
  更多，所以不会误报。
- **提醒只说明这些进程的 GIL 样本有一部分不是 CPU 时间**，按进程列出持锁样本折合时长与实际 CPU，
  不推断差额来自排队还是持锁阻塞，也不说明函数占比是否可信：排队时间（schedstat）只能按全部线程累计，
  分不出是不是持锁线程在排队。
- `python_wall` 本来就包含空闲线程，不核对。

### 结果与终态

py-spy 的 raw 输出每行是 `根帧;…;叶帧 <次数>`，帧为 `函数名 (文件:行号)`，Beat 逐行流式读取、按
`pid + comm + 栈` 聚合成一份 pprof，沿用 perf 的转换上限，每栈帧数按 Java 放宽到 4,096。次数取最后
一个空格之后；文件路径里的 `;` 会把一帧切开，函数名不含空格、括号与分号，切出的片段不成帧时与下一段
拼回去，拼到行尾仍不成帧的行丢弃并记本机日志。采到的线程当时没有 Python 帧时，py-spy 记一行只有
次数的空栈（` 1`），每个进程每次录制几乎都有，这一行画不出调用栈，直接跳过、不计样本也不告警。超过
4 MiB 的行按转换上限整次失败，不悄悄丢掉后报成功。

py-spy 在结束时一次性写出 raw，资源保护每秒一次的巡检可能错过，所以开启资源保护时在写盘之前就限住大小：每个
py-spy 启动后用 `RLIMIT_FSIZE` 设上限，取 256 MiB 与剩余磁盘配额中较小的一个。配额限制的是整次
执行的总量，不按目标数均分（均分会把开始前就退出的目标也算进去，让活跃目标在总量远没超时被卡住）；
几个 py-spy 同时写盘时总量可能短暂超出配额，由写出后的同步检查按实际用量收敛。超出上限时内核拒绝
写入并以 `SIGXFSZ` 结束 py-spy，写了一半的文件删掉：单个文件写到剩余配额说明整次必然超额，取消
整次执行、以 `disk_limit` 收敛；超出的是 256 MiB 单文件上限时只算该进程失败。

上限与 core 设置互相独立、都只往低调：调低不需要 `CAP_SYS_RESOURCE`，服务继承下来的硬上限更低时
沿用它。`RLIMIT_CORE` 调到 1（硬上限已经是 0 时保持 0），被 `SIGXFSZ` 结束时不转储 core（管道型
`core_pattern` 也跳过），设不上只记告警。文件大小上限装不上时停掉这个 py-spy，按 attach 失败上报
"资源保护要求的输出上限设置失败"，不报成磁盘超额。资源保护关着时不设上限，也不检查写出的体积。
写出之后仍同步检查一次磁盘配额，最终 pprof 写出后再复查一次（pprof 每个样本都带标签，可能比 raw
大好几倍），超额同样以 `disk_limit` 收敛、不上报产物。

| 情况 | 终态 |
| --- | --- |
| 所有进程都采集成功（空闲进程没有样本也算） | `succeed` |
| 部分进程有产物，其余中有 attach 失败 | `partial_succeed` + `python_attach_failed` |
| 部分进程有产物，其余都是退出 | `partial_succeed` + `processes_exited` |
| 没有样本，其中有 attach 失败 | `failed` + `python_attach_failed` |
| 没有样本，进程都在（`python_cpu` 下线程没有持有 GIL） | `failed` + `empty_profile`，提示改用 `python_wall` |
| 没有样本，进程在采样窗口内退出 | `failed` + `empty_profile` |
| 全部在采集开始前退出 | `failed` + `process_not_found` |

### 已知边界

- `python_cpu` 不含释放 GIL 的 C 扩展计算；免 GIL 构建（3.13t / 3.14t）未验证。
- 非阻塞模式下栈很深且变化很快时会读到不一致的栈（计为错误并丢弃），样本偏少。实测 8 线程、
  深度 1–300 层随机递归的目标 10 秒只采到约一半、读栈错误 508 次；热点比例基本可信。
- 不支持混合栈：C 扩展内部的耗时只体现在调用它的那行 Python 上。
- `kernel.yama.ptrace_scope=3` 时 `process_vm_readv` 一律被拒；Kata、gVisor 等安全容器的进程在宿主
  上不可见。
- `--full-filenames` 输出的是目标所在 mount namespace 里的路径（容器内路径），只作展示。
- py-spy 只对超过 1 秒的落后打印提示，1 秒以内的落后识别不到。

## 资源保护

`resource_guard_config` 的两个阈值单位均为 MB，**语义不同且相互独立**：

- `min_mem_level`：宿主可用内存低水位。启动前检查一次，运行期间每秒复查。Linux 取
  `MemAvailable` 与有限 cgroup v1/v2 可用量的较小值。cgroup 的可用量是上限减去用量、再加回文件页缓存
  （`inactive_file` 与 `active_file`）：碰到上限时内核会先回收它们，与 `MemAvailable` 的口径一致。只加回
  `inactive_file` 时，反复读过的文件会被当成已占用，内存充足也拒绝采集。
- `max_disk_usage`：**本次采集临时文件**的占用配额，统计的是本次运行目录的实际大小，
  不是宿主剩余空间。启动前必然为 0，因此只在运行期间复查。

开关关闭时整套保护关闭；单个阈值为 0 只关闭该项，不会连带关掉另一项。触发时通过运行
context 传给本次子进程组：perf / perf script 先 `SIGINT`，2 秒内未退出再 `SIGKILL`。
finished Event 使用独立的发送 context，因此熔断和取消之后终态仍有机会送达。

**开关打开时保证 Beat 自身不被 OOM，代价是采集以 `memory_limit` 失败。** 转换和 Go 解析都在
Beat 进程内完成，实测内存放大为最终 pprof 的 38~49 倍（perf）与未压缩大小的 12~19 倍
（Go），静态的转换上限挡不住，因此另加：

- 内存低水位不低于 Beat 的保留余量 `max(64MB, cgroup 内存上限的 20%)`，没有 cgroup 上限时取
  64MB；`min_mem_level` 更高时以它为准，配成 0 也不关闭这项保护。可用内存的口径不变。
- 启动时在低水位之上还要求 perf 128MB、Golang 32MB、Java 128MB、Python 32MB + 每个目标 16MB 的
  余量，不够直接拒绝。准入在准备内嵌工具之前：Java 解出 asprof 与库文件（约 0.7 MB）、Python
  释放 py-spy 都在准入之后。py-spy 约 8 MB，按内置的 sha256 流式核对缓存、需要时边解压边写盘，
  不在 Beat 进程里整份读出。Python 目标解析要用 py-spy 探测时，执行还没登记，第一次探测之前按
  同样的判据单独过一次准入，不够以 `memory_limit` 失败。Java
  的转换不在 Beat 进程内，由子进程自己的 `RLIMIT_AS` 与 `oom_score_adj=1000` 约束，开关关闭时
  只剩后者，见「Java 采集」。Python 每个目标的 16MB 按 `python_wall` 定；`python_cpu` 只记持有 GIL 的线程，
  按 4MB 要求：Python 3.6 / 3.11 / 3.12 上 10~40 个进程、最长 300 秒实测，扣掉转换后每个不到 4 MB。
- perf 转换在每秒复查之外，每新增 1024 个唯一样本同步复查一次，触发时与定时复查同样取消。
  Python 转换每读 1024 行 raw 同步复查一次。
- 编码写出 pprof 时的额外峰值与已构建的 profile 本身相当（perf 实测 5 万唯一样本约 93 MB、20 万约
  490 MB），而转换结束时只保证还剩 Beat 的保留余量，因此 perf 与 Python 写出之前都按估算在进程级
  账本里占住编码所需的内存（每个唯一样本 1.5 KB、每个帧引用 32 字节、每个 Location 与 Function
  144 字节、函数名与文件名两份，另加 1 MB，按 pprof 库写出时的累计分配拟合），放不下以
  `memory_limit` 失败、不写产物。
- 一次性写入运行目录的文件，每秒一次的复查可能错过，因此在写入前后同步检查磁盘配额：Java 取回
  JFR 之前、Python 的 py-spy 写 raw 时（`RLIMIT_FSIZE`，见「Python 采集」）与写出之后、Java 与
  Python 写出最终 pprof 之后（pprof 每个样本都带
  标签，可能比 raw 大好几倍）。超额与定时复查一样取消本次执行，以 `disk_limit` 收敛、不上报产物。
  perf 的 perf.data 在录制期间持续增长、转换时仍在运行目录里，由每秒复查覆盖。
- Golang 在 `ParseData` 之前按剩余内存限长解压，并在进程级账本里占住
  `20MB + 20 × 未压缩大小`，放不下就拒绝；并发执行按账本累计。
- 本次拉起的 perf、perf script 与符号化工具 `oom_score_adj` 设为 1000，与 Beat 同处一个
  内存上限时内核优先杀它们。
- 上报时执行已经从资源保护注销，产物要整份读回内存再编码成 JSON（base64 约 1.34 倍）发出。读回
  之前按产物大小的 4 倍（Golang 的产物已在内存里，3 倍）单独过一次内存准入，不够以 `memory_limit`
  失败、不读回也不上报；文件按大小一次读出，不走倍增扩容。各采集方式共用。

**开关关闭表示无条件采集**，可能因此把 Beat 或业务推到 OOM。以上都不生效，另外还包括：

- 「pprof 转换上限」里的数量上限，只截短过长的名字；
- Java 对目标内存、目标 `/tmp`（含 `/tmp` 在内存里）的预检与窗口内复查、`memlimit`、单个 JFR 的体积上限、
  转换子进程的内存上限；
- Go 响应体与 py-spy 输出的体积上限。

不随开关关闭的只有两类：会伤到目标进程的安全检查（Java 的 SIGQUIT、`DisableAttachMechanism`、已加载的库被
替换、`/tmp` 的属主与权限，以及 PID 复用），和各步骤的超时（整次执行为采集时长加 300 秒）。

开关关闭时，常驻 Beat 处在主配置 `resource_limit` 创建的 `collector-*`
cgroup 里时，本次采集拉起的 preflight 探测、perf record、perf script 和
`llvm-symbolizer` / `addr2line` 启动后会移到该 cgroup 的上一级，不再与 Beat 共用 CPU
和内存上限；Beat 进程以及在进程内完成的 profile 转换仍在上限内。cgroup v1/v2 都支持，
移不出时进程留在原 cgroup 继续执行并记告警。开关打开时子进程留在 cgroup 内。轻量 CLI
由 JOB 拉起，本来就不在 Beat 的 cgroup 里。

各采集方式共用同一套策略，不按 `collection_method` 分叉：

- `min_mem_level` 判的是**宿主**可用内存，与采集方式无关，宿主吃紧就该停止采集。Golang
  采集的 HTTP 请求是 context 绑定的，熔断能中断在途 fetch——而 go_cpu 的绝大部分时间正好
  花在这个 fetch 上，所以这项保护对它是真实有效的。
- `max_disk_usage` 量的是本次运行目录的占用。Golang 采集正常不写文件，所以这项配额**恒不
  触发**；留着它比特例关掉更简单，也避免以后真加了落盘却忘了开保护。

`ParseData` 不接 context、不可中途打断，所以 Golang 采集只能在解析之前按预算拒绝。

## 同 task 并发保护

锁域是单主机上的 `bk_tenant_id + bk_biz_id + task_id`，只对 `once_at/cron` 生效，立即
执行不参与。使用 `flock` 非阻塞文件锁而不是进程内布尔值，才能覆盖 reload、重启和多
Beat 进程重叠；持锁进程异常退出时由内核自动释放。抢锁失败不等待、不排队、不启动
采集器，直接上报 `status=failed` 与明确的忙碌原因。

调度器另有持久化标记，防止同一个计划 `scheduled_at` 在 reload/重启后重复派发；文件锁
只负责同一 task 不同轮次之间的互斥。

## 运行目录隔离

每次执行使用按执行键确定的独立运行目录 `<path.data>/active_profile/runs/<hash>`，采样文件、
转换临时文件和清理范围都限定其中，不同执行并行时互不覆盖。目录名只是本地路径，不进入业务
协议。每次执行开始前会清扫超过"执行预算 + 1 小时"的残留目录，回收上一个进程异常退出留下的
`perf.data`，以及给从未执行的 occurrence 写下的取消标记；因此提前写入、超过这个时长才轮到执行的
取消标记不会生效。

## 取消

立即执行与计划任务用同一套机制：取消命令按执行键在运行目录里写一个 `cancel.request`，
采集端每秒轮询，发现后取消本次执行的 context，由采集层回收自己拉起的 perf 子进程组，
最后上报 `status=cancelled` 的 finished。

**不使用信号。** 计划任务的采集只是常驻 Beat 里的一个 goroutine，向该进程发信号会影响
整个 Beat 和同进程的其他采集任务。取消命令只创建一个文件，因此不可能影响 Beat 本身；
watcher 的作用域就是这一轮执行，只做 `os.Stat`，随执行结束退出。代价是最多 1 秒延迟，
相对 15~600 秒的采样窗口可忽略。

取消标记按执行键隔离，因此只影响那一轮：cron 的下一轮照常触发，阻止未来触发是"停用任务"
这个独立动作。取消命令早于采集启动时标记已经落盘，采集启动会先检查一次并立即结束——属于
允许但不建议主动使用的行为。重复取消和目标已结束都是安全无操作。运行目录不可写时明确
报错，不会静默当成已取消。

`buildExecutionKey` 是执行键的唯一构造入口，采集端与取消端都经由它，两边不可能分叉。

## 运行目录

固定为 `<path.data>/active_profile`，由主配置的 `path.data` 推导：常驻 Beat 与 JOB 拉起的
轻量 CLI 必须得到同一个绝对路径，取消命令才能定位到采集进程。**它不是配置项**，平台不下发、
用户也不能覆盖；`path.data` 必须是绝对路径，否则 CLI 直接报错（相对路径会随两个进程各自的
工作目录解析成不同位置）。常驻 Beat 复用已加载的主配置，CLI 用 `cfgfile.Load` 自行读一次
——只做 YAML 解析，不创建 Beat 实例、不抢 PID 锁、不开本地存储；同一次读取里也拿到了上报
需要的 `output.bkpipe.endpoint`。

`keep_artifacts` 在两个入口语义一致：`false` 时转换成功后删 `perf.data`、执行结束删整个
运行目录；`true` 时保留 `perf.data` 与 `profile.pprof`。Golang 采集只有后者，且这是唯一能
拿到文件的方式——它的产物正常不落盘。Java 采集保留每个 JVM 的 `<pid>.jfr` 与
`profile.pprof`；关闭时转换子进程读完一个 JFR 就删除它，降低多 JVM 时的磁盘峰值。Python 采集
保留每个进程的 py-spy raw 输出 `py-spy-<pid>.txt` 与 `profile.pprof`。产物是未压缩 protobuf，
可直接用 pprof 工具打开。

asprof 释放在运行目录同级的 `<path.data>/active_profile/tools/async-profiler-4.6/`，不会被
残留清扫删掉，存在就直接用，缺失才从内嵌包释放。py-spy 释放在同级的
`tools/py-spy-0.4.4/py-spy`，每次执行前按内置的 sha256 流式核对，不一致（半截文件、被替换、符号
链接）就从 wheel 边解压边写临时文件、核对后 rename：它以 root 读取其他进程的内存。

## 超时

SaaS 不下发 `timeout/max_timeout`。Beat 按 `duration_sec + 300 秒` 推导 preflight、
record、perf script、pprof 转换和符号化的总执行截止时间。预算从目标解析开始算：Python 的目标
解析要拉起 py-spy 探测，与采集共用同一个截止时间。`go_heap` 的 `duration_sec`
为 0，总预算即那 300 秒，其中 HTTP 请求单独限 30 秒。

只有总预算耗尽才是 `timeout`。preflight 中每条 perf 命令单独限 10 秒，单条命令超时说明
perf 在本机启动过慢（典型是多个采集挤在 Beat 的 CPU 配额里），按 `failed` +
`perf_unavailable` 收敛，message 写明超时的步骤。Java 的每条 asprof 命令单独限 15 秒，超时
只让该 JVM 记为 attach 失败。

## perf 版本兼容

`perf script` 的字段集在 preflight 阶段探测，按顺序取第一个被本机 perf 接受的：

| 候选字段集 | perf 版本 | 第一列语义 |
| --- | --- | --- |
| `comm,pid,time,period,event,ip,sym,dso,dsoff` | ≥ 6.4 | raw ip，偏移来自 `dsoff` |
| `comm,pid,time,period,event,ip,sym,dso` | 3.x / 4.x+ | **非内核 DSO 本身就是文件偏移** |

`dsoff` 自 Linux 6.4 引入，低版本会在解析选项阶段直接拒绝。但引入 `dsoff` 的那组 patch
同时改变了 callchain 第一列的语义：6.4 之前对非内核帧打印的就是文件偏移。因此低版本
**不缺信息**，符号化质量与高版本一致，不是降级方案。

探测复用 preflight 已经录好的 probe perf.data，成本接近于零，并把"字段不被接受"这类失败
从采样窗口跑完之后提前到采样之前。两级都不被接受时在 preflight 阶段失败，错误信息里带上
perf 实际拒绝的字段。

同一份 probe perf.data 还用来探测 `--no-inline`：perf ≥ 4.18 默认在 `perf script` 里解析
内联，并把内联帧打印成同地址、不带 DSO 的 `(inlined)` 行，会与 Beat 自己的内联符号化（见
下文）重复。本机 perf 接受该选项时转换阶段带上它，内联帧只由 Beat 展开；更早的版本没有这个
选项，本身也不输出内联帧，被拒绝时不带即可。是否带上记在执行日志的 `script_no_inline` 里。

地址换算统一为"有文件偏移就优先用它"：偏移与加载基址无关，两种语义下都正确。只有拿不到
偏移时才退回第一列，此时它只对非 PIE（`ET_EXEC`）有意义——这类镜像链接地址固定、不参与
ASLR，运行时地址本身等于 ELF 虚拟地址；`ET_DYN` 缺少偏移则无法反推加载基址。

perf 的 sideband 线程（≥ 5.1）与主循环（≥ 5.9）有一个空转问题：被采集的线程或进程在 attach
之后退出、其余目标仍在运行时，已退出目标的 ring buffer fd 一直报 `POLLHUP`，`poll()` 每次都
立即返回，perf 最多占满两个核直到采样窗口结束。16 核 TencentOS 4（perf 6.6.119）实测：15 秒
窗口里一个线程第 5 秒退出，perf 用掉 22.9 秒 CPU，主循环被唤醒 244 万次。目标全部退出时 perf
自己结束录制，不会空转。上游修复是 perf-tools-next 的 `f94563fac269`，TencentOS 4 源里目前最新的
perf 6.6.119-53.12 还不包含。Beat 在 linux amd64 / arm64 上给 perf record 预加载内嵌的
poll 垫片（`executor/perf/pollfix`）：`poll()` 返回后把报了 `POLLHUP` / `POLLERR` 的条目置为 -1，
perf 自己的过滤照常进行，效果与上游修复相同，BPF 事件照常记录；perf 已带修复时垫片不起作用。
同一场景加垫片后 perf 用 0.25 秒 CPU、唤醒 2 次，两个线程都阻塞在 `poll()`。垫片只依赖 glibc
导出的 `__poll`，写进运行目录、录制结束即删除；排在 Beat 环境里已有的 `LD_PRELOAD` 之前，不覆盖
perf 原本继承的预加载。

垫片是对 perf 自身缺陷的补救，不能成为 perf 新的失败点：preflight 的事件探测（一次极短的
perf record）带着垫片跑，不通过就去掉垫片再探测一次，通过则本次录制不预加载垫片，与没有垫片时
完全一致，只是目标线程退出后 perf 仍会空转（执行日志 `poll_fix=false`）。这样 musl 等非 glibc
的 perf（没有 `__poll`，加载垫片时启动失败）和其他未知环境都退回原样的 perf；写入失败、perf
静态链接或带 file capabilities（动态加载器忽略 `LD_PRELOAD`）时垫片本来就不生效。sideband
线程不再空转后，perf 结束录制时要等它最多 1 秒的 `poll()` 超时才退出，带上游修复的 perf 也是如此。

## 符号化

`inline_symbolization: auto` 使用三级无损降级：优先 PATH 中的 `llvm-symbolizer
--inlines --output-style=JSON`，LLVM 不存在或协议失败时回退 `addr2line -i`，两者均不可用
时保留 `perf script` / ELF 普通符号。符号化是独立增强阶段，降级不会把整个执行改成失败。

单次任务最多增强 100,000 个唯一地址，LLVM 只启动一个进程，addr2line 最多同时覆盖 4 个
DSO，符号结果缓存估算上限 64 MiB，最多打开 128 个不超过 1 GiB 的 ELF 文件，每个地址最多
保留 64 层内联帧，所有进程共享 120 秒截止时间。外部工具只读本地 DSO，不连接 debuginfod；
运行环境采用固定最小白名单，不继承 Beat 的 Token、代理和动态加载器变量。自动发现会解析
符号链接，并拒绝非 root/Beat 账号所有或组/其他账号可写的命令及父目录。`off` 完全禁止
启动外部符号化工具。

perf 与外部工具都解不出名字的帧，由 Beat 按 ELF 符号表查。符号表的大小由业务决定，文件本身在容器里
还是不可信输入，所以 `executor/elffile` 不按文件写的数量与大小分配内存：头部逐条读取，函数索引每个
函数 8 字节，函数名查到时才从文件里读。开启资源保护时，建索引前先按 Beat 当时的余量在进程级账本里
占住这部分内存，占不住的文件里这些帧记为未知并记本机日志，采集照常完成。整张符号表读进
内存的做法约占符号表的 3.7 倍：219 MB、150 万符号的二进制实测让 Beat 涨到 803 MiB，现在是 45 MiB。

符号化统计只进本机日志，不进 Event。`unknown=<帧数>/<总帧数>` 统计的是**帧出现次数**，
同一地址在多个样本里重复出现会重复计入，不等于样本占比；没有函数名的 location 在渲染侧
通常被丢弃而不是显示成 `[unknown]`，因此这个计数偏高不代表火焰图一定难看。定位要看紧随
其后的 `unknown_dso_top=[<dso>=<次数> ...]`（按次数降序，Top 20）：缺 symtab 的业务二进制、
JIT 匿名映射和容器内路径在那里能直接区分。

`symbolization=degraded` 只表示 `failures/skipped/unresolved` 中有非零项或有错误信息，
不代表符号名缺失——这些帧都会回落到 `perf script` 自己解出的符号，属于无损降级。

## pprof 转换上限

转换器不限制原始样本总数，重复调用栈只增加权重。为防止唯一聚合对象在两次资源检查之间
撑大 Beat，内部紧急边界为：每栈 1,024 帧、Mapping/DSO 8,192、
Location 1,000,000、Function 1,000,000、唯一 Sample 500,000、唯一 Sample 保留的 Location
引用合计 8,000,000。所有边界均在插入前检查，触发后停止 `perf script`，不写部分 pprof。
这些是节点保命上限，任务不能调大，关闭资源保护时不设，作用于合并后的整个主机产物。Java 沿用同一组上限，只有
每栈帧数放宽到 4,096：async-profiler 默认最多 2,048 层 Java 帧，另有一百多层 native 帧。

函数名、文件名超过 4,096 字节时截短并以 `...[truncated]` 结尾，不影响采集：模板展开很深的 C++ 函数名能到
8 KB 以上（libLLVM 里就有几十个），业务只要跑到一个，不值得为它让整次采集失败。

## 已知边界

- 空闲的多线程进程在低频率下会采不到样本。`cpu-clock` 的定时器只在线程占用 CPU 时走，
  且 `perf record -p` 按线程和 CPU 分别计时，目标必须有某个线程在某个 CPU 上累计跑满一个
  采样周期（99Hz 为 10.1ms）才产生样本。实测一个 22 线程、16 核、30 秒内合计只用 23.8ms
  CPU 的进程，99Hz 为 0 样本，999Hz 正常。这是 perf 的预期行为，不调整默认频率，失败
  信息里给出调参方向。
- 目标恰好在 perf 打开事件的几毫秒里退出时，perf 会忽略它继续录制（stderr 里有 `Ignored open failure`）。5.4 这时会漏掉
  一部分目标的样本，极少数情况下整次没有样本、以 `empty_profile` 失败；6.6 没有这个问题。只在目标退出非常频繁时才碰得到
  （实测每秒退出 3 个时 6 次里 1 次），不为它中止并重录。
- 内核模块（`.ko`）的帧在 legacy 模式下会被当作用户态偏移处理。perf 把内核模块视为
  内核 DSO 并打印 raw ip，但按 DSO 名无法与普通文件区分。用户态 CPU profile 中内核
  模块占比极低，且其符号通常已由 perf 自己的 `sym` 字段解出，属于已知的次要偏差。
- `Location.Address` 的语义随 perf 版本不同（legacy 是文件偏移，dsoff 模式是 raw ip）。
  实际无害：pprof 的 Mapping 没有设 Start/Limit/Offset/BuildID，下游无法据此重新符号化。
- 目标进程在容器内（与 Beat 不在同一个 mount namespace）时，perf 输出的 DSO 是容器内路径，
  宿主上的同名文件未必是同一个文件。内联符号化与 ELF 兜底解析因此改为打开
  `/proc/<pid>/map_files` 下该进程实际映射的文件，同一 namespace 内的同一路径只打开一次；
  与 Beat 同一 namespace 的进程仍按 perf 输出的路径打开。目标的 namespace 在录制之前记下。
  容器进程在转换时已经退出的，perf 只能按宿主上的同名路径解析，实测会给出宿主库的函数名，
  因此这些帧既不用 Beat 符号化、也不采信 perf 的符号，记为未知；同一 namespace 里还有存活
  进程映射着同一文件时，借用它的文件符号化。容器进程存活但 Beat 没有 `CAP_SYS_ADMIN` 时，
  只保留 perf 自己解析的符号，没有内联展开。录制期间新建、转换时已经退出的子进程读不到
  namespace，无从判断在宿主还是容器里，与改动之前一样沿用 perf 输出的路径和符号：宿主子进程
  的符号不受影响，容器子进程可能拿到宿主同名库的函数名。
- 不同 mount namespace 不等于看到不同的文件。systemd 的 `PrivateTmp`、`ProtectSystem` 等只替换
  少数挂载点，CentOS/RHEL 上的 httpd、php-fpm、mariadb 等服务都在独立的 mount namespace 里，
  但库与 Beat 看到的是同一个文件。录制之前读目标的 maps，逐个用设备号与 inode 核对它可执行映射
  的文件与 Beat 视角下同一路径的文件：一致的路径与 Beat 同一 namespace 的进程完全一样处理（按
  perf 输出的路径打开、采信 perf 的符号，进程在窗口内退出也一样）；可执行映射全部一致的 namespace，
  录制期间才加载的库也按同样方式处理。标为 `(deleted)` 的文件、核对不一致或读不到 maps 的
  namespace 仍按上一条处理。overlayfs 上 maps 记的是底层文件的设备号，与 stat 不同，核对不会
  一致，只会更保守。3.8 以下内核没有 `/proc/<pid>/ns/mnt`，整套逻辑不启用，沿用 perf 输出的路径。
- maps 逐行流式读取，Beat 的内存只与单行长度有关，不随映射表大小增长。录制前的核对与转换期间
  留存的映射文件都只取可执行映射（perf 只为它们记录 mmap，mmap 了大量索引文件的 Elasticsearch
  一类进程也只有几百条），两者共用 16 MiB 的字节预算，按路径与值的实际长度加每条固定开销、跨
  所有进程合计。一次读取中途超出预算时整次作废、退回已计的字节：录制前核对因此失败的 namespace
  视为未核对一致，按容器进程的规则处理；转换期间超出预算的进程不打开任何文件，只用 perf 自己
  解析的符号。
- 外部符号化工具解析畸形或恶意 ELF/DWARF 时，其自身瞬时内存无法由 Beat 的 Go 缓存上限
  约束。正式开启默认 `auto` 前需用目标发行版工具做畸形文件和大 DWARF 压测。
- 未增加 Beat 自身 RSS/堆的硬上限。perf 与 Go 的转换在 Beat 进程内完成，内存随唯一样本数
  增长：16 核上对 16 个满载 nginx worker 采 600 秒（52.8 万样本、25.2 万唯一样本），Beat 进程
  峰值约 434 MiB，默认 30 秒约 67 MiB；对约 9 核的 etcd 采 600 秒 `go_cpu` 约 153 MiB。开关
  关闭时，进程内转换过大仍可能让 Beat 被所在 cgroup OOM。
- 复用 JVM 里已加载的 async-profiler 时，能力取决于对方的版本：CPU 按 `ctimer` 录制，对方版本
  不认识 `ctimer` 时 start 失败，该 JVM 以 attach 失败跳过（改用 `ctimer` 之前实测 3.0 的 `cpu`
  与分配在宿主上都可用，`ctimer` 未在 3.0 上复测）。对方正在录制（如持续 Profiling agent）时返回
  "Profiler already started"，同样跳过。已加载的库文件被删除或替换时要重启 JVM 才能再采。
- Java CPU 用 `ctimer` 而不是 `cpu`（perf_events），没有内核栈帧。两者都按线程实际消耗的 CPU
  采样：CentOS 7.8（内核 3.10、Kona 8u442、234 个线程）上对同一负载各采 20 秒，样本合计都是
  19.99 秒（实际 CPU 20.25 / 20.03 秒），热点占比 88.2%/7.8% 与 88.2%/8.2%，业务吞吐都看不出
  下降；但 `cpu` 每个线程占 JVM 一个 fd（多出 217 个），`ctimer` 只多 2 个。容器里 Docker 的
  seccomp 拦掉 perf_events，`cpu` 本来也会退到 `ctimer`。
- 目标 `/tmp` 只读、noexec、不属 root，或可被他人写但没有 sticky 位时，该 JVM 以 attach 失败跳过，
  `message` 给出具体原因。开启资源保护时，`/tmp` 在内存里（tmpfs、ramfs）或放不下本轮 JFR（含同一文件系统上
  其他在途录制的预留）的 JVM 同样跳过。部分发行版（如 Fedora、Debian 13）默认把 `/tmp` 挂成 tmpfs，
  `emptyDir`（`medium: Memory`）挂到 `/tmp` 的 Pod 也一样，这些 JVM 要关闭资源保护才能采；只看 `/tmp`
  本身的文件系统类型，overlayfs 的可写层落在 tmpfs 上（极少见）时识别不出。体积按估算预留，
  录制期间超过估算或 `/tmp` 余量见底时提前停下并删除，同样以 attach 失败上报；stop 时写入的
  常量池（调用栈、方法名）由预检留出的余量承担。
- async-profiler 占用的内存在 JVM 里不归还，常驻约 36 MiB 加上本地库的符号。预检按当时的余量判断，
  业务自己的内存在采集期间或之后继续上涨、最终离上限只差几十 MiB 时，这部分仍会占掉最后的余量；录制期间
  余量低于 32 MiB 会提前停下，但已经占用的收不回来。
- 录制期间 JVM 才加载的本地库，async-profiler 在加载的同时就读入它的符号：预检算不到，2 秒一次的复查也
  来不及。窗口内恰好首次加载符号特别多的库时仍可能 OOM（实测 150 万符号的库，余量 300 MiB 时被杀，
  600 MiB 时正常）。debuginfod 客户端缓存目录里的 debuginfo 也不计入估算。
- 轻量 CLI 是独立进程，没有上次录制时的符号记录，Beat 重启后也没有。这时再采已有 async-profiler 的 JVM，会按全部
  本地库的符号要求内存：一般的 JVM 只多要 10 MiB 左右，加载了超大本地库（符号估算超过约 50 MiB）、余量又不宽裕的
  可能被跳过，关闭资源保护可以采。
- 开启资源保护时的 `memlimit` 32 MiB 放得下约 2.4 万种 60 层的调用栈。更长的窗口、更多的核或更深的栈会放不下：已经记录
  的调用栈照常计数，新的都归到一个 `storage_overflow` 帧，占比达到 5% 时在 `message` 里提醒缩短时长。
  复用的旧版本 async-profiler 不认识 `memlimit`（只打一条告警），由录制期间的内存复查兜底。
- 提前 stop 与其他命令共用 8 个执行名额排队；stop 失败时只记 Warn 日志，会话可能继续录制（见下文
  `timeout` 一条），期间已删除的文件仍被 JVM 里的 profiler 持有、空间不释放。这要求超出估算与
  stop 失败同时发生，不再额外处理。
- 不捕获 SIGQUIT 的 JVM（如 `-Xrs`）一律跳过，即使已经有 attach socket，避免 attach 把它杀掉；
  选择器之后 PID 被复用成非 JVM 进程的，按采集开始前已退出处理，不发任何命令。4.1 以下内核的
  `/proc/<pid>/status` 没有 `NStgid`，Beat 不因此跳过：跨 PID namespace 时由 jattach 回退查找
  容器内 PID（遍历 `/proc/<pid>/root/proc/*/sched`，找指回宿主 PID 的那一项），能否采集取决于
  这个回退是否成功。回退失败时 attach 超时、该 JVM 以 attach 失败上报，JVM 收到的 SIGQUIT 会在
  它的标准输出里打一份线程转储，进程不受影响（不捕获 SIGQUIT 的已在上面跳过）。
- 转换内存与单个 JFR 上限按实测定（TencentOS 4、Kona 8/11/17/21、Spring PetClinic 满载
  压测）。CPU 录制随核数增长很慢：4 核上 600 秒 12.8 MB，16 核上单个 JVM 用满 13 核 600 秒
  28.7 MiB，转换子进程匿名内存峰值约 227 MiB，约为文件的 8 到 9 倍；4 个 JVM 合并转换 85 MiB
  时约 351 MiB，约为总大小的 4 倍。分配录制在 JDK 8 上事件最密，7 核 600 秒到 89.4 MiB，
  转换约 150 MiB。预算按 16 倍、至少 512 MiB、至多 2 GiB 计算，并作为子进程的 Go 内存上限，
  实测能转成功的最小预算约为 CPU 录制的 4 倍，单个文件到 256 MiB 上限时仍在封顶之内。多个
  JVM 合并时最小预算约为总大小的 3 倍，按此推算合计超过约 600 MiB 会撞上封顶，子进程以内存
  不足退出，这一轮取回的 JVM 都记为失败。
- start 命令超时（如目标 JVM 正处于超过 15 秒的长 Safepoint）时，jattach 可能已经把命令交给
  了 JVM。Beat 杀掉 asprof、结束这条流水线之后，JVM 仍会执行这条命令：会话通常录到
  `duration_sec + 30` 秒自停（见下一条），随机名的 JFR 与日志留在目标 `/tmp`，在此之前该 JVM
  的下一轮会因 "Profiler already started" 失败。Beat 不补发 stop：本轮文件没出现时无法确认会话
  属于本轮，补发可能停掉其他任务或人工的会话。
- start 里的 `timeout` 不是硬截止。async-profiler 4.6 开始录制之后才用 JVMTI `RunAgentThread`
  起一个 JVM 线程计时，线程没能启动（如 JVM 已经建不出线程）时只打印异常，start 照样返回成功，
  会话会一直录到被 stop 或 JVM 退出。Beat 的正常路径总会发 stop，只有 stop 失败、start 超时或
  Beat 崩溃时才依赖它；这几种情况同时遇上计时线程启动失败时，目标 `/tmp` 里的 JFR 会继续增长，
  Beat 不再跟踪。

## 上报链路

Event 与 pprof 产物都经由**本机 GSE Agent** 上报，路由只靠平台注入的
`event_data_id` / `profile_data_id`。SaaS 不下发上报地址，也没有 Token。

两个入口的传输载体不同，载荷形态相同：

| 入口 | 载体 | 失败可见性 |
| --- | --- | --- |
| 常驻 Beat | Beat 自己的事件通道，由 `gse output` 发送 | 投递成功只表示已入队，实际发送结果看 Beat 的 gse 指标与日志 |
| 轻量 CLI | 自建单连接 GSE 客户端直写 Agent socket | 写失败会直接收敛成主机终态与 CLI 退出码 |

CLI 的 Agent 地址取主配置的 `output.bkpipe.endpoint`——不猜 libgse 的内置默认路径，
Agent 安装目录随部署方式变化。连不上 Agent 时 CLI 在采集之前就失败，不浪费一次采样。

Event 载荷是 `{dataid, data:[{event_name, event:{content}, target, dimension, timestamp}]}`，
pprof 载荷是 `{dataid, data:[{data, app, biz_id, type, service_name}]}`。`app / service_name`
与两个 DataID 同源，由平台注入，用户不填，也不进入 Event `config`。

**`type` 取产物 pprof 的 `PeriodType.Type`**：perf、`go_cpu`、`java_cpu` 与 `python_cpu` 是 `cpu`，
`go_heap` 与 `java_allocation` 是 `space`，`python_wall` 是 `wall`。它不是可选的展示字段——Profiling 结果表的清洗规则逐条读 `app / biz_id / type /
service_name` 四个键并各自落一列，缺 `type` 会让整条记录清洗不出来，表现为数据到了 Kafka
却始终不落库。采集端拿不到 `PeriodType` 时直接报错，不发一条注定入不了库的产物。

`type` 与 Event 的 `collection_type` 是两件事：前者是 pprof 自报的采样量纲，后者是下发的
采集类型，SaaS 选择 sample type 仍然读 Event。

**产物是未压缩的 protobuf**，采集端不做 gzip（`WriteUncompressed`），落盘与上报两处形态
一致。`data` 字段按 JSON 编码为 base64 字符串，与持续 Profiling 链路交给 GSE 的形态相同。
产物文件名是 `profile.pprof`，`keep_artifacts` 留下的那份可以直接用 pprof 工具打开，
不要去 `gunzip`。

单条 GSE 消息的体积上限由本机 Agent 决定，采集端不额外裁剪产物：超限只能表现为 Agent
侧拒绝，不会为了发得出去而丢样本。

终态运营指标 `bkm_active_profiling_execution` 走 Beat 内置 `gather_up_beat` 数据链路，
维度为 `bk_biz_id`、`bk_host_id`、`ip`、`status`、`task_id`。只有常驻
Beat 上报：轻量 CLI 是一次性进程，不上报指标，只记日志——这是既定边界，不是待补齐项。
