// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package metric

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisscript"
)

// Redis load is the one budget nobody can currently attribute: the instance
// command rate moves with Slot throughput, but window differencing gives
// slopes that disagree by an order of magnitude and names commands the hot
// path does not issue. These metrics answer it from inside the process, by
// command and by whether the command was pipelined, so "commands per Slot"
// stops being an inference.
//
// Cardinality is bounded by redisCommandNames: anything outside it collapses
// to "other", the same discipline the rest of the phase-two metrics follow.
//
// The client dimension answers a question the totals cannot: this process opens
// several Redis clients for different jobs, and "the command rate went up" is
// unactionable until it says which of them. It is what lets the diagnostics
// traffic be told apart from the control plane traffic the pools were sized
// for, which is the whole premise of keeping those clients separate.
// redisClientNames is closed for the same reason the command list is: a client
// name is chosen in wiring code, and a typo there would otherwise mint a new
// series nobody notices. The values match the pool metrics so command load and
// connection load join on the same label.
var redisClientNames = map[string]struct{}{
	"source": {}, "runtime": {}, "cmdb": {}, "dynamic_config": {}, "space_route": {}, "target_group": {}, "legacy_output": {}, "legacy_pod_cache": {}, "diagnostics": {},
	"linkd": {},
}

// RedisClientHealth is what this process has last seen of one Redis client:
// when a command last completed, when one last failed, and what the failure
// said. It is the reading the fleet page gives beside the client's address,
// because an address alone cannot tell a Redis that answers from one that
// does not, and the counters beside it say how often, never how recently.
type RedisClientHealth struct {
	LastSuccessAt time.Time
	LastFailureAt time.Time
	// LastFailure is the error's text, sanitised of anything that looks like a
	// credential and bounded. Empty until one has failed.
	LastFailure string
	// ScriptCacheMisses counts the NOSCRIPT replies: EVALSHA named a script
	// the server has not cached, and the caller's next step is to send the
	// body with EVAL. It is the one error reply that is not a failure of
	// anything -- it is how a script gets loaded after this process, the
	// server or the sentinel's master changes -- and it was sitting in
	// LastFailure on a deployment's dependency table for as long as nothing
	// else failed, which read as a Redis with a problem. Kept apart, with
	// its own clock: a miss long after start is a server that lost its
	// cache, which is a restart or a failover this process did not otherwise
	// see.
	ScriptCacheMisses     int
	LastScriptCacheMissAt time.Time
}

// noScriptReply is the reply that means the script body has to be sent again,
// matched strictly on the server's own word so that no other error is read
// as it. The same predicate the state backend retries on.
func noScriptReply(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "NOSCRIPT")
}

// redisClientHealthTextLimit bounds the failure text kept. Long enough for a
// dial error with its address and reason; short enough that a client returning
// a payload as its error does not fill the snapshot.
const redisClientHealthTextLimit = 256

// redisClientHealthBook is the per-client record, shared by every hook the
// Recorder hands out so that a role served by a reused connection reads the
// connection's health and not an empty one.
type redisClientHealthBook struct {
	mu      sync.Mutex
	clients map[string]*RedisClientHealth
}

func (book *redisClientHealthBook) note(client string, at time.Time, err error) {
	if book == nil {
		return
	}
	book.mu.Lock()
	defer book.mu.Unlock()
	if book.clients == nil {
		book.clients = map[string]*RedisClientHealth{}
	}
	health := book.clients[client]
	if health == nil {
		health = &RedisClientHealth{}
		book.clients[client] = health
	}
	if err == nil || err == redis.Nil {
		health.LastSuccessAt = at
		return
	}
	if noScriptReply(err) {
		health.ScriptCacheMisses++
		health.LastScriptCacheMissAt = at
		return
	}
	health.LastFailureAt = at
	text := sanitizeRedisError(err.Error())
	if len(text) > redisClientHealthTextLimit {
		text = text[:redisClientHealthTextLimit] + "..."
	}
	health.LastFailure = text
}

func (book *redisClientHealthBook) read(client string) (RedisClientHealth, bool) {
	if book == nil {
		return RedisClientHealth{}, false
	}
	book.mu.Lock()
	defer book.mu.Unlock()
	health := book.clients[client]
	if health == nil {
		return RedisClientHealth{}, false
	}
	return *health, true
}

