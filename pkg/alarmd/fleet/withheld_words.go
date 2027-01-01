// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"fmt"
	"strings"
)

// What a withheld reason means and what to do about it, decided here per
// reason and read by the page per group.
//
// The line for strategies this deployment cannot run used to carry one
// sentence for every reason under it -- "snapshot retention or completion
// offset too small, a deployment parameter" -- chosen by the line and not
// by the reason. On a deployment whose five strategies were withheld for a
// target model this build could not resolve, the page told the operator to
// change a deployment parameter; no parameter would have helped, and the
// facts under the sentence said so in a word the page had no words for. A
// reason word is decided where it is produced; the sentence that goes with
// it is decided here, once, and a reason this table does not know is said
// to be unknown rather than folded into whichever cause the line assumed.

// WithheldKind is who can act on a withheld reason. Closed: the page's
// wording table is held to this list.
type WithheldKind string

const (
	// WithheldDeploymentParameter: the strategy asks more than this
	// deployment is configured to keep or reserve; a deployment parameter,
	// raised to the value the strategy needs, admits it on the next round.
	WithheldDeploymentParameter WithheldKind = "DEPLOYMENT_PARAMETER"
	// WithheldBuildCapability: this build does not evaluate what the
	// strategy is written with; no parameter changes that, a build does.
	WithheldBuildCapability WithheldKind = "BUILD_CAPABILITY"
	// WithheldWriterAhead: the source wrote a document shape this build does
	// not read yet -- the writer went first.
	WithheldWriterAhead WithheldKind = "WRITER_AHEAD"
	// WithheldStrategyDefinition: the strategy as written exceeds a compile
	// guardrail of this deployment -- levels per Plan, algorithms per level,
	// Plan bytes, trigger compute. The guardrail is a value in the
	// deployment's limits and has a default, but it is a guardrail against a
	// runaway definition and not a working ceiling: the next step is to
	// shrink the strategy, and raising the limit is the strategy owner's
	// case to make, not the first move.
	WithheldStrategyDefinition WithheldKind = "STRATEGY_DEFINITION"
	// WithheldUnknownReason: a reason word this table does not know. The
	// page says so; it does not guess a cause.
	WithheldUnknownReason WithheldKind = "UNKNOWN_REASON"
)

// WithheldKinds is the closed list.
var WithheldKinds = []WithheldKind{WithheldDeploymentParameter, WithheldBuildCapability, WithheldWriterAhead, WithheldStrategyDefinition, WithheldUnknownReason}

// WithheldReasonWords is one reason's meaning: who acts, what happened, and
// the next step, in the words the page shows.
type WithheldReasonWords struct {
	Kind WithheldKind `json:"kind"`
	What string       `json:"what"`
	Next string       `json:"next"`
	// Action is set on the reasons under CONFIG_NOTED, whose line
	// holds strategies that are detecting: whether the reason asks the
	// strategy to change what it wrote, or asks nothing. The line takes the
	// most demanding of its reasons, so a line of ignored priorities alone
	// does not ask anybody to act.
	Action ActionWord `json:"action,omitempty"`
}

