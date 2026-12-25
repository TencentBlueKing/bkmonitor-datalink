// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/define"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/define/stats"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// ErrExecutionCancelled 是用户取消整次立即执行时的 context 取消原因。取消后由原
// 采集进程尽力上报 cancelled finished Event 与终态指标。
var ErrExecutionCancelled = errors.New("execution cancelled by user")

// staleRunDirBuffer 是判定运行目录为残留的额外宽限。超过执行预算加该宽限仍存在的
// 目录一定来自异常退出的上一个进程。
const staleRunDirBuffer = time.Hour

// ExecuteOptions 描述两个执行入口的差异。计划任务由常驻 Beat 上报 started 与
// finished；立即执行的开始由 SaaS 直接写入执行表，轻量 CLI 只上报 finished。
// 取消对两种模式一视同仁，都通过运行目录里的取消标记触发。
type ExecuteOptions struct {
	ReportStarted bool
	FallbackIP    string
	// Sink 投递 Event 与 pprof 产物。常驻 Beat 用 Beat 的事件通道，轻量 CLI 用自建
	// GSE 客户端，两者都按平台注入的 DataID 路由。
	Sink           reportSink
	MetricSink     chan<- define.Event
	GatherUpDataID int32
}

// Execute 执行一次主机级采集并收敛终态。无论成功、失败、冲突、熔断、超时还是被
// 取消，都会尝试发送 finished Event 与终态运营指标。返回值为 finished Event 的投递错误：
// 只要终态成功送达就返回 nil（即使采集本身失败），轻量 CLI 据此在终态丢失时返回非 0 退出码。
func Execute(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	scheduledAt time.Time,
	opts ExecuteOptions,
) error {
	ip := resolveExecutionIP(opts.FallbackIP)
	startedAt := time.Now()

	// 同 task 并发保护只对计划任务生效，立即执行不参与该锁域。
	lock, acquired, err := acquireTaskRunLock(conf)
	if err != nil {
		return finish(ctx, conf, ip, scheduledAt, startedAt, opts, ExecutionOutcome{
			Status:       StatusFailed,
			ErrorType:    ErrorTypeCollectFailed,
			ErrorMessage: fmt.Sprintf("acquire task run lock failed: %v", err),
		})
	}
	if !acquired {
		// 抢锁失败不等待、不排队、不启动采集器。
		logger.Warnf("[active_profile] task_id=%d skipped: %s", conf.GetTaskID(), errTaskAlreadyRunning)
		return finish(ctx, conf, ip, scheduledAt, startedAt, opts, ExecutionOutcome{
			Status:       StatusFailed,
			ErrorType:    ErrorTypeTaskBusy,
			ErrorMessage: errTaskAlreadyRunning,
		})
	}
	defer lock.Release()

	if opts.ReportStarted {
		started := newStartedEvent(conf, ip, scheduledAt, startedAt)
		if reportErr := reportStartedEvent(ctx, opts.Sink, started); reportErr != nil {
			// started 丢失不影响执行：SaaS 允许 finished 在 started 缺失时独立生效。
			logger.Errorf("[active_profile] report started event failed: %v", reportErr)
		}
	}

	sweepStaleRunDirs(conf.OutputDir, conf.ExecutionTimeout()+staleRunDirBuffer)
	run, err := openRunContext(conf, scheduledAt)
	if err != nil {
		return finish(ctx, conf, ip, scheduledAt, startedAt, opts, ExecutionOutcome{
			Status:       StatusFailed,
			ErrorType:    ErrorTypeCollectFailed,
			ErrorMessage: err.Error(),
		})
	}
	defer run.Close(conf.KeepArtifacts)

	// 取消只作用于本次执行的 context：采集层据此回收自己拉起的 perf 子进程组，
	// 同进程的其他任务完全不受影响。finish 使用未取消的外层 ctx，因此取消之后
	// 终态 Event 仍有机会送达。
	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	stopWatching := watchCancelMarker(runCtx, run.Dir, cancelRun)
	defer stopWatching()

	outcome := collect(runCtx, conf, run, scheduledAt, ip, opts.Sink)
	return finish(ctx, conf, ip, scheduledAt, startedAt, opts, outcome)
}