// sanitizeRedisError strips what a Redis error can carry that a page must not
// show: a URL-form address with credentials in it. Dial errors name the host
// and port, which the page shows anyway beside the client; a password never
// appears in go-redis's own errors, but an application error wrapping the
// options might, and the rule is cheaper than the audit.
func sanitizeRedisError(text string) string {
	if at := strings.Index(text, "@"); at >= 0 {
		if scheme := strings.LastIndex(text[:at], "://"); scheme >= 0 {
			return text[:scheme+3] + "***" + text[at:]
		}
	}
	return text
}

var redisCommandNames = map[string]struct{}{
	"get": {}, "mget": {}, "set": {}, "setex": {}, "psetex": {}, "del": {}, "exists": {},
	"eval": {}, "evalsha": {}, "script": {},
	"hget": {}, "hmget": {}, "hgetall": {}, "hset": {}, "hdel": {}, "hlen": {},
	"expire": {}, "pexpire": {}, "ttl": {}, "pttl": {}, "strlen": {}, "incrby": {},
	"zadd": {}, "zcard": {}, "zrange": {}, "zrangebyscore": {}, "zrem": {}, "zremrangebyrank": {},
	"smembers": {}, "sadd": {}, "srem": {}, "scan": {}, "hscan": {},
	"multi": {}, "exec": {}, "ping": {}, "select": {}, "info": {}, "unlink": {},
	// What the observation jobs on the diagnostics client issue: bounded
	// reads of a published value and of a record list, and the list writes.
	// Outside the list they all read as "other", which is where every one of
	// that client's failures sat.
	"getrange": {}, "lrange": {}, "lpush": {}, "ltrim": {},
	// The rest of what the code issues, which read as "other" until a scan
	// of every call held the list to them (TestEveryRedisCommandTheCodeIssuesIsNamed):
	// the store census's draw, weighing and count; the ownership registry's
	// pruning and counting; first-writer-wins writes; the diagnostic reads
	// of a key's type and a field; and the rollout store's newest-first
	// read.
	"randomkey": {}, "memory": {}, "dbsize": {},
	"zremrangebyscore": {}, "zcount": {}, "zrevrange": {},
	"setnx": {}, "hsetnx": {},
	"type": {}, "hexists": {}, "hstrlen": {}, "hkeys": {},
	// The feed's run records: each message written appended to its run's
	// list, and the list's length read with a page of it.
	"rpush": {}, "llen": {},
	// The settled history points' day: kept until a moment, not for a time.
	"expireat": {},
}

type redisCallMetrics struct {
	calls    *prometheus.CounterVec
	duration *prometheus.HistogramVec
	failures *prometheus.CounterVec
	// The client retries a failed attempt up to three times with an eight
	// millisecond floor on the backoff, and the whole retry loop sits inside the
	// call this hook times. Retries therefore inflate the recorded duration
	// while leaving no trace of their own: only the final outcome reaches
	// failures. Counting operations makes them visible, because the connection
	// pool counts one acquisition per attempt, so attempts minus operations is
	// the number of retries.
	operations *prometheus.CounterVec
	// reasons says why the operations of a client failed. failures says which
	// command, and on the runtime and control plane clients that was all there
	// was: a timeout, a connection cut while idle and a Sentinel with no master
	// read the same. It counts operations, as operations does, so the two
	// divide into a failure rate per client; a pipeline is one operation and
	// its first failing member decides the reason. The words are the ones the
	// diagnostic clients are counted by (redisfailure), so the two readings
	// join.
	reasons *prometheus.CounterVec
	// callerOperations and callerReasons are operations and reasons again,
	// by the job that made the call (redisfailure.Callers), for calls whose
	// context names one. Several observation jobs share the diagnostics
	// client, and its failures by reason could not say whose they were.
	callerOperations *prometheus.CounterVec
	callerReasons    *prometheus.CounterVec
	// callerDuration is the latency of the operations of each job on a client.
	// The context of a call that names no job reads as redisCallerUnnamed
	// rather than being left out, so that its count sums to operations.
	callerDuration *prometheus.HistogramVec
	// scriptCalls and scriptDuration read a script by its name: the command
	// families can only say eval and evalsha, which is every script at once.
	// A batch's time goes to the script it carries.
	scriptCalls    *prometheus.CounterVec
	scriptDuration *prometheus.HistogramVec
	// bytes and scriptBytes are what the commands cost on the wire
	// (redis_bytes.go), for the commands the server answered.
	bytes       *prometheus.CounterVec
	scriptBytes *prometheus.CounterVec
}