// withheldReasonWords is the table, over the reasons the control plane
// attaches to the UNSUPPORTED_PHASE2_CAPABILITY disposition. A reason
// produced and not listed here reaches the page as unknown, which a test
// against the control plane's literals keeps from lasting a release.
var withheldReasonWords = map[string]WithheldReasonWords{
	// The one reason under CONFIG_NOTED: not withheld at all. The
	// words say what was read instead of what was written, and that the
	// strategy detects more than it asked for until the range is fixed.
	// Under CONFIG_NOTED: the level runs, comparing values and thresholds
	// raw because the unit or the prefix it was written with cannot be read.
	"DATA_UNIT_UNKNOWN_COMPARED_RAW": {Kind: WithheldStrategyDefinition,
		What:   "这一级别的数据单位不在 alarmd 的单位表里，无法换算，按原始数值比较：值和阈值都按写的数字比，阈值前缀不起作用。策略在检测，不是被扣住",
		Next:   "策略负责人把指标或表达式的单位改成平台支持的单位；改好后下一轮刷新按单位换算，这一行消失",
		Action: ActionStrategyEdit},
	"UNIT_PREFIX_OUTSIDE_STEPS_READ_AS_SMALLEST": {Kind: WithheldStrategyDefinition,
		What:   "这一级别的阈值单位不在数据单位的阶梯里（例如数据是时间、阈值选了字节），按没选单位处理：阈值按数据单位的最小阶读，例如数据是 ms 时阈值按 ns，与平台原有检测的结果一致。策略在检测，不是被扣住",
		Next:   "策略负责人把阈值单位改成和数据单位同一类的单位；改好后下一轮刷新按单位换算，这一行消失",
		Action: ActionStrategyEdit},
	"UNIT_PREFIX_IGNORED_NO_UNIT": {Kind: WithheldStrategyDefinition,
		What:   "这一级别的阈值带了单位，但数据没有单位（多指标计算的结果、表达式声明了无单位，或指标本身没有单位），阈值单位不起作用，按原始数值比较。策略在检测，不是被扣住",
		Next:   "阈值按原始数值写即可；要按单位比较时，给表达式声明结果单位。改好后下一轮刷新这一行消失",
		Action: ActionStrategyEdit},
	"EFFECTIVE_TIME_RANGE_INVALID": {Kind: WithheldStrategyDefinition,
		What:   "生效时间段的开始或结束时间格式不合法，已按平台自己的读法读：开始坏读作 00:00、结束坏读作 23:59——策略在检测，但检测的时段比配置写的宽，不是被扣住",
		Next:   "策略负责人把该时间段改成 HH:MM；改好后下一轮刷新按写的时段检测，这一行消失",
		Action: ActionStrategyEdit},
	// The second reason under CONFIG_NOTED, also not withheld: the
	// strategy runs, without the arbitration the platform applies between
	// the strategies of one priority group.
	"PRIORITY_IGNORED": {Kind: WithheldStrategyDefinition,
		What:   "策略配了优先级分组。优先级是平台告警链路在同组策略之间做的抑制：同一目标上只留优先级最高的那条。这里按独立策略检测，不做这层抑制，所以同组的低优先级策略也会在同一目标上告警——策略在检测，不是被扣住",
		Next:   "不需要处理。平台那边可能仍会按优先级关掉低优先级的告警，那是平台的规则，不是这里的错关",
		Action: ActionNone},
	// Under CONFIG_NOTED as well: the level runs, on another level's
	// trigger, the way the platform runs it.
	"LEVEL_TRIGGER_BORROWED": {Kind: WithheldStrategyDefinition,
		What:   "这一级别的算法没有配同级别的触发条件，已按平台的读法借用策略里第一条触发条件（次数、窗口、生效时间）来检测，恢复按平台默认的 5 个周期——策略在检测，不是被扣住",
		Next:   "策略负责人把触发条件配到算法所在的级别上；改好后下一轮刷新按写的条件检测，这一行消失",
		Action: ActionStrategyEdit},
	// Under CONFIG_NOTED too: the strategy runs, on the period Python
	// gives a query config that carries none.
	"AGG_INTERVAL_DEFAULTED": {Kind: WithheldStrategyDefinition,
		What:   "策略的查询配置没有写聚合周期，或写的是 0，已按平台的读法按 60 秒作为检测周期——策略在检测，不是被扣住",
		Next:   "策略负责人在查询配置里写上聚合周期；改好后下一轮刷新按写的周期检测，这一行消失",
		Action: ActionStrategyEdit},
	// Under CONFIG_NOTED too: the strategy runs, aggregating by the sum the
	// platform's metric source puts in place of the method written, one
	// word for each of its fallbacks.
	"AGG_METHOD_VARIABLE_DEFAULTED": {Kind: WithheldStrategyDefinition,
		What:   "策略查询配置的聚合方法是没有填值的变量（含 $），已按平台指标数据源的读法按 SUM 聚合（带 _without_time 后缀的按 SUM(PromQL)）——策略在检测，不是被扣住",
		Next:   "策略负责人把聚合方法改成具体的方法；改好后下一轮刷新按写的方法检测，这一行消失",
		Action: ActionStrategyEdit},
	"AGG_METHOD_UNDEFINED_DEFAULTED": {Kind: WithheldStrategyDefinition,
		What:   "策略查询配置的聚合方法以 undefined 开头（没有取到值的变量），已按平台指标数据源的读法按 SUM 聚合（带 _without_time 后缀的按 SUM(PromQL)）——策略在检测，不是被扣住",
		Next:   "策略负责人把聚合方法改成具体的方法；改好后下一轮刷新按写的方法检测，这一行消失",
		Action: ActionStrategyEdit},
	"AGG_METHOD_WITHOUT_TIME_DEFAULTED": {Kind: WithheldStrategyDefinition,
		What:   "策略查询配置的聚合方法带 _without_time 后缀，但不是平台登记的五种（sum、avg、count、min、max），已按平台指标数据源的读法按 SUM 聚合——策略在检测，不是被扣住",
		Next:   "策略负责人把聚合方法改成平台支持的方法；改好后下一轮刷新按写的方法检测，这一行消失",
		Action: ActionStrategyEdit},
	// Under CONFIG_NOTED too: the level recovers, on the window the platform
	// reads when it cannot read the one written.
	"RECOVERY_CONFIG_DEFAULTED": {Kind: WithheldStrategyDefinition,
		What:   "这一级别的恢复配置平台读不出窗口数（没写、为空、不是数字，或同一策略另一级别的恢复配置读不出——平台那时整条策略都用默认），已按平台的读法用默认 5 个周期恢复——策略在检测，不是被扣住",
		Next:   "策略负责人给每个级别写上恢复周期数；改好后下一轮刷新按写的周期恢复，这一行消失",
		Action: ActionStrategyEdit},
	// Under CONFIG_NOTED too, and not a reading at all: the no-data
	// configuration runs as written and can never alert, because the
	// tracking horizon stops each absence before the trigger has its count.
	// The detail carries the numbers the owner chooses between.
	"NO_DATA_TRIGGER_BEYOND_HORIZON": {Kind: WithheldStrategyDefinition,
		What:   "无数据告警要连续缺席的时长达到或超过追踪期限：第 N 个连续缺席点出现在首次缺席后（连续周期数−1）×周期 秒，而追踪在缺席满追踪期限的那一轮停止且不出裁决，所以这条无数据永远发不出告警（详情里写明连续周期数、周期、最早可告警时刻、追踪期限及其来源）——策略在检测，阈值检测和无数据的追踪、停止、恢复都照常，不是被扣住",
		Next:   "策略负责人把连续周期数调小，或调大追踪期限（来源是 STRATEGY 时改策略的无数据配置，是 PLATFORM 时改平台配置）；改好后下一轮刷新这一行消失",
		Action: ActionStrategyEdit},
	// Under CONFIG_NOTED too: the level recovers as the platform reads what
	// was written, and the ending it was written with is said.
	"RECOVERY_STATUS_SETTER_DEFAULTED": {Kind: WithheldStrategyDefinition,
		What:   "这一级别恢复配置的 status_setter 不是 recovery、close、recovery-nodata、close-nodata 之一，已按平台的读法读：\"-\" 前是 close 就按关闭结束，否则按恢复结束（详情里写明原值与读法）——策略在检测，不是被扣住",
		Next:   "策略负责人把 status_setter 改成四个取值之一；改好后下一轮刷新这一行消失",
		Action: ActionStrategyEdit},
	// Under CONFIG_NOTED too: the level runs as written, with automatic
	// recovery off as its owner chose. Nobody is asked to act; an owner who
	// did not mean it reads Next.
	"RECOVERY_DISABLED_BY_CONFIG": {Kind: WithheldStrategyDefinition,
		What:   "这一级别的恢复配置关闭了自动恢复（disable_recovery），alarmd 按写的执行：告警不按恢复周期恢复，也不因无数据结束；这一项的无数据告警在数据重新上报后也不自动恢复。告警只在人工关闭，或策略删除或停用、监控目标移除、能力不支持、生效时间外这些关闭时结束——策略在检测，不是被扣住",
		Next:   "这是策略负责人有意关闭的就不需要处理；要自动恢复时在策略的检测配置里打开自动恢复，下一轮刷新按恢复周期恢复，这一行消失",
		Action: ActionNone},
	// Under CONFIG_NOTED too: the Plan runs with the bound its owner raised,
	// and the words state the one-off cost that was chosen with it. Nobody is
	// asked to act: the cost was the owner's choice, and an owner who did not
	// mean it reads Next.
	"NO_DATA_GROUP_BOUND_ABOVE_DEFAULT": {Kind: WithheldStrategyDefinition,
		What:   "策略的无数据配置把分组上限设在默认值之上。这条策略的无数据记忆在每个状态代次的首次写入是整份写，会让 Redis 阻塞一次：测得 10 万组约 120–180 ms、20 万组约 610 ms、100 万组约 2.9 s（详情里写明设的上限、默认值与这组测量值）；之后每轮只写变化的分组，不受影响——策略在检测，不是被扣住",
		Next:   "这是策略负责人有意设的就不需要处理；不需要这么多分组时把 max_groups 调到默认值以下或删掉，下一轮刷新这一行消失",
		Action: ActionNone},
	// Under CONFIG_NOTED too: the strategy runs, and the one number of it
	// that sizes a window alarmd does not read is said.
	"ACCESS_LOOKBACK_IGNORED": {Kind: WithheldStrategyDefinition,
		What:   "策略配了 Access 回看周期数（access_lookback_periods，详情里写明配的值），alarmd 不用这一项：它不是每轮都往回多读几个周期，而是到点读一次，没读到、读得不全的那几轮之后再补读——策略在检测，不是被扣住",
		Next:   "不需要处理",
		Action: ActionNone},
	// Under CONFIG_NOTED too: the strategy runs as the platform's list has it.
	"WHOLE_ANSWERS_ONLY": {Kind: WithheldStrategyDefinition,
		What:   "策略在平台的 SUM 二次确认名单里：存储这一轮只回了部分数据时不检测，等存储答全了再补判，最多补最近两轮；不在名单里的策略用回来的部分照常检测——策略在检测，不是被扣住",
		Next:   "这是有意配的就不需要处理；要在部分数据时也检测，把策略从平台的 SUM 二次确认名单里去掉",
		Action: ActionNone},
	// The detect_interval readings, under CONFIG_NOTED: the Plan runs,
	// at the step written or at the aggregation interval, and the words say
	// which and what follows from it.
	"ABOVE_AGG_INTERVAL": {Kind: WithheldStrategyDefinition,
		What:   "检测周期大于聚合周期：每次检测只看最近一个聚合窗口，两次检测之间的聚合周期不参与检测；兼容输出的下游按聚合周期数“N 次里 M 次”，点变稀后可能永远凑不够——策略在检测，不是被扣住",
		Next:   "如果不是有意这样配，策略负责人把检测周期改到不大于聚合周期；改好后下一轮刷新这一行消失",
		Action: ActionStrategyEdit},
	"NOT_DIVISIBLE": {Kind: WithheldStrategyDefinition,
		What:   "检测周期不能整除聚合周期：按配置的节拍检测；兼容输出只送落在聚合周期边界上的那几次，点会变稀，在两个边界之间开始又结束的异常在兼容输出上送不出去——标准输出不受影响，策略在检测",
		Next:   "需要兼容输出完整时，策略负责人把检测周期改成能整除聚合周期的值；改好后下一轮刷新这一行消失",
		Action: ActionStrategyEdit},
	"BELOW_FLOOR": {Kind: WithheldStrategyDefinition,
		What:   "检测周期低于系统下限 10 秒：已按 10 秒检测，配置值没有生效——策略在检测",
		Next:   "策略负责人把检测周期改到 10 秒或以上；改好后下一轮刷新这一行消失",
		Action: ActionStrategyEdit},
	"SOURCE_NOT_SLIDING": {Kind: WithheldStrategyDefinition,
		What:   "该数据源暂不支持按检测周期滑动，已按聚合周期检测：只有结构化时序（bk_monitor/time_series、custom/time_series）能按检测周期读窗口，日志、事件、计算平台和 PromQL 的查询按聚合周期分桶——策略在检测，检测周期没有生效",
		Next:   "不需要处理。要更快发现，可以缩短聚合周期，或改用结构化时序指标",
		Action: ActionNone},
	"ALGORITHM_NOT_SLIDING": {Kind: WithheldStrategyDefinition,
		What:   "策略有级别用的算法不能按这个检测周期检测（详情里写明是哪个算法），已按聚合周期检测：高级环比（AdvancedRingRatio）要按检测周期取多个历史点，按聚合周期分的桶落不到这些点上；系统重启（OsRestart）要和 10 分钟、25 分钟前的点比，检测周期达到 10 分钟及以上时比较点会乱序——策略在检测，检测周期没有生效",
		Next:   "要按检测周期检测，策略负责人把该级别换成其它算法（例如简易环比），系统重启则把检测周期改到 10 分钟以下，或去掉检测周期；改好后下一轮刷新这一行消失",
		Action: ActionStrategyEdit},
	"HISTORY_OFF_GRID": {Kind: WithheldStrategyDefinition,
		What:   "策略有级别用的算法要比较的历史点落不到按这个检测周期分的桶上（详情里写明是哪个算法），已按聚合周期检测：系统重启（OsRestart）的运行时长历史从 25 分钟前起按检测周期分桶，前一点、10 分钟和 25 分钟前的点离起点都要是检测周期的整数倍，否则读不到——策略在检测，检测周期没有生效",
		Next:   "要按检测周期检测，策略负责人把检测周期改成能整除这几个间隔的值（聚合周期 60 秒时，60 秒以下要能整除 180，例如 15、30、45 秒；60 秒以上要是 60 的整数倍且小于 600，例如 120 秒），或去掉检测周期；改好后下一轮刷新这一行消失",
		Action: ActionStrategyEdit},
	"DETECT_INTERVAL_INVALID": {Kind: WithheldStrategyDefinition,
		What: "检测周期不是正整数（秒），无法执行，策略被扣住",
		Next: "策略负责人把检测周期改成正整数秒，或去掉它；改好后下一轮刷新自动接受"},
	"SNAPSHOT_RETENTION_INSUFFICIENT": {Kind: WithheldStrategyDefinition,
		What: "策略的评估周期太长：冻结的 Slot 要读的内容和按序列状态，需要保留得比状态存储的上限还久（样本里有要求值和上限）",
		Next: "缩短该策略的评估周期，下一轮刷新自动接受；调部署参数没有用"},
	"COMPLETION_OFFSET_BELOW_RESERVE": {Kind: WithheldDeploymentParameter,
		What: "策略要的完成偏移小于本部署的预留",
		Next: "把完成偏移预留调到策略要求的值，下一轮刷新自动接受"},
	"EFFECTIVE_TIME_SCHEMA_UNSUPPORTED": {Kind: WithheldBuildCapability,
		What: "策略生效时间的快照是更新版本写的，本构建读不了它，所以整条策略不检测",
		Next: "等能读该版本的构建；改策略配置或部署参数都没有用"},
	"ALGORITHM_NOT_MIGRATED": {Kind: WithheldBuildCapability,
		What: "该检测算法还没迁到 Go 侧，本构建不评估它",
		Next: "等带该算法的构建；改部署参数没有用"},
	"QUERY_BK_DATA_LOCAL_TIME_NOT_MIGRATED": {Kind: WithheldBuildCapability,
		What: "该查询的本地时间字段还没迁到 Go 侧",
		Next: "等带该字段的构建；改部署参数没有用"},
	// Under CONFIG_NOTED: a REAL_TIME item read polled rather than from its
	// table's topic in process (016 section 5.4), the first reason that
	// holds. The strategy detects as ever, so none asks its owner to act.
	"REALTIME_CHANNEL_ABSENT": {Kind: WithheldDeploymentParameter,
		What:   "实时（REAL_TIME）项所在的结果表没有实时通道记录（写策略缓存的一方没为它写 realtime_channels），按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要改策略。要它走实时读取，由部署为这张结果表开通实时通道；通道记录写上、应用了这一项以后自动切换",
		Action: ActionNone},
	"REALTIME_CONDITION_UNSUPPORTED": {Kind: WithheldBuildCapability,
		What:   "实时项的过滤条件用了实时读取不认的匹配方式（实时读取只认 eq、neq、include、exclude、reg、nreg 六种），按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要处理；要走实时读取，把条件改成这六种之一，下一轮自动切换",
		Action: ActionNone},
	"REALTIME_CONDITION_INVALID": {Kind: WithheldStrategyDefinition,
		What:   "实时项的正则条件，它的值按整串匹配编译不过，按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要处理；要走实时读取，改条件的值（不是匹配方式），让它能按整串匹配编译，下一轮自动切换",
		Action: ActionNone},
	"REALTIME_SHAPE_UNSUPPORTED": {Kind: WithheldBuildCapability,
		What:   "实时项带了函数、表达式、多个查询或聚合维度，实时读取只读单个查询的原始点，按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要处理；要走实时读取，去掉这些写法，下一轮自动切换",
		Action: ActionNone},
	"REALTIME_INTERVAL_UNSUPPORTED": {Kind: WithheldBuildCapability,
		What:   "实时项的周期不是 60 秒，实时读取只按 60 秒的周期读，按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要处理；要走实时读取，把周期改成 60 秒，下一轮自动切换",
		Action: ActionNone},
	"REALTIME_ALGORITHM_UNSUPPORTED": {Kind: WithheldBuildCapability,
		What:   "实时项用了静态阈值以外的算法，实时读取只做逐点的静态阈值，按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要处理；静态阈值以外的算法照轮询检测",
		Action: ActionNone},
	"REALTIME_INPUT_HELD": {Kind: WithheldBuildCapability,
		What:   "有就绪的 worker 还读不了实时输入（没声明 realtime-input.v1，多半是滚动升级时还在跑的旧版本，名单见详情和 fleet 的实时输入门），整个部署的实时项都按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取。详情写着 no ready worker is known yet 的，是这一刻没有就绪的 worker（重启、整体升级的空档），还没走过实时读取的项先按轮询发布",
		Next:   "不需要处理；这些 worker 都换成读得了实时输入的版本以后，下一轮自动切换。没有就绪 worker 的，等 worker 就绪后的下一轮自动切换；一直没有就绪的，先查 worker 为什么起不来",
		Action: ActionNone},
	"REALTIME_DECODE_FAILING": {Kind: WithheldDeploymentParameter,
		What:   "有就绪的 worker 读这张表的实时 topic 时，自上次解出一条以来连续解不出消息（至少 3 条，第一条已经过了一个周期，原因和报告的 worker 见详情），并且持续了 10 分钟，这张表的实时项退回轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取；退回之前那 10 分钟的周期改用查询的数据判（decode_failed）",
		Next:   "不需要改策略；查这个 topic 的写入方是不是换了消息格式（fleet 的实时输入门列出每个退回的 topic、起始时间、保持期和第几次重试）。保持期先 30 分钟，到期自动放回实时重试，再解不出就翻倍，最多 4 小时",
		Action: ActionNone},
	"REALTIME_FIELD_UNSUPPORTED": {Kind: WithheldDeploymentParameter,
		What:   "主机基础表的实时 topic 上，有就绪的 worker 读到的消息 schema 里，这一项的指标字段不存在，或者不是每行都有的数值（可为 null、不是 double/float；按最近一个周期和上一个周期见过的全部 schema 判，字段和报告的 worker 见详情）。实时读取会让这个 topic 的每条消息都因这个字段解不出，所以只把这一项退回轮询读数据，同 topic 的其它项照常实时读，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要改策略；查这张表的写入方 schema 里这个字段的类型。schema 改对并且整整一个周期只见到改对后的消息以后，下一轮自动回到实时读取",
		Action: ActionNone},
	"REALTIME_SPACE_ROUTE_UNREAD": {Kind: WithheldDeploymentParameter,
		What:   "这一项的策略属于某个空间，实时读取要按空间路由给这张表的过滤取数（和 UQ 按空间过滤一致），但这一轮没读到路由：没渲染 platform_cache.space_route（unconfigured）、读失败（read_failed），或者是这一轮才出现的空间、下一轮才读（not_yet_read），见详情；这一项又从没按过滤发布过，所以退回轮询读数据——策略在检测，只是不是秒级的实时读取",
		Next:   "unconfigured：按 chart 部署一次（chart 渲染 platform_cache.space_route）以后自动回到实时；read_failed：查 space_route 那个 Redis；not_yet_read：不需要处理，下一轮自动回到实时",
		Action: ActionNone},
	"REALTIME_SPACE_TABLE_ABSENT": {Kind: WithheldDeploymentParameter,
		What:   "策略所在空间的空间路由里没有这张表（或者路由里没有这个空间），UQ 按这个空间读这张表也读不到数据，所以这一项退回轮询读数据，结果和 UQ 一致——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要改策略；查空间路由（metadata 的 space_to_result_table）里这个空间有没有这张表，补上以后下一轮自动回到实时",
		Action: ActionNone},
	"REALTIME_SPACE_FILTER_UNSUPPORTED": {Kind: WithheldDeploymentParameter,
		What:   "空间路由给这张表的过滤在实时点上判不了：过滤键是字段路径、是入库时才加的标签，或者值不是字符串（见详情），所以这一项退回轮询读数据——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要改策略；路由的过滤换成实时点上带着的标签以后，下一轮自动回到实时",
		Action: ActionNone},
	"REALTIME_SPACE_TABLES_UNDECIDED": {Kind: WithheldDeploymentParameter,
		What:   "这一项按名字（数据标签，或者带两段的名字本身也是一张结果表）对应不止一张结果表，UQ 读的是其中在策略所在空间里的那几张、各按各的过滤；实时通道只读其中一张，但通道记录和数据点都不说是哪一张。现在有一张在空间外（table_outside_space），或者空间里两张的过滤不一样（filters_differ），实时读取放哪个过滤都可能读进 UQ 不读的数据，所以这一项退回轮询读数据，结果和 UQ 一致——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要改策略；详情里写了是哪张表。查 metadata 的 data_label_to_result_table 和空间路由：这个名字下的表都进了这个空间、过滤也一样以后，下一轮自动回到实时",
		Action: ActionNone},
	"REALTIME_SCOPE_NARROWED_NO_DATA_UNDECIDED": {Kind: WithheldStrategyDefinition,
		What:   "这一项的空间过滤这一轮新加或者收窄了，它又开了无数据检测、无数据的分组维度里不带过滤的键：历史里还留着过滤以后不再读的序列，这些序列可能被判无数据（实时按空间过滤的已知限制）",
		Next:   "核对这一项接下来的无数据告警；需要时在无数据的分组维度里加上过滤的键（如 bk_biz_id），范围外的组就不再判无数据",
		Action: ActionNone},
	"PIECE_SPLIT_HELD": {Kind: WithheldBuildCapability,
		What:   "这个实时组观测到的序列超出了现有各片装得下的量，要再拆片，但有就绪的 worker 还没声明拆片要的能力（shard-aware.v1、只取本片序列的 series-hash-pieces.v1；组里有策略开了无数据时还要 cross-piece-no-data.v1；多半是滚动升级时还在跑的旧版本，或者是还不会按片读的版本，名单见详情），这一轮按原片数检测——策略在检测，装不下的序列由桶按 over_quota 拒掉，这个周期读成 PARTIAL",
		Next:   "不需要处理；这些 worker 都换成声明了这些能力的版本以后，下一轮自动拆",
		Action: ActionNone},
	"REALTIME_RULE_REFUSED": {Kind: WithheldDeploymentParameter,
		What:   "实时通道没接这一项（在通道记录的 refused_items 里，原因是通道写入方给的，例如这张结果表引用的指标名超过了通道的上限），按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要改策略；通道写入方接受这一项以后自动切换",
		Action: ActionNone},
	"REALTIME_CHANNEL_PENDING": {Kind: WithheldDeploymentParameter,
		What:   "策略改过以后，实时通道还没应用这一项（离策略更新还不到 10 分钟），按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要处理；通道应用了这一项以后自动切换。超过 10 分钟仍没应用，这一行会换成 REALTIME_CHANNEL_MISSING",
		Action: ActionNone},
	"REALTIME_CHANNEL_MISSING": {Kind: WithheldDeploymentParameter,
		What:   "策略更新已经超过 10 分钟，实时通道仍没应用这一项，按轮询读数据，检测照常——策略在检测，只是不是秒级的实时读取",
		Next:   "不需要改策略；查实时通道的写入方为什么没应用它（通道记录的 applied_items），应用以后自动切换",
		Action: ActionNone},
	"MULTI_DETECT_NOT_ENABLED": {Kind: WithheldBuildCapability,
		What: "这条是多指标检测策略（multi_detect/v1）：本构建已经能读、能校验它的契约，但还没有接上判定，所以整条不检测",
		Next: "等打开多指标检测的构建；改策略配置或部署参数都没有用"},
	"EVALUATION_STEP_INCONSISTENT": {Kind: WithheldBuildCapability,
		What: "这条策略编出来的调度周期、评估间隔和触发步长三者不一致。三者今天应当相等，不一致说明本构建有缺陷；按这样的调度去跑，触发窗口的计数会错，所以整条策略不检测",
		Next: "交 alarmd 修构建；改策略配置或部署参数都没有用"},
	"UNSUPPORTED_TARGET_SCOPE": {Kind: WithheldBuildCapability,
		What: "策略的目标范围写法本构建不支持",
		Next: "等支持该目标范围的构建；改部署参数没有用"},
	"UNSUPPORTED_TARGET_SCOPE_UNRESOLVABLE": {Kind: WithheldBuildCapability,
		What: "策略的目标范围本构建解析不了",
		Next: "等能解析它的构建；改部署参数没有用"},
	"UNSUPPORTED_TARGET_VALUE_SHAPE": {Kind: WithheldBuildCapability,
		What: "策略目标值的写法本构建读不出键",
		Next: "等能读该值形状的构建；改部署参数没有用"},
	// A global business strategy written in a form this build cannot run
	// across businesses; the detail's reason= names which one.
	"GLOBAL_STRATEGY_UNSUPPORTED": {Kind: WithheldBuildCapability,
		What: "全局业务策略的这种写法本构建还不能按全局运行：详情里的 reason 说明是哪一条（旧写法的目标、既不是结构化时序也不是自定义事件的查询、查询没写表或数据标签、输出兼容事件、PromQL 查询带了不生效的 agg_condition、自定义事件查询既没有目标也不按 bk_biz_id 分组）",
		Next: "一般要等支持该写法的构建。四种例外：reason 为 business_dimension 时，写方给策略加上 bk_biz_id 分组即可，否则同一主机在各业务的事件会合成一条告警、归到全局业务下；reason 为 query_table 时，策略负责人给查询补上表或数据标签即可；reason 为 output_protocol 时，部署输出协议（phase_two.output.protocol）是 legacy 的改为 auto 或 native 即可（策略须带快照 revision），是 auto 的要等写方给策略补上快照 revision；reason 为 condition_ignored 时，PromQL 不读 agg_condition，按全局运行会读到租户下全部业务，要由写方（策略发布方）把 keys 列出的条件（多业务策略的 bk_biz_id 业务条件）写进 PromQL 本身"},
	"UNSUPPORTED_MULTI_ITEM_STRATEGY": {Kind: WithheldBuildCapability,
		What: "多 item 的策略本构建不支持",
		Next: "等支持多 item 的构建；改部署参数没有用"},
	// Not a capability still to come: FTA event sources are not supported,
	// and no build or deployment parameter changes that.
	"QUERY_FTA_UNSUPPORTED": {Kind: WithheldStrategyDefinition,
		What: "FTA 告警事件类数据源不支持：这类查询要用查询服务没有的字段，不带这些字段就会把整张表的告警都算进来，所以一律不编译",
		Next: "不会在这里检测，也没有开关可开；需要检测的话，策略负责人改用其它数据源"},
	// Retired by the platform, not still to come: no build carries them, and
	// the strategy owner rewrites the strategy into the form that replaced it.
	"QUERY_SOURCE_RETIRED": {Kind: WithheldStrategyDefinition,
		What: "GSE 系统事件（bk_monitor 事件、system.event）这条旧链路平台已退役，由自定义事件链路取代",
		Next: "策略改写为自定义事件策略（custom/event，如 AgentLost、DiskReadonly、DiskFull、CoreFile、OOM）后即在这里检测；不会有构建再支持旧链路"},
	"QUERY_PROMQL_FORM_RETIRED": {Kind: WithheldStrategyDefinition,
		What: "未标记 expression_mode 的多条 PromQL 写法已停用：各查询独立出数、表达式不生效，不迁移也不自动转换",
		Next: "策略负责人改写为三者之一：一条合并后的 PromQL（同一规则下的多组序列）；带 expression_mode 的多 PromQL 表达式（跨查询计算）；拆成多条策略（各自独立告警与恢复）"},
	"QUERY_SOURCE_NOT_MIGRATED": {Kind: WithheldBuildCapability,
		What: "该数据源的查询还没迁到 Go 侧",
		Next: "等带该数据源的构建；改部署参数没有用"},
	"QUERY_OUTPUT_CONFIG_NOT_MIGRATED": {Kind: WithheldBuildCapability,
		What: "命名输出的某个输入在本构建里对不上唯一一个查询引用",
		Next: "等支持它的构建；改部署参数没有用"},
	"QUERY_MIXED_PROMQL_NOT_MIGRATED": {Kind: WithheldBuildCapability,
		What: "混合 PromQL 的查询还没迁到 Go 侧",
		Next: "等带它的构建；改部署参数没有用"},
	"QUERY_CMDB_LEVEL_BYPASSES_UQ": {Kind: WithheldBuildCapability,
		What: "按 CMDB 层级聚合的查询绕过了统一查询，本构建不支持",
		Next: "等支持该聚合的构建；改部署参数没有用"},
	"EXPRESSION_FUNCTION_NOT_MIGRATED": {Kind: WithheldBuildCapability,
		What: "表达式里的函数还没迁到 Go 侧",
		Next: "等带该函数的构建；改部署参数没有用"},
	"QUERY_FUNCTION_NOT_MIGRATED": {Kind: WithheldBuildCapability,
		What: "查询里的函数还没迁到 Go 侧",
		Next: "等带该函数的构建；改部署参数没有用"},
	"UNSUPPORTED_TARGET_PLAN": {Kind: WithheldWriterAhead,
		What: "target_plan 里 field_path 指到的字段本解码器读不了（缺字段、多字段、类型不对、未知的 version 或 rule），整条策略具名拒绝、不回退旧 target、不保留旧 Plan；本构建解释 target_plan，只是拒这一个字段",
		Next: "写入方按协议核该字段；若是本构建还没有的新字段，等解释它的构建"},
	// The runtime compiler's terminals, filed under the same disposition by
	// controlplane.CompilerTerminalDisposition. ALGORITHM_UNSUPPORTED and
	// ALGORITHM_NOT_MIGRATED are two producers and two words: the first is
	// the runtime compiler meeting an algorithm it has no evaluator for, the
	// second the legacy compiler meeting one not yet ported.
	"ALGORITHM_UNSUPPORTED": {Kind: WithheldBuildCapability,
		What: "运行时编译器没有这个检测算法的评估器",
		Next: "等带该算法的构建；改部署参数没有用"},
	"PLAN_BUDGET_EXCEEDED": {Kind: WithheldStrategyDefinition,
		What: "策略编译出的 Plan 超出本部署的护栏（层级数 limits.compiler.max_levels_per_plan、Plan 字节数 max_plan_bytes、触发计算量 limits.trigger.max_compute_cost；field_path 指到超的那一处）",
		Next: "先收策略（减层级、减触发计算），护栏是防失控的不是工作上限；确有必要再由策略侧提出抬对应的 limits 值"},
	"LEVEL_BUDGET_EXCEEDED": {Kind: WithheldStrategyDefinition,
		What: "某一层级的算法数超出本部署的护栏（limits.compiler.max_algorithms_per_level；field_path 指到 level.detect_plan.algorithms）",
		Next: "先收该层级的算法数，护栏是防失控的不是工作上限；确有必要再由策略侧提出抬 max_algorithms_per_level"},
	"TARGET_PLAN_EMPTY": {Kind: WithheldWriterAhead,
		What: "写入方给的 target_plan 既没有静态目标也没有动态引用，永远匹配不到任何东西",
		Next: "写入方核这条策略的目标计划；alarmd 与部署参数都不用改"},
	"TARGET_PLAN_TENANT_MISMATCH": {Kind: WithheldWriterAhead,
		What: "ip_cloud 目标计划写的 bk_tenant_id 不是策略自己的租户；地址只在一个租户内对应主机，按别的租户读会把别人的主机当成目标",
		Next: "写入方核这条策略目标计划里的租户；alarmd 与部署参数都不用改"},
	"TARGET_PLAN_MISSING": {Kind: WithheldWriterAhead,
		What: "item 的目标是选择文档但没有配套的 target_plan",
		Next: "写入方补 target_plan；alarmd 与部署参数都不用改"},
	"DYNAMIC_GROUP_SOURCE_UNCONFIGURED": {Kind: WithheldDeploymentParameter,
		What: "策略的目标计划引用了动态分组，而本部署没有渲染动态分组缓存前缀",
		Next: "给部署配上动态分组缓存前缀，下一轮刷新自动接受"},
}