// collect 完成进程解析、采集与产物上报，并把结果收敛为主机终态。
func collect(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	run *runContext,
	scheduledAt time.Time,
	ip string,
	sink reportSink,
) ExecutionOutcome {
	method := collectors[conf.CollectionMethod]
	// 执行预算从目标解析开始算：Python 的目标解析会拉起 py-spy 探测，不能游离在预算之外。
	deadline := time.Now().Add(conf.ExecutionTimeout())
	targetCtx, cancelTargets := context.WithDeadline(ctx, deadline)
	processes, err := method.targets(targetCtx, conf)
	cancelTargets()
	if err != nil {
		return failedOutcome(ctx, err, nil)
	}

	req := executor.Request{
		ScheduledAt: scheduledAt,
		PIDs:        processPIDs(processes),
		RunDir:      run.Dir,
		Deadline:    deadline,
		IP:          ip,
	}
	result, err := method.run(ctx, conf, req, processes, run.Key)
	if err != nil {
		return failedOutcome(ctx, err, processes)
	}

	collected := collectedProcesses(processes, result.CollectedPIDs)
	if reportErr := reportProfile(ctx, sink, conf, result); reportErr != nil {
		return failedOutcome(ctx, reportErr, collected)
	}

	if len(collected) < len(processes) {
		return method.partial(collected, processes, result)
	}
	return ExecutionOutcome{Status: StatusSucceed, Processes: collected, ErrorMessage: result.Notice}
}

// finish 发送 finished Event 与终态运营指标。取消场景下调度 context 已被取消，
// 因此这里使用独立的发送 context，保证终态仍有机会送达。返回值为 finished Event 投递错误。
func finish(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	ip string,
	scheduledAt time.Time,
	startedAt time.Time,
	opts ExecuteOptions,
	outcome ExecutionOutcome,
) error {
	event := newFinishedEvent(conf, ip, scheduledAt, startedAt, time.Now(), outcome)
	// reportFinishedEvent 会剥离取消并按外层 ctx 是否属于进程退出决定投递等待上限。
	reportErr := reportFinishedEvent(ctx, opts.Sink, event)
	if reportErr != nil {
		logger.Errorf("[active_profile] report finished event failed: %v", reportErr)
	}
	reportExecutionMetric(opts.MetricSink, opts.GatherUpDataID, event)
	if outcome.Status == StatusSucceed {
		logger.Infof(
			"[active_profile] task_id=%d scheduled_at=%d status=%s processes=%d",
			conf.GetTaskID(), scheduledAt.UnixMilli(), outcome.Status, len(outcome.Processes),
		)
		return reportErr
	}
	logger.Errorf(
		"[active_profile] task_id=%d scheduled_at=%d status=%s error=%s",
		conf.GetTaskID(), scheduledAt.UnixMilli(), outcome.Status, outcome.ErrorMessage,
	)
	return reportErr
}

// reportRejected 收敛采集配置无法在本 Beat 执行的一次执行：不采集、不发 started，只上报
// 带原因的 failed finished。旧版本 Beat 收到新采集方式时归为 version_unsupported，页面
// 据此提示升级采集器。
func reportRejected(
	ctx context.Context,
	conf *configs.ActiveProfileTaskConfig,
	scheduledAt time.Time,
	opts ExecuteOptions,
) error {
	rejection := conf.Rejection()
	outcome := ExecutionOutcome{
		Status:       StatusFailed,
		ErrorType:    ErrorTypeConfigInvalid,
		ErrorMessage: rejection.Error(),
	}
	if errors.Is(rejection, configs.ErrActiveProfileUnsupported) {
		outcome.ErrorType = ErrorTypeVersionUnsupported
		outcome.ErrorMessage = fmt.Sprintf("%v; current bkmonitorbeat version is %s, upgrade it to run this task",
			rejection, stats.GetVersion())
	}
	return finish(ctx, conf, resolveExecutionIP(opts.FallbackIP), scheduledAt, time.Now(), opts, outcome)
}

// statusFor 把执行错误映射到 finished 允许上报的终态。running 与 unknown 由 SaaS
// 派生，采集端不写回。成功代表 Profiling 结果可用，没有匹配到进程与采集结果为空
// 都查不到结果，按失败收敛，原因保留在 message 中。
func statusFor(ctx context.Context, err error) string {
	if errors.Is(context.Cause(ctx), ErrExecutionCancelled) || errors.Is(err, ErrExecutionCancelled) {
		return StatusCancelled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return StatusTimeout
	}
	return StatusFailed
}

// failedOutcome 把执行错误收敛为终态；超时与取消由状态本身说明，不归类。
func failedOutcome(ctx context.Context, err error, processes []ProcessResult) ExecutionOutcome {
	outcome := ExecutionOutcome{Status: statusFor(ctx, err), Processes: processes, ErrorMessage: err.Error()}
	if outcome.Status == StatusFailed {
		outcome.ErrorType = errorTypeFor(err)
	}
	return outcome
}