const (
	// redisCallerUnnamed is the caller label of a call whose context names no
	// job. redisfailure.Caller answers "other" for a name it does not know.
	redisCallerUnnamed = "unnamed"

	redisBytesSent     = "sent"
	redisBytesReceived = "received"

	redisScriptOutcomeOK       = "ok"
	redisScriptOutcomeNoScript = "noscript"
	redisScriptOutcomeError    = "error"
)

// redisDurationBuckets are redis_command_duration_seconds's bounds; the
// flow copies the runtime client's buckets in this order.
var redisDurationBuckets = []float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5}

func newRedisCallMetrics() redisCallMetrics {
	labels := []string{"client", "command", "pipelined"}
	operations := prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "redis_operation_total",
		Help: "Redis operations issued, counting one per call or pipeline batch rather than per command.",
	}, []string{"client"})
	reasons := prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "redis_failure_reason_total",
		Help: "Redis operations that failed, by client and by why, one per call or pipeline batch; a batch's first " +
			"failing member decides the reason: connection_closed, connection_refused, sentinel_unreachable, timeout, " +
			"pool_timeout, canceled, server_error, malformed_reply, other. The empty-result signal and a NOSCRIPT " +
			"reply are not failures and are not counted. Every cell exists from startup, so a zero is a count.",
	}, []string{"client", "reason"})
	for client := range redisClientNames {
		for _, reason := range redisfailure.Reasons {
			reasons.WithLabelValues(client, reason)
		}
	}
	for _, reason := range redisfailure.Reasons {
		reasons.WithLabelValues("other", reason)
	}
	callerOperations := prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "redis_caller_operation_total",
		Help: "Redis operations issued by a named job on a client, one per call or pipeline batch, for the jobs that " +
			"share one client: on the diagnostics client directory_read, diagnostic_write, " +
			"diagnostic_read, cost_projection; on the source and runtime clients (one client when the deployment " +
			"points both at one Redis) strategy_source, legacy_effective_time, control_plane, ownership, runtime_state, " +
			"query_cooldown, fleet, linkd; cmdb_cache, target_group and dynamic_config on whichever client they share; " +
			"store_census and effective_maintenance on the source and runtime clients; lease_confirmation on the " +
			"runtime client; catalog_timeline_renewal, catalog_object_renewal and catalog_context_renewal on the " +
			"source client; legacy_output and " +
			"legacy_pod_cache on the clients of those names.",
	}, []string{"client", "caller"})
	callerReasons := prometheus.NewCounterVec(prometheus.CounterOpts{
		Subsystem: metricSubsystem, Name: "redis_caller_failure_reason_total",
		Help: "Redis operations of a named job that failed, by why, counted as redis_failure_reason_total is. The " +
			"diagnostics client's cells exist from startup, so a zero is a count.",
	}, []string{"client", "caller", "reason"})
	for _, caller := range redisfailure.Callers {
		callerOperations.WithLabelValues("diagnostics", caller)
		for _, reason := range redisfailure.Reasons {
			callerReasons.WithLabelValues("diagnostics", caller, reason)
		}
	}
	return redisCallMetrics{
		operations: operations,
		reasons:    reasons,
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "redis_command_total",
			Help: "Redis commands issued by this process by bounded command name and pipelining.",
		}, labels),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Subsystem: metricSubsystem, Name: "redis_command_duration_seconds",
			Help: "Redis round-trip duration. A pipelined batch is recorded once for the whole batch, under the " +
				"command of its first member. redis_script_duration_seconds reads a batch by the script it carries.",
			Buckets: redisDurationBuckets,
		}, labels),
		failures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "redis_command_failure_total",
			Help: "Redis commands that returned an error, excluding the empty-result signal. A NOSCRIPT reply to EVALSHA is counted here as the error reply it is, and is not a dependency failure: the client answers it with EVAL, and the fleet page keeps it apart as a script cache miss.",
		}, labels),
		callerOperations: callerOperations, callerReasons: callerReasons,
		callerDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Subsystem: metricSubsystem, Name: "redis_caller_duration_seconds",
			Help: "Redis round-trip duration by the job that made the call, one per call or pipeline batch, " +
				"including the wait for a connection. caller is a name of redis_caller_operation_total, other for a " +
				"name outside that list, or unnamed for a call whose context names no job, which is a ping and nothing " +
				"else, so the count of a client " +
				"sums to its redis_operation_total. Clients without the Redis hook are not read: the CLI's and the " +
				"instance registration's, and the lifecycle record's, so a zero there is not an absence of calls.",
			Buckets: redisDurationBuckets,
		}, []string{"client", "caller", "pipelined"}),
		scriptCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "redis_script_total",
			Help: "Lua script commands issued, one per command, pipeline members included. script is the name the " +
				"script is registered under (redisscript), other for one that is not, which should never be: " +
				"non-zero is a defect. Scripts with one text share one name. command is eval, evalsha or load " +
				"(SCRIPT LOAD). outcome is ok, noscript or error; a script refusing in its own reply (a stale fence) " +
				"has answered and is ok, the refusal is the caller's to count. Commands inside a script are not " +
				"seen here. Clients without the Redis hook are not read, as for redis_caller_duration_seconds.",
		}, []string{"script", "command", "pipelined", "outcome"}),
		scriptDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Subsystem: metricSubsystem, Name: "redis_script_duration_seconds",
			Help: "Redis round-trip duration by script, including the wait for a connection. A pipelined batch is " +
				"recorded once for the whole batch, under its first eval or evalsha member.",
			Buckets: redisDurationBuckets,
		}, []string{"script", "pipelined"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "redis_bytes_total",
			Help: "RESP bytes of the commands the server answered, by client, job, command and direction (sent or " +
				"received). A command with no reply (a pool timeout, a failed dial, a connection cut) counts nothing. " +
				"Worked out from the command rather than counted on the connection: connection setup and Sentinel " +
				"traffic are not in it, and a status and a bulk string nested in a script's reply read alike. Clients " +
				"without the Redis hook are not read, as for redis_caller_duration_seconds.",
		}, []string{"client", "caller", "command", "direction"}),
		scriptBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: metricSubsystem, Name: "redis_script_bytes_total",
			Help: "RESP bytes of the script commands the server answered, by script and direction, as redis_bytes_total " +
				"counts them. A SCRIPT LOAD's text is in its script's sent bytes.",
		}, []string{"script", "direction"}),
	}
}