// WithheldWordsOf is the words for a reason, or the unknown entry naming
// the reason as it was written.
func WithheldWordsOf(reason string) WithheldReasonWords {
	if words, known := withheldReasonWords[reason]; known {
		return words
	}
	return WithheldReasonWords{Kind: WithheldUnknownReason,
		What: "原因 " + reason + "：本构建的页面还没有这个原因的说明",
		Next: "按原因词查该构建的变更说明；别按别的原因的处理办法改参数"}
}

// capabilityLine is the sentence for the line of strategies this
// deployment cannot run: how many, and by kind of cause -- not one cause
// for every reason. Kinds are named in the order of the closed list, and
// only the ones present.
func capabilityLine(strategies int, groups []CheckGroup) string {
	byKind := map[WithheldKind]int{}
	for _, group := range groups {
		if group.Words != nil {
			byKind[group.Words.Kind] += group.Strategies
		}
	}
	parts := make([]string, 0, len(WithheldKinds))
	for _, kind := range WithheldKinds {
		count := byKind[kind]
		if count == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %d 条", withheldKindWords[kind], count))
	}
	line := fmt.Sprintf("%d 条策略这个部署跑不了（%d 种原因）", strategies, len(groups))
	if len(parts) > 0 {
		line += "——" + strings.Join(parts, "、") + "；处理办法按原因组看"
	}
	return line
}

// withheldKindWords is each kind in the words of the line.
var withheldKindWords = map[WithheldKind]string{
	WithheldDeploymentParameter: "部署参数不够",
	WithheldBuildCapability:     "本构建不支持",
	WithheldWriterAhead:         "写入方超前于本构建",
	WithheldStrategyDefinition:  "策略定义超出护栏",
	WithheldUnknownReason:       "原因待查",
}