// errorTypeFor 按错误链上的类别标记归类失败原因，没有标记的归为采集执行失败。
// 没有样本的检查要在 Go endpoint 之前：endpoint 返回空数据时两个标记都在。
func errorTypeFor(err error) string {
	switch {
	case errors.Is(err, errNoProcessMatched), errors.Is(err, executor.ErrNoTargetProcess):
		return ErrorTypeProcessNotFound
	case errors.Is(err, executor.ErrEmptyProfile):
		return ErrorTypeEmptyProfile
	case errors.Is(err, executor.ErrPerfUnavailable):
		return ErrorTypePerfUnavailable
	case errors.Is(err, executor.ErrGoEndpoint):
		return ErrorTypeGoEndpointFailed
	case errors.Is(err, executor.ErrJavaAttach):
		return ErrorTypeJavaAttachFailed
	case errors.Is(err, executor.ErrPythonAttach):
		return ErrorTypePythonAttachFailed
	case errors.Is(err, executor.ErrMemoryLimit):
		return ErrorTypeMemoryLimit
	case errors.Is(err, executor.ErrDiskLimit):
		return ErrorTypeDiskLimit
	case errors.Is(err, errReportFailed):
		return ErrorTypeReportFailed
	case errors.Is(err, configs.ErrActiveProfileUnsupported):
		return ErrorTypeVersionUnsupported
	case errors.Is(err, executor.ErrInvalidConfig):
		return ErrorTypeConfigInvalid
	default:
		return ErrorTypeCollectFailed
	}
}

// maxListedProcesses 是终态信息里逐个列出的进程数，其余只给个数。
const maxListedProcesses = 5

// processesExitedOutcome 收敛 perf 与 golang 的部分成功：单次 perf record 覆盖全部目标
// 进程，无法逐进程判定成败；能观察到的失败是解析之后、采集之前退出的进程。至少一个进程
// 被采集就保留合并产物。
func processesExitedOutcome(collected, processes []ProcessResult) ExecutionOutcome {
	var exited []string
	for _, process := range processes {
		if !slices.ContainsFunc(collected, func(c ProcessResult) bool { return c.PID == process.PID }) {
			exited = append(exited, fmt.Sprintf("pid %d (%s)", process.PID, process.ProcessName))
		}
	}
	listed := strings.Join(exited[:min(len(exited), maxListedProcesses)], ", ")
	if more := len(exited) - maxListedProcesses; more > 0 {
		listed += fmt.Sprintf(" and %d more", more)
	}
	return ExecutionOutcome{
		Status:    StatusPartialSucceed,
		Processes: collected,
		ErrorType: ErrorTypeProcessesExited,
		ErrorMessage: fmt.Sprintf(
			"%d of %d matched processes were no longer available when profiling started: %s",
			len(exited), len(processes), listed,
		),
	}
}

// javaPartialOutcome 收敛部分 JVM 没有采集到的执行：其中有 attach 失败时归为
// java_attach_failed，否则只是进程退出。逐 PID 的原因由执行器写在 Message 里。
func javaPartialOutcome(collected []ProcessResult, result *executor.Result) ExecutionOutcome {
	errorType := ErrorTypeProcessesExited
	if result.JavaAttachFailed {
		errorType = ErrorTypeJavaAttachFailed
	}
	return ExecutionOutcome{
		Status:       StatusPartialSucceed,
		Processes:    collected,
		ErrorType:    errorType,
		ErrorMessage: result.Message,
	}
}

// pythonPartialOutcome 收敛部分 Python 进程没有采集到的执行，规则与 Java 相同。Message 里还带着
// py-spy 落后等提醒。
func pythonPartialOutcome(collected []ProcessResult, result *executor.Result) ExecutionOutcome {
	errorType := ErrorTypeProcessesExited
	if result.PythonAttachFailed {
		errorType = ErrorTypePythonAttachFailed
	}
	return ExecutionOutcome{
		Status:       StatusPartialSucceed,
		Processes:    collected,
		ErrorType:    errorType,
		ErrorMessage: result.Message,
	}
}

func pythonProcesses(processes []ProcessResult) []executor.PythonProcess {
	targets := make([]executor.PythonProcess, 0, len(processes))
	for _, process := range processes {
		targets = append(targets, executor.PythonProcess{PID: process.PID, Comm: process.ProcessName, Starttime: process.starttime})
	}
	return targets
}