func (m redisCallMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.calls, m.duration, m.failures, m.operations, m.reasons, m.callerOperations, m.callerReasons,
		m.callerDuration, m.scriptCalls, m.scriptDuration, m.bytes, m.scriptBytes}
}

// failureReason is why an operation failed, or "" when it did not. The
// empty-result signal is an answer, and a NOSCRIPT reply is a script cache
// miss the caller answers with EVAL; neither is the dependency failing.
func failureReason(err error) string {
	if err == nil || err == redis.Nil || noScriptReply(err) {
		return ""
	}
	return redisfailure.Reason(err)
}

// callFailureReason is failureReason for an operation made under ctx. A call
// issued with its caller's deadline already past failed on the caller's
// clock, whatever it says: the dialer and go-redis set every connection's
// deadline from ctx.Deadline(), so each dial fails at once, and asking each
// Sentinel that way go-redis gives up in the words of a Sentinel outage - an
// operation that never reached the network read as Sentinels down. It is
// named by the context: canceled for a cancelled caller, timeout otherwise,
// including the moment a deadline has passed and the context's timer has not
// yet fired, when ctx.Err() is still nil. A call that failed with time left
// keeps its own words, sentinel_unreachable included: a Sentinel that hangs
// past a caller's deadline shorter than the read timeout is an outage, not
// the caller's clock. What no rule tells apart: go-redis's pool, after
// PoolSize dial failures, answers new callers with the last dial error until
// a redial succeeds, on contexts that still have time - milliseconds while
// the Sentinels are well.
func callFailureReason(ctx context.Context, err error) string {
	reason := failureReason(err)
	if reason == "" {
		return reason
	}
	if start, ok := ctx.Value(redisCallStartKey{}).(redisCallStart); ok && start.spent {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return redisfailure.Reason(ctxErr)
		}
		return redisfailure.Timeout
	}
	return reason
}

// spentAtIssue says ctx gave its call no time: cancelled, or its deadline
// reached by the wall clock the dialer checks it against.
func spentAtIssue(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

func boundedRedisCommand(name string) string {
	name = strings.ToLower(name)
	if _, ok := redisCommandNames[name]; ok {
		return name
	}
	return "other"
}

func boundedRedisClient(name string) string {
	if _, ok := redisClientNames[name]; ok {
		return name
	}
	return "other"
}

// RedisCallHook records every command the runtime client issues. It is the
// only place that sees pipelined members individually, which matters because
// the shared Redis master is billed per command, not per round trip.
type RedisCallHook struct {
	metrics   redisCallMetrics
	client    string
	now       func() time.Time
	health    *redisClientHealthBook
	listeners *redisFailureListeners
}

// RedisHook returns the recorder's Redis instrumentation for one named client.
// A nil recorder yields nil so callers can wire it unconditionally.
func (r *Recorder) RedisHook(client string) *RedisCallHook {
	if r == nil {
		return nil
	}
	return &RedisCallHook{metrics: r.phaseTwo.redisCalls, client: boundedRedisClient(client), now: time.Now,
		health: r.phaseTwo.redisHealth, listeners: r.phaseTwo.redisFailureListeners}
}

// OnRedisCallerFailure hands listener each failed call made by a named
// caller (redisfailure.Callers) that had time to reach the store: its caller,
// its reason (redisfailure.Reasons) and when it failed. A call its caller
// cancelled, or issued with its deadline already past, is the caller's and
// not the store's, and is not handed over.
func (r *Recorder) OnRedisCallerFailure(listener func(caller, reason string, at time.Time)) {
	if r == nil || listener == nil {
		return
	}
	r.phaseTwo.redisFailureListeners.add(listener)
}

// redisFailureListeners are the OnRedisCallerFailure listeners every hook of
// one recorder hands its failures to.
type redisFailureListeners struct {
	mu        sync.RWMutex
	listeners []func(caller, reason string, at time.Time)
}

func (l *redisFailureListeners) add(listener func(caller, reason string, at time.Time)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.listeners = append(l.listeners, listener)
}

// hear hands one failure of a named caller to every listener, unless the
// caller cancelled it or issued it with no time left (spentAtIssue).
func (l *redisFailureListeners) hear(ctx context.Context, caller, reason string, at time.Time) {
	if l == nil || caller == "" || reason == redisfailure.Canceled {
		return
	}
	if start, ok := ctx.Value(redisCallStartKey{}).(redisCallStart); ok && start.spent {
		return
	}
	l.mu.RLock()
	listeners := l.listeners
	l.mu.RUnlock()
	for _, listener := range listeners {
		listener(caller, reason, at)
	}
}

// RedisClientHealth reads what the hooks have recorded for one client name.
// False for a name no hook has reported on yet, which is a different answer
// from a client that has never failed.
func (r *Recorder) RedisClientHealth(client string) (RedisClientHealth, bool) {
	if r == nil {
		return RedisClientHealth{}, false
	}
	return r.phaseTwo.redisHealth.read(boundedRedisClient(client))
}

type redisCallStartKey struct{}

// redisCallStart is when an operation was issued, whether its caller's
// context gave it no time then (spentAtIssue), and how much of the caller's
// deadline it had, when the context has one.
type redisCallStart struct {
	at        time.Time
	spent     bool
	left      time.Duration
	leftKnown bool
}

func (h *RedisCallHook) callStart(ctx context.Context) redisCallStart {
	start := redisCallStart{at: h.now(), spent: spentAtIssue(ctx)}
	if deadline, ok := ctx.Deadline(); ok {
		start.left, start.leftKnown = deadline.Sub(start.at), true
	}
	return start
}

func (h *RedisCallHook) BeforeProcess(ctx context.Context, _ redis.Cmder) (context.Context, error) {
	if h == nil {
		return ctx, nil
	}
	h.metrics.operations.WithLabelValues(h.client).Inc()
	return context.WithValue(ctx, redisCallStartKey{}, h.callStart(ctx)), nil
}

// mark is the CallError a failed operation carries up, nil for one that
// does not say the store failed: no error, a reason that is not the store
// not answering (redisfailure.StoreUnavailable), a call its caller issued
// with no time left, or an error already marked by a hook of this client.
// The mark is also handed to the attempt's redisfailure.Witness, for an
// attempt whose error will not carry it.
func (h *RedisCallHook) mark(ctx context.Context, err error, reason string, now time.Time) *redisfailure.CallError {
	if err == nil || !redisfailure.StoreUnavailable(reason) || redisfailure.CallErrorOf(err) != nil {
		return nil
	}
	start, ok := ctx.Value(redisCallStartKey{}).(redisCallStart)
	if !ok || start.spent {
		return nil
	}
	call := &redisfailure.CallError{Client: h.client, Caller: redisfailure.Caller(ctx), Reason: reason,
		Waited: now.Sub(start.at), Left: start.left, LeftKnown: start.leftKnown, Err: err}
	redisfailure.NoteWitnessed(ctx, call)
	return call
}

// AfterProcess counts the operation for its caller here rather than before:
// a client's hooks run in the order added, and a caller a later hook names
// (the bundle's per-job clones) is in the context only from then on.
//
// A failure that says the store did not answer comes back marked
// (redisfailure.CallError): go-redis gives the caller the error this returns,
// and sets it on the command.
func (h *RedisCallHook) AfterProcess(ctx context.Context, cmd redis.Cmder) error {
	if h == nil {
		return nil
	}
	// The one clock read of this operation, before anything else is worked
	// out, so what is worked out is not in the latency.
	now := h.now()
	elapsed, timed := callElapsed(ctx, now)
	h.callerOperation(ctx)
	command := cmd.Name()
	name := boundedRedisCommand(command)
	caller := callerLabel(ctx)
	h.record(ctx, name, "false", cmd.Err(), now, elapsed, timed)
	if timed {
		h.metrics.callerDuration.WithLabelValues(h.client, caller, "false").Observe(elapsed)
	}
	script, scriptCommand := h.account(cmd, command, name, caller, "false")
	if timed && script != "" && scriptCommand != redisscript.CommandLoad {
		h.metrics.scriptDuration.WithLabelValues(script, "false").Observe(elapsed)
	}
	if call := h.mark(ctx, cmd.Err(), callFailureReason(ctx, cmd.Err()), now); call != nil {
		return call
	}
	return nil
}

func (h *RedisCallHook) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	if h == nil {
		return ctx, nil
	}
	h.metrics.operations.WithLabelValues(h.client).Inc()
	return context.WithValue(ctx, redisCallStartKey{}, h.callStart(ctx)), nil
}