func javaProcesses(processes []ProcessResult) []executor.JavaProcess {
	targets := make([]executor.JavaProcess, 0, len(processes))
	for _, process := range processes {
		targets = append(targets, executor.JavaProcess{PID: process.PID, Comm: process.ProcessName})
	}
	return targets
}

// collectedProcesses 保留实际交给 perf 的进程，顺序与解析结果一致。
func collectedProcesses(processes []ProcessResult, collectedPIDs []int32) []ProcessResult {
	if len(collectedPIDs) == 0 {
		return processes
	}
	kept := make(map[int32]struct{}, len(collectedPIDs))
	for _, pid := range collectedPIDs {
		kept[pid] = struct{}{}
	}
	collected := make([]ProcessResult, 0, len(collectedPIDs))
	for _, process := range processes {
		if _, ok := kept[process.PID]; ok {
			collected = append(collected, process)
		}
	}
	return collected
}

// resolveExecutionIP 返回主机执行时 IP，写入 Event target、运营指标和 pprof
// ip 标签。优先取 Watcher 上报的主机内网 IP，不是 Golang 配置里的 pprof 地址。
func resolveExecutionIP(fallback string) string {
	if define.GlobalWatcher != nil {
		if ip := define.GlobalWatcher.GetHostInnerIp(); ip != "" {
			return ip
		}
	}
	if fallback != "" {
		return fallback
	}
	if ips := tasks.DefaultIPs(configs.IPv4); len(ips) > 0 {
		return ips[0]
	}
	return ""
}

// logGoExecutorResult 记录 Go 产物统计。Go 的 pprof 由目标进程自带符号，没有
// preflight、字段探测与符号化过程，因此不复用 perf 那组诊断字段。
func logGoExecutorResult(runKey string, result *executor.Result) {
	if result == nil {
		return
	}
	logger.Infof(
		"[active_profile] run=%s samples=%d profile_bytes=%d",
		runKey, result.SampleCount, result.ProfileBytes,
	)
}

// logJavaExecutorResult 记录 Java 产物统计。Java 没有 perf 的字段探测与符号化过程，
// 逐 JVM 的原因只进本机日志与 message，不进入 Event 维度。
func logJavaExecutorResult(runKey string, result *executor.Result) {
	if result == nil {
		return
	}
	logger.Infof(
		"[active_profile] run=%s java_targets=%d collected=%d samples=%d profile_bytes=%d message=%s",
		runKey, result.JavaTargets, len(result.CollectedPIDs), result.SampleCount, result.ProfileBytes, result.Message,
	)
}

func logPythonExecutorResult(runKey string, result *executor.Result) {
	if result == nil {
		return
	}
	logger.Infof(
		"[active_profile] run=%s python_targets=%d collected=%d samples=%d profile_bytes=%d message=%s",
		runKey, result.PythonTargets, len(result.CollectedPIDs), result.SampleCount, result.ProfileBytes, result.Message,
	)
}

// logExecutorResult 把符号化与产物统计留在本机日志。这些内部诊断信息不进入 Event。
func logExecutorResult(runKey string, result *executor.Result) {
	if result == nil {
		return
	}
	logger.Infof(
		"[active_profile] run=%s perf_version=%q script_fields=%q offset_mode=%s script_no_inline=%t poll_fix=%t",
		runKey,
		result.Preflight.PerfVersion,
		result.Preflight.ScriptFields,
		result.Preflight.OffsetMode,
		result.Preflight.ScriptNoInline,
		result.Preflight.PollFix,
	)
	logger.Infof(
		"[active_profile] run=%s samples=%d unknown=%d/%d profile_bytes=%d perf_data_bytes=%d symbolization=%s backend=%s symbolized=%d inline=%d failures=%d skipped=%d unresolved=%d message=%s",
		runKey,
		result.SampleCount,
		result.UnknownFrames,
		result.TotalFrames,
		result.ProfileBytes,
		result.PerfDataBytes,
		result.SymbolizationStatus,
		result.SymbolizerBackend,
		result.SymbolizedLocations,
		result.InlineLocations,
		result.SymbolizationFailures,
		result.SymbolizationSkipped,
		result.SymbolizationUnresolved,
		result.SymbolizationError,
	)
	// 没有函数名的帧按 DSO 归类打出来。unknown 计数本身只能说明"有多少帧没名字"，
	// 定位要靠这份归类：缺 symtab 的业务二进制、JIT 匿名映射和容器内路径在这里一眼
	// 能分开。没有 unknown 帧时为空，不打这行。
	if summary := result.UnknownDSOSummary(); summary != "" {
		logger.Infof("[active_profile] run=%s unknown_dso_top=%s", runKey, summary)
	}
}