// AfterProcessPipeline counts every member of the batch, because the Redis
// server executes and is limited by each of them, and records the elapsed
// time once against the first member so the histogram keeps meaning
// "round trip" rather than "per command inside a batch".
//
// A batch the store did not answer comes back marked, as one call does: each
// member that failed so carries its redisfailure.CallError, and the batch
// returns the first. go-redis computed what Exec returns before this runs and
// replaces it with what this returns, setting it on every member without an
// error of its own; when the connection failed go-redis has already given
// every member one, so a member that had an answer keeps it. A batch with a
// member that did not fail returns nothing here, so no answered member is
// marked failed.
func (h *RedisCallHook) AfterProcessPipeline(ctx context.Context, cmds []redis.Cmder) error {
	if h == nil {
		return nil
	}
	now := h.now()
	elapsed, timed := callElapsed(ctx, now)
	h.callerOperation(ctx)
	caller := callerLabel(ctx)
	if timed {
		h.metrics.callerDuration.WithLabelValues(h.client, caller, "true").Observe(elapsed)
	}
	var failed error
	reason := ""
	scriptTimed := false
	for index, cmd := range cmds {
		command := cmd.Name()
		name := boundedRedisCommand(command)
		h.metrics.calls.WithLabelValues(h.client, name, "true").Inc()
		if err := cmd.Err(); err != nil && err != redis.Nil {
			h.metrics.failures.WithLabelValues(h.client, name, "true").Inc()
			if failed == nil {
				failed = err
			}
		}
		if reason == "" {
			reason = callFailureReason(ctx, cmd.Err())
		}
		if index == 0 && timed {
			h.metrics.duration.WithLabelValues(h.client, name, "true").Observe(elapsed)
		}
		script, scriptCommand := h.account(cmd, command, name, caller, "true")
		if timed && !scriptTimed && script != "" && scriptCommand != redisscript.CommandLoad {
			h.metrics.scriptDuration.WithLabelValues(script, "true").Observe(elapsed)
			scriptTimed = true
		}
	}
	if reason != "" {
		h.metrics.reasons.WithLabelValues(h.client, reason).Inc()
		h.callerFailure(ctx, reason, now)
	}
	h.health.note(h.client, now, failed)
	return h.markPipeline(ctx, cmds, now)
}

// markPipeline marks each member of a batch the store did not answer, and is
// the first mark when every member failed; nil otherwise.
func (h *RedisCallHook) markPipeline(ctx context.Context, cmds []redis.Cmder, now time.Time) error {
	var first *redisfailure.CallError
	everyFailed := true
	for _, cmd := range cmds {
		err := cmd.Err()
		if err == nil {
			everyFailed = false
			continue
		}
		if call := h.mark(ctx, err, callFailureReason(ctx, err), now); call != nil {
			cmd.SetErr(call)
			if first == nil {
				first = call
			}
		}
	}
	if first == nil || !everyFailed {
		return nil
	}
	return first
}

// account counts one command's script and bytes, and says which script it is,
// "" for a command that is not one. name is the command's bounded name.
func (h *RedisCallHook) account(cmd redis.Cmder, command, name, caller, pipelined string) (script, scriptCommand string) {
	err := cmd.Err()
	args := cmd.Args()
	script, scriptCommand, isScript := redisscript.Resolve(command, args)
	if isScript {
		h.metrics.scriptCalls.WithLabelValues(script, scriptCommand, pipelined, scriptOutcome(err)).Inc()
	}
	if gotReply(err) {
		sent, received := float64(sentBytes(args)), float64(receivedBytes(cmd, command))
		h.metrics.bytes.WithLabelValues(h.client, caller, name, redisBytesSent).Add(sent)
		h.metrics.bytes.WithLabelValues(h.client, caller, name, redisBytesReceived).Add(received)
		if isScript {
			h.metrics.scriptBytes.WithLabelValues(script, redisBytesSent).Add(sent)
			h.metrics.scriptBytes.WithLabelValues(script, redisBytesReceived).Add(received)
		}
	}
	return script, scriptCommand
}

func scriptOutcome(err error) string {
	switch {
	case err == nil || err == redis.Nil:
		return redisScriptOutcomeOK
	case noScriptReply(err):
		return redisScriptOutcomeNoScript
	}
	return redisScriptOutcomeError
}

func callerLabel(ctx context.Context) string {
	if caller := redisfailure.Caller(ctx); caller != "" {
		return caller
	}
	return redisCallerUnnamed
}

// callElapsed is the seconds since the operation was issued, false when its
// context does not say when that was.
func callElapsed(ctx context.Context, now time.Time) (float64, bool) {
	started, ok := ctx.Value(redisCallStartKey{}).(redisCallStart)
	if !ok {
		return 0, false
	}
	return now.Sub(started.at).Seconds(), true
}

// callerOperation and callerFailure count an operation, and its failure, for
// the job its context names; nothing for a call that names none.
func (h *RedisCallHook) callerOperation(ctx context.Context) {
	if caller := redisfailure.Caller(ctx); caller != "" {
		h.metrics.callerOperations.WithLabelValues(h.client, caller).Inc()
	}
}

func (h *RedisCallHook) callerFailure(ctx context.Context, reason string, now time.Time) {
	if caller := redisfailure.Caller(ctx); caller != "" {
		h.metrics.callerReasons.WithLabelValues(h.client, caller, reason).Inc()
		h.listeners.hear(ctx, caller, reason, now)
	}
}

func (h *RedisCallHook) record(ctx context.Context, name, pipelined string, err error, now time.Time, elapsed float64, timed bool) {
	h.metrics.calls.WithLabelValues(h.client, name, pipelined).Inc()
	if err != nil && err != redis.Nil {
		h.metrics.failures.WithLabelValues(h.client, name, pipelined).Inc()
	}
	if reason := callFailureReason(ctx, err); reason != "" {
		h.metrics.reasons.WithLabelValues(h.client, reason).Inc()
		h.callerFailure(ctx, reason, now)
	}
	h.health.note(h.client, now, err)
	if timed {
		h.metrics.duration.WithLabelValues(h.client, name, pipelined).Observe(elapsed)
	}
}
