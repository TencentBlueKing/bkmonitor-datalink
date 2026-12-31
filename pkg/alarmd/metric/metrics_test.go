// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/absentalerts"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/activecopy"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/cliauth"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/editclose"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/filterclose"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/historystore"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/lookback"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/memoryline"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/newopens"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/nodata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/obchannel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/openepisodes"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/ownership"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/platformsettings"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/progress"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimecrosscheck"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeruntime"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisscript"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scopeclose"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/segment"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sourceliveness"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/state"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/storecensus"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/strategycache"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/targetplan"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/tracing"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/viewstream"
)

// cgroupShapes are the files the memory gauges read, as a host of each kind
// has them: none outside a container, cgroup v1, cgroup v2. Every shape
// serves a container_memory_cgroup_info line whose version label says which.
var cgroupShapes = []struct {
	name, version string
	files         map[string]string
}{
	{"no cgroup", "unknown", map[string]string{}},
	{"cgroup v1", "v1", map[string]string{"/proc/self/cgroup": "11:memory:/kubepods/pod1/c1\n", "/sys/fs/cgroup/memory/memory.usage_in_bytes": "1\n"}},
	{"cgroup v2", "v2", map[string]string{"/proc/self/cgroup": "0::/kubepods/pod1/c1\n", "/sys/fs/cgroup/memory.current": "1\n"}},
}

// readingCgroup has the recorder's memory gauges read files instead of the
// host's.
func readingCgroup(recorder *Recorder, files map[string]string) {
	recorder.phaseTwo.processMemory.read = func(name string) ([]byte, error) {
		if body, ok := files[name]; ok {
			return []byte(body), nil
		}
		return nil, errors.New("not here")
	}
}

func TestRecorderUsesPrivateRegistries(t *testing.T) {
	for _, shape := range cgroupShapes {
		t.Run(shape.name, func(t *testing.T) {
			first := NewRecorder(BuildInfo{Version: "v1", Commit: "a", SchemaVersion: "none"})
			second := NewRecorder(BuildInfo{Version: "v2", Commit: "b", SchemaVersion: "none"})
			readingCgroup(first, shape.files)
			readingCgroup(second, shape.files)

			if first.Gatherer() == second.Gatherer() {
				t.Fatal("recorders unexpectedly share a registry")
			}
			// The fixture: the cgroup's version is served under the same
			// label name as the build's.
			if got := seriesLabels(t, second, "alarmd_container_memory_cgroup_info"); len(got) != 1 || got[0]["version"] != shape.version {
				t.Fatalf("fixture: cgroup info = %v, want one of version %s", got, shape.version)
			}
			// Each registry's build_info is its own build and only that; the
			// other recorder's build is in neither.
			if got := buildLabels(t, first); len(got) != 1 || got[0] != "v1/a" {
				t.Fatalf("first registry's build_info = %v, want only v1/a", got)
			}
			if got := buildLabels(t, second); len(got) != 1 || got[0] != "v2/b" {
				t.Fatalf("second registry's build_info = %v, want only v2/b", got)
			}
		})
	}
}

// buildLabels is each alarmd_build_info series the recorder serves, as
// version/commit. It reads that family alone: other families carry a version
// label too (container_memory_cgroup_info's is the cgroup's).
func buildLabels(t *testing.T, recorder *Recorder) []string {
	t.Helper()
	var builds []string
	for _, labels := range seriesLabels(t, recorder, "alarmd_build_info") {
		builds = append(builds, labels["version"]+"/"+labels["commit"])
	}
	return builds
}

// seriesLabels is the labels of each series of one family the recorder
// serves.
func seriesLabels(t *testing.T, recorder *Recorder, name string) []map[string]string {
	t.Helper()
	families, err := recorder.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var series []map[string]string
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, pair := range metric.Label {
				labels[pair.GetName()] = pair.GetValue()
			}
			series = append(series, labels)
		}
	}
	return series
}

func TestUnknownLabelValuesCollapseToOther(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	sensitive := "strategy-123 invalid URL https://internal.invalid"

	recorder.Observe(context.Background(), observability.Observation{
		Component: observability.Component(sensitive),
		Stage:     observability.Stage(sensitive),
		Result:    observability.Result(sensitive),
		ReasonCode: observability.ReasonCode(
			sensitive,
		),
	})

	got := scrape(t, recorder)
	if strings.Contains(got, sensitive) || strings.Contains(got, "strategy-123") || strings.Contains(got, "internal.invalid") {
		t.Fatalf("dynamic sensitive value leaked into metrics:\n%s", got)
	}
	if !strings.Contains(got, `_other`) {
		t.Fatalf("unknown labels were not collapsed to _other:\n%s", got)
	}
}

func TestObservationRejectsANegativeDuration(t *testing.T) {
	t.Parallel()

	recorder := NewRecorder(BuildInfo{})
	recorder.Observe(context.Background(), observability.Observation{
		Component: observability.ComponentRuntime,
		Stage:     observability.StageFleetSnapshotPublish,
		Result:    observability.ResultSuccess,
		Duration:  -time.Second,
	})
	got := scrape(t, recorder)
	if strings.Contains(got, "alarmd_observation_duration_seconds") {
		t.Fatalf("negative duration created a histogram:\n%s", got)
	}
}

func TestKnownM0ReasonMapsToBoundedMetricValue(t *testing.T) {
	t.Parallel()

	recorder := NewRecorder(BuildInfo{})
	recorder.Observe(context.Background(), observability.Observation{
		Component: observability.ComponentRuntime, Stage: observability.StageFleetSnapshotPublish,
		Result:     observability.ResultTerminal,
		ReasonCode: observability.ReasonCode(contract.ReasonRecordIdentityConflict),
	})
	got := scrape(t, recorder)
	if !strings.Contains(got, `reason_code="contract_deterministic"`) {
		t.Fatalf("known M0 reason was not mapped to the bounded metric value:\n%s", got)
	}
	// The observation's reason_code label carries the class; the exact word
	// stands only as slot_completed_reasons_total's own cell.
	if strings.Contains(got, `reason_code="`+contract.ReasonRecordIdentityConflict+`"`) {
		t.Fatalf("exact M0 reason leaked into metric labels:\n%s", got)
	}
}

// Every word a Slot's end can be counted under is a cell at zero from the
// start: the three words beside the catalogue and each catalogue code, none
// twice.
func TestEverySlotCompletedReasonIsACellFromTheStart(t *testing.T) {
	t.Parallel()

	recorder := NewRecorder(BuildInfo{})
	got := scrape(t, recorder)
	catalogue := contract.ReasonCatalogV2()
	want := append(append([]string(nil), slotReasonWords...), func() []string {
		codes := make([]string, 0, len(catalogue))
		for _, definition := range catalogue {
			codes = append(codes, definition.Code)
		}
		return codes
	}()...)
	seen := map[string]bool{}
	for _, word := range want {
		if seen[word] {
			t.Fatalf("slot_completed reason %q is both a standing word and a catalogue code", word)
		}
		seen[word] = true
		if line := `alarmd_slot_completed_reasons_total{reason="` + word + `"} 0`; !strings.Contains(got, line) {
			t.Errorf("scrape lacks %s", line)
		}
	}
	if len(want) != 137 || len(slotReasonCells()) != len(want) {
		t.Fatalf("slot_completed reason cells = %d (built %d), want 137: three words and the catalogue's 134",
			len(want), len(slotReasonCells()))
	}
}

func TestObservationsAreCountedByStageAndResult(t *testing.T) {
	t.Parallel()

	recorder := NewRecorder(BuildInfo{})
	for _, observation := range []observability.Observation{
		{
			Component: observability.ComponentRuntime,
			Stage:     observability.StageFleetSnapshotPublish,
			Result:    observability.ResultSuccess,
			Duration:  time.Second,
		},
		{
			Component: observability.ComponentResource,
			Stage:     observability.StageResourceHard,
			Result:    observability.ResultPaused,
		},
	} {
		recorder.Observe(context.Background(), observation)
	}
	got := scrape(t, recorder)
	for _, want := range []string{
		`result="success",stage="fleet_snapshot_publish"} 1`,
		`result="paused",stage="resource_hard"} 1`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("observation_total is missing %q:\n%s", want, got)
		}
	}
	// The same scrape covers the exported base families after Observe.
	wants := []string{
		"alarmd_build_info",
		"alarmd_observation_total",
		"alarmd_operation_total",
		"alarmd_observation_duration_seconds_bucket",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("metrics output does not contain %q", want)
		}
	}
}

func TestHistogramBucketsMatchPythonCompatibleContract(t *testing.T) {
	if got, want := observationDurationBuckets, []float64{0.005, 0.01, 0.05, 0.1, 1, 30}; !equalFloats(got, want) {
		t.Fatalf("observation duration buckets = %v, want %v", got, want)
	}
}

// metricFamilySeriesDevelopmentLimit is an initial development guard, not a
// runtime danger threshold.
const metricFamilySeriesDevelopmentLimit = 50000

func TestCustomMetricFamilySeriesDevelopmentLimits(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	bindBudgetSources(t, recorder)
	bindEverySource(t, recorder)
	populateAllCustomLabelCombinations(recorder)

	bounds := customMetricFamilySeriesUpperBounds()
	descriptors := customMetricDescriptorNames(t, recorder)
	for family, bound := range bounds {
		if bound <= 0 || bound > metricFamilySeriesDevelopmentLimit {
			t.Errorf("metric family %s theoretical maximum = %d, development limit = %d",
				family, bound, metricFamilySeriesDevelopmentLimit)
		}
		if !descriptors[family] {
			t.Errorf("metric family bound %s has no registered descriptor", family)
		}
	}
	for family := range descriptors {
		if _, ok := bounds[family]; !ok {
			t.Errorf("registered custom metric family %s has no series upper bound", family)
		}
	}
	for family, got := range countCustomSeriesByFamily(t, recorder) {
		if got > bounds[family] {
			t.Errorf("metric family %s registered series = %d, theoretical maximum = %d", family, got, bounds[family])
		}
	}

	for family, want := range map[string]int{
		// 9 generic stages x 12 results x (6 buckets, +Inf, sum, count):
		// skipped and recovered are results the code writes, so they are in
		// the bound; both are written on phase-two stages only, so no
		// generic cell is created for either.
		"alarmd_observation_duration_seconds": 972,
	} {
		if got := bounds[family]; got != want {
			t.Errorf("histogram family %s theoretical maximum = %d, want buckets/+Inf/sum/count total %d", family, got, want)
		}
	}
	for family, want := range map[string]int{
		"alarmd_worker_query_permits_held":         6,
		"alarmd_worker_query_permits_waiting":      3,
		"alarmd_worker_query_permit_seconds_total": 6,
		"alarmd_worker_query_permit_budget":        2,
		"alarmd_worker_query_admission_total":      20,
		"alarmd_query_downstream_distress_total":   8,
		// One series per alert level this build has no name for, plus "other"
		// for anything past the bound. The platform states its levels in
		// strategy configuration and today has three named ones, so this family
		// is empty in a healthy build and grows one series when it is not.
		"alarmd_unmapped_severity_total": 65,
		// Redis command names are the bounded redisCommandNames set plus
		// "other", each with pipelined true/false, for each named client plus
		// "other". The client dimension multiplies this family, which is the
		// price of being able to say which client the load belongs to; both
		// sets are closed, so the product stays a number rather than a risk.
		"alarmd_redis_command_total": (len(redisCommandNames) + 1) * 2 * (len(redisClientNames) + 1),
		"alarmd_redis_command_failure_total": (len(redisCommandNames) + 1) * 2 *
			(len(redisClientNames) + 1),
		// Reasons are a closed word set and the family does not carry the
		// command, so it stays one client by nine words.
		"alarmd_redis_failure_reason_total": (len(redisClientNames) + 1) * len(redisfailure.Reasons),
		"alarmd_redis_command_duration_seconds": (len(redisCommandNames) + 1) * 2 *
			(len(redisClientNames) + 1) * (12 + 1 + 2),
		// The script families are bounded by redisscript.MaxScripts plus
		// "other"; the caller ones by the closed caller list plus "other" and
		// "unnamed".
		"alarmd_redis_script_total":            66 * 3 * 2 * 3,
		"alarmd_redis_script_duration_seconds": 66 * 2 * (12 + 1 + 2),
		"alarmd_redis_script_bytes_total":      66 * 2,
		"alarmd_redis_caller_duration_seconds": (len(redisClientNames) + 1) * (len(redisfailure.Callers) + 2) * 2 * (12 + 1 + 2),
		"alarmd_redis_bytes_total":             (len(redisClientNames) + 1) * (len(redisfailure.Callers) + 2) * (len(redisCommandNames) + 1) * 2,
		"alarmd_lease_renewal_total":           4 * 14,
	} {
		if got := bounds[family]; got != want {
			t.Errorf("query permit metric family %s theoretical maximum = %d, want %d", family, got, want)
		}
	}
}

// Which families there are, with which labels, is METRICS.md's
// (TestTheMetricsReferenceIsTheRegistry). What the reference does not show is
// a constant label or a family outside alarmd's namespace, so none may exist.
func TestEveryFamilyIsAlarmdsAndCarriesNoConstantLabel(t *testing.T) {
	recorder := describedRecorder(t)
	descs := make(chan *prometheus.Desc, 64)
	go func() { recorder.registry.Describe(descs); close(descs) }()
	families := 0
	for desc := range descs {
		description := desc.String()
		name := metricNameFromDescriptor(description)
		if strings.HasPrefix(name, "go_") || strings.HasPrefix(name, "process_") {
			continue
		}
		if !strings.HasPrefix(name, metricSubsystem+"_") {
			t.Errorf("a family outside alarmd's namespace: %s", description)
			continue
		}
		families++
		if !strings.Contains(description, "constLabels: {}") {
			t.Errorf("%s carries a constant label: %s", name, description)
		}
	}
	if families == 0 {
		t.Fatal("the recorder described no alarmd family; the check read nothing")
	}
}

// bindEverySource binds each Bind method bindBudgetSources did not, as the
// reference test does (describedRecorder), but with a source that answers
// its zero value rather than panicking: a family a Bind method registers is
// counted against its bound once it is added, with no list to add it to.
func bindEverySource(t *testing.T, recorder *Recorder) {
	t.Helper()
	bound := map[string]bool{"BindCapacityLoad": true, "BindRetainedReservation": true, "BindSliceMemory": true,
		"BindQueryPermits": true}
	value := reflect.ValueOf(recorder)
	for i := 0; i < value.NumMethod(); i++ {
		method := value.Type().Method(i)
		if !strings.HasPrefix(method.Name, "Bind") || bound[method.Name] {
			continue
		}
		args := make([]reflect.Value, 0, method.Type.NumIn()-1)
		for in := 1; in < method.Type.NumIn(); in++ {
			param := method.Type.In(in)
			switch param.Kind() {
			case reflect.Func:
				args = append(args, reflect.MakeFunc(param, func([]reflect.Value) []reflect.Value {
					out := make([]reflect.Value, param.NumOut())
					for index := range out {
						out[index] = reflect.Zero(param.Out(index))
					}
					return out
				}))
			case reflect.Interface:
				t.Fatalf("%s takes a %s, which this test cannot make", method.Name, param)
			default:
				args = append(args, reflect.Zero(param))
			}
		}
		for _, out := range value.Method(i).Call(args) {
			if err, _ := out.Interface().(error); err != nil {
				t.Fatalf("%s: %v", method.Name, err)
			}
		}
	}
}

func bindBudgetSources(t *testing.T, recorder *Recorder) {
	t.Helper()
	if err := recorder.BindCapacityLoad(func() CapacityLoad { return fullCapacityLoad() }); err != nil {
		t.Fatalf("BindCapacityLoad() error = %v", err)
	}
	if err := recorder.BindRetainedReservation(func() uint64 { return 1 }); err != nil {
		t.Fatalf("BindRetainedReservation() error = %v", err)
	}
	if err := recorder.BindSliceMemory(func() SliceMemoryReading { return SliceMemoryReading{} }); err != nil {
		t.Fatalf("BindSliceMemory() error = %v", err)
	}
	if err := recorder.BindQueryPermits(func() QueryPermitOccupancy {
		return QueryPermitOccupancy{
			Inflight: map[string]int{"normal": 1}, Waiting: map[string]int{"normal": 1},
			HeldSeconds: map[string]float64{"normal": 1}, Budget: 1, RecoveryBudget: 1,
		}
	}); err != nil {
		t.Fatalf("BindQueryPermits() error = %v", err)
	}
}

func metricNameFromDescriptor(description string) string {
	const marker = `fqName: "`
	start := strings.Index(description, marker)
	if start < 0 {
		return ""
	}
	start += len(marker)
	end := strings.IndexByte(description[start:], '"')
	if end < 0 {
		return ""
	}
	return description[start : start+end]
}

func scrape(t *testing.T, recorder *Recorder) string {
	t.Helper()

	request := httptest.NewRequest("GET", "/metrics", nil)
	response := httptest.NewRecorder()
	promhttp.HandlerFor(recorder.Gatherer(), promhttp.HandlerOpts{}).ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatalf("metrics status = %d, want 200", response.Code)
	}
	return response.Body.String()
}

func equalFloats(left, right []float64) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func populateRedisScriptLabelCombinations(recorder *Recorder) {
	metrics := recorder.phaseTwo.redisCalls
	scripts := []string{redisscript.Other}
	for index := 0; index < redisscript.MaxScripts; index++ {
		scripts = append(scripts, fmt.Sprintf("script_%d", index))
	}
	for _, script := range scripts {
		for _, pipelined := range []string{"true", "false"} {
			metrics.scriptDuration.WithLabelValues(script, pipelined).Observe(0)
			for _, command := range []string{redisscript.CommandEval, redisscript.CommandEvalSHA, redisscript.CommandLoad} {
				for _, outcome := range []string{redisScriptOutcomeOK, redisScriptOutcomeNoScript, redisScriptOutcomeError} {
					metrics.scriptCalls.WithLabelValues(script, command, pipelined, outcome).Inc()
				}
			}
		}
		for _, direction := range []string{redisBytesSent, redisBytesReceived} {
			metrics.scriptBytes.WithLabelValues(script, direction).Inc()
		}
	}
	clients := []string{"other"}
	for client := range redisClientNames {
		clients = append(clients, client)
	}
	commands := []string{"other"}
	for command := range redisCommandNames {
		commands = append(commands, command)
	}
	callers := append([]string{"other", redisCallerUnnamed}, redisfailure.Callers...)
	for _, client := range clients {
		for _, caller := range callers {
			for _, pipelined := range []string{"true", "false"} {
				metrics.callerDuration.WithLabelValues(client, caller, pipelined).Observe(0)
			}
			for _, command := range commands {
				for _, direction := range []string{redisBytesSent, redisBytesReceived} {
					metrics.bytes.WithLabelValues(client, caller, command, direction).Inc()
				}
			}
		}
	}
}

func populateAllCustomLabelCombinations(recorder *Recorder) {
	populateRedisScriptLabelCombinations(recorder)
	for level := uint32(1); level <= 65; level++ {
		recorder.RecordUnmappedSeverity(level)
	}
	for filter := range admissionFilters {
		for result := range admissionResults {
			for reason := range admissionReasons {
				recorder.RecordSeriesAdmission(filter, result, reason)
			}
		}
	}
	recorder.SetCMDBTenantSource(func() []CMDBTenantReading {
		readings := make([]CMDBTenantReading, 0, MaxCMDBTenantSeries+20)
		for index := range cap(readings) {
			readings = append(readings, CMDBTenantReading{Tenant: fmt.Sprintf("tenant-%d", index), Degraded: index%4 != 0})
		}
		return readings
	})
	for reason := range cmdbIndexReasons {
		recorder.SetCMDBHostIndex(1, 1, 1, 1, reason != "none", reason)
	}
	for _, pair := range observability.AllMetricComponentStages() {
		for _, result := range observability.AllResults() {
			for _, reason := range observability.AllReasons(pair.Component) {
				recorder.Observe(context.Background(), observability.Observation{
					Component:  pair.Component,
					Stage:      pair.Stage,
					Result:     result,
					ReasonCode: metricInputReason(reason),
					Duration:   time.Second,
				})
			}
		}
	}
	for _, operation := range observability.AllMetricOperations() {
		for _, result := range observability.AllResults() {
			for _, reason := range observability.AllMetricReasons() {
				recorder.Observe(context.Background(), observability.Observation{
					Component: observability.ComponentResource, Stage: observability.StageResourceHard,
					Result: result, Operation: operation,
					ReasonCode: metricInputReason(reason),
				})
			}
		}
	}
}

func metricInputReason(metricReason observability.ReasonCode) observability.ReasonCode {
	switch metricReason {
	case observability.ReasonContractDeterministic:
		return observability.ReasonCode(contract.ReasonRecordInvalid)
	case observability.ReasonContractRetryable:
		return observability.ReasonCode(contract.ReasonKafkaUnavailable)
	case observability.ReasonContractCoverage:
		return observability.ReasonCode(contract.ReasonQueryPartial)
	default:
		return metricReason
	}
}

func customMetricFamilySeriesUpperBounds() map[string]int {
	fqName := func(name string) string {
		return prometheus.BuildFQName("", metricSubsystem, name)
	}
	histogramSeries := func(labelCombinations, explicitBuckets int) int {
		return labelCombinations * (explicitBuckets + 1 + 2) // explicit buckets, +Inf, sum and count
	}
	// Bounded command names plus "other", each with pipelined true and false,
	// for every named client plus "other". Both sets are closed, so the product
	// is a number rather than a risk.
	redisCommandSeries := (len(redisCommandNames) + 1) * 2 * (len(redisClientNames) + 1)
	metricReasonSeries := func(component observability.Component, result observability.Result) int {
		count := len(observability.AllReasons(component))
		if result != observability.ResultStarted && result != observability.ResultSuccess &&
			result != observability.ResultResumed {
			count-- // ReasonNone normalizes to internal_unknown for non-success results.
		}
		return count
	}
	metricReasonSets := func(component observability.Component) int {
		total := 0
		for _, result := range observability.AllResults() {
			total += metricReasonSeries(component, result)
		}
		return total
	}

	observationTotal := 0
	for _, pair := range observability.AllMetricComponentStages() {
		for _, result := range observability.AllResults() {
			observationTotal += metricReasonSeries(pair.Component, result)
		}
	}

	bounds := map[string]int{
		fqName("build_info"):          1,
		fqName("config_unknown_keys"): 1,

		fqName("observation_total"): observationTotal,
		fqName("operation_total"): len(observability.AllMetricOperations()) *
			metricReasonSets(observability.ComponentResource),
		fqName("observation_duration_seconds"): histogramSeries(
			len(observability.AllMetricComponentStages())*len(observability.AllResults()),
			len(observationDurationBuckets),
		),

		fqName("worker_work_total"):                            len(phaseTwoWorkKinds),
		fqName("worker_busy_seconds_total"):                    len(phaseTwoBusyStages),
		fqName("last_progress_timestamp_seconds"):              len(phaseTwoProgressKinds),
		fqName("capacity_transition_total"):                    len(phaseTwoBudgets) * len(phaseTwoCapacityResults),
		fqName("state_retained_share_approaching_slots_total"): 1,
		fqName("worker_input_slices_total"):                    3,
		fqName("worker_sliced_slots_total"):                    1,
		fqName("slot_apply_wait_seconds_total"):                1,
		fqName("slot_land_seconds_total"):                      1,
		fqName("slot_apply_overlap_seconds_total"):             1,
		fqName("worker_first_seen_candidates_total"):           len(observability.FirstSeenVerdicts),
		fqName("worker_pool_over_releases_total"):              len(observability.PoolOverReleaseKinds),
		fqName("worker_slice_read_ahead_total"):                len(observability.SliceReadAheadOutcomes),
		fqName("worker_series_not_evaluated_total"):            len(observability.SeriesNotEvaluatedFamilies),
		fqName("worker_slice_read_ahead_yields_total"):         len(observability.SliceReadAheadYieldPhases),
		fqName("slot_window_zero_bound_cuts_total"):            len(observability.WindowZeroBoundReasons),
		fqName("slot_window_accounting_clamped_slots_total"):   len(observability.WindowAccountingClamps),
		fqName("worker_input_slice_timeouts_total"):            len(observability.InputSliceTimeoutOutcomes) * len(observability.InputSliceTimeoutCauses),
		fqName("worker_input_slice_shapes_total"):              len(observability.InputSliceShapeOutcomes),
		fqName("worker_input_slice_consumers_total"):           len(observability.InputSliceConsumersFromSources),
		fqName("worker_no_data_stage_ahead_total"):             len(observability.NoDataStageAheadOutcomes),
		fqName("worker_no_data_groups_staged_ahead_total"):     1,
		fqName("worker_no_data_stage_ahead_differs_total"):     len(nodata.StagedDiffersReasons),
		fqName("state_write_reuse_total"):                      len(observability.AllStateWriteReuseClasses()) * len(observability.AllStateWriteReuseStored()),
		fqName("state_series_class_total"):                     len(observability.AllStateSeriesClasses()) * len(observability.AllStateSeriesKinds()),
		fqName("state_series_not_written_total"):               len(observability.AllStateNotWrittenReasons()),
		fqName("state_already_applied_total"):                  len(observability.AllStateAlreadyAppliedSites()) * len(observability.AllStateAlreadyAppliedKinds()),
		fqName("state_version_conflict_total"):                 len(observability.AllStateAlreadyAppliedSites()) * len(observability.AllStateVersionConflictKinds()),
		fqName("source_observation_total"):                     len(observability.AllSourceKinds()) * len(phaseTwoSourceResults) * len(observability.AllReasons(observability.ComponentControlPlane)),
		fqName("source_refresh_total"):                         len(observability.AllSourceRefreshStatuses()),
		fqName("source_compile_total"):                         len(sourceCompileResults),
		fqName("source_read_total"):                            len(observability.AllSourceReadOutcomes()),
		fqName("source_refresh_build_total"):                   len(observability.SourceRefreshBuilds),
		fqName("source_strategies_read_total"):                 1,
		fqName("source_change_signal_age_seconds"):             1,
		fqName("activation_failure_total"):                     len(observability.AllActivationFailureStages()) * len(observability.AllActivationFailureClasses()),
		fqName("worker_owned_query_groups"):                    1,
		fqName("ownership_transition_total"):                   len(phaseTwoOwnershipTransitions) * metricReasonSets(observability.ComponentOwnership),
		fqName("ownership_refusals_total"):                     len(ownershipRefusalSites) * len(ownership.RefusalReasons),
		fqName("capacity_budget"):                              len(phaseTwoBudgets) - 1,
		fqName("capacity_reserved"):                            1,
		fqName("worker_slice_memory_groups"):                   2,
		fqName("worker_slice_memory_entries"):                  3,
		fqName("ownership_assignment_sweeps_total"):            len(observability.AssignmentSweepTriggers) * 2,
		fqName("ownership_assignment_sweep_scan_pages_total"):  1,
		fqName("worker_slice_shape_leaves_max"):                1,
		fqName("state_segment_members_left_total"):             len(observability.AllStateSeriesKinds()),
		fqName("worker_slice_reads_in_flight"):                 histogramSeries(1, 5),
		fqName("worker_input_slice_timeout_deepening"):         histogramSeries(1, 10),
		fqName("worker_input_slice_values_total"):              len(observability.InputSliceValuesOutcomes) * len(observability.InputSliceValuesCuts),
		fqName("worker_input_slice_values_seconds"):            histogramSeries(1, 6),
		fqName("slot_windowed_total"):                          3,
		fqName("container_memory_limit_bytes"):                 len(capacitySources) + 1,
		fqName("container_cpu_cores"):                          len(capacitySources) + 1,
		fqName("container_memory_used_bytes"):                  1,
		fqName("container_cpu_throttled_seconds_total"):        1,
		fqName("worker_query_permits_held"):                    len(phaseTwoQueryPermitKinds),
		fqName("worker_query_permit_seconds_total"):            len(phaseTwoQueryPermitKinds),
		fqName("worker_query_permits_waiting"):                 len(phaseTwoReadyQueueKinds) + 1,
		fqName("worker_query_permit_budget"):                   len(phaseTwoReadyQueueKinds),
		fqName("worker_query_admission_total"):                 len(phaseTwoQueryInflightKinds) * len(phaseTwoQueryAdmissionResults),
		fqName("query_downstream_distress_total"):              len(access.DistressClasses) * 2,
		// Cached objects: version, activation, activation delta, catalog
		// index, timeline, timeline by revision, and the key segment memos;
		// four outcomes each. Only an object bounded by a derived budget
		// reports occupancy, which today is the timeline alone.
		fqName("control_cache_total"):        40,
		fqName("control_cache_entries"):      4,
		fqName("control_cache_bytes"):        4,
		fqName("control_cache_bytes_limit"):  4,
		fqName("heap_inuse_site_bytes"):      heapSiteTop,
		fqName("heap_inuse_site_objects"):    heapSiteTop,
		fqName("heap_inuse_profiled_bytes"):  1,
		fqName("heap_inuse_profile_records"): 1,
		fqName("heap_inuse_live_bytes"):      1,
		fqName("heap_inuse_reserved_bytes"):  2,
		fqName("control_cache_audit_total"):  4,
		fqName("legacy_pod_cache_total"):     3,
		// Filters and reasons are closed vocabularies in the recorder.
		fqName("series_admission_total"):                 len(admissionFilters) * len(admissionResults) * len(admissionReasons),
		fqName("admission_cmdb_address_differs_total"):   6,
		fqName("admission_cmdb_placed_by_host_id_total"): 2,
		// Levels 1..64 plus "other". Empty in a healthy build: the platform's
		// three levels all have names here, so a series appearing at all is the
		// signal.
		fqName("unmapped_severity_total"): 65,
		fqName("cmdb_host_index_hosts"):   1,
		// A bound source of more tenants than have series of their own.
		fqName("cmdb_tenant_index_degraded"):            MaxCMDBTenantSeries,
		fqName("cmdb_service_instance_index_instances"): 1,
		fqName("cmdb_index_business_mappings"):          len(CMDBBusinessMappings) * len(CMDBBusinessMappingStates),
		fqName("cmdb_index_records_refused"):            len(CMDBRefusedRecords),
		fqName("fleet_snapshot_bytes"):                  1,
		fqName("fleet_view_snapshot_loads_total"):       1,
		fqName("fleet_view_snapshot_bytes_total"):       1,
		fqName("fleet_summary_bytes"):                   1,
		fqName("fleet_view_summary_loads_total"):        1,
		fqName("fleet_view_summary_bytes_total"):        1,
		fqName("fleet_view_owned_loads_total"):          1,
		fqName("fleet_view_owned_bytes_total"):          1,
		fqName("retained_peak_census_groups"):           1,
		fqName("retained_peak_census_overflow"):         1,
		fqName("host_disable_monitor_states"):           1,
		fqName("cmdb_host_index_age_seconds"):           3,
		fqName("cmdb_host_index_publish_seconds"):       2,
		fqName("cmdb_host_index_degraded"):              len(cmdbIndexReasons),
		fqName("cmdb_host_index_reads_total"):           len(cmdbIndexReadResults),
		fqName("cmdb_host_index_read_reasons_total"):    len(cmdbIndexReadReasons),
		// Every combination is created at construction, so these are exact rather
		// than an upper bound: a series that has never happened still publishes a
		// zero, which is what lets "no violations" be told apart from "not wired".
		fqName("due_index_entries"):             1,
		fqName("due_index_prediction_total"):    len(dueIndexPredictionValues) * len(dueIndexPredictionValues),
		fqName("due_index_recomputed_total"):    len(dueIndexTriggers),
		fqName("due_index_version_check_total"): len(dueIndexVersionResults),
		fqName("due_index_horizon_seconds"):     histogramSeries(1, len(dueIndexHorizonBuckets)),
		fqName("dispatch_skipped_total"):        len(dispatchSkipReasons),
		fqName("schedule_objects"):              len(ScheduleObjectClasses),
		fqName("dispatch_crowded_out_total"):    len(dispatchCrowdedOutHolders),
		// Two clients at most: the control plane connection and, when it resolves
		// to a different endpoint, the runtime connection.
		// One unlabelled series; connection acquisitions minus it is the retries.
		fqName("redis_operation_total"):             len(redisClientNames) + 1,
		fqName("redis_pool_size"):                   2,
		fqName("redis_pool_connections"):            6,
		fqName("redis_pool_waits_total"):            6,
		fqName("redis_command_total"):               redisCommandSeries,
		fqName("redis_command_failure_total"):       redisCommandSeries,
		fqName("redis_failure_reason_total"):        (len(redisClientNames) + 1) * len(redisfailure.Reasons),
		fqName("redis_caller_operation_total"):      (len(redisClientNames) + 1) * (len(redisfailure.Callers) + 1),
		fqName("redis_caller_failure_reason_total"): (len(redisClientNames) + 1) * (len(redisfailure.Callers) + 1) * len(redisfailure.Reasons),
		fqName("redis_command_duration_seconds"):    histogramSeries(redisCommandSeries, 12),
		// Every registered script plus "other". The table is capped at
		// MaxScripts whatever a binary links, so these are numbers too. The
		// callers are the closed list plus "other" and "unnamed".
		fqName("redis_script_total"):            (redisscript.MaxScripts + 1) * 3 * 2 * 3,
		fqName("redis_script_duration_seconds"): histogramSeries((redisscript.MaxScripts+1)*2, 12),
		fqName("redis_script_bytes_total"):      (redisscript.MaxScripts + 1) * 2,
		fqName("redis_caller_duration_seconds"): histogramSeries((len(redisClientNames)+1)*(len(redisfailure.Callers)+2)*2, 12),
		fqName("redis_bytes_total"):             (len(redisClientNames) + 1) * (len(redisfailure.Callers) + 2) * (len(redisCommandNames) + 1) * 2,
		// Three leases, each with renewed, the refusal words and the failure
		// reasons: the cells a registration cannot reach are not created.
		fqName("lease_renewal_total"):                 4 * (1 + len(ownership.RefusalReasons) + len(redisfailure.Reasons)),
		fqName("short_period_slot_completions_total"): 56,
		// 11 codes UQ declares plus OTHER, times allowed/unavailable/other.
		fqName("access_response_status_total"): 36,
		// the flow: two label-free histograms (bounds, +Inf, sum, count; the
		// query duration has 10 bounds, the decision lag 15), six failure
		// reasons, one label-free counter
		fqName("access_query_duration_seconds"):     13,
		fqName("access_query_answer_bytes"):         histogramSeries(len(observability.PhysicalQueryOutcomes), 12),
		fqName("access_query_answer_series"):        histogramSeries(len(observability.PhysicalQueryOutcomes), len(QueryAnswerSeriesBuckets)),
		fqName("access_query_answer_records"):       histogramSeries(len(observability.PhysicalQueryOutcomes), 14),
		fqName("access_query_answer_seconds"):       histogramSeries(len(observability.PhysicalQueryOutcomes), len(QueryAnswerBuckets)),
		fqName("access_query_answer_phase_seconds"): histogramSeries(len(observability.PhysicalQueryOutcomes)*len(QueryAnswerPhases), len(QueryAnswerBuckets)),
		fqName("slot_decision_lag_seconds"):         18,
		fqName("access_query_failure_total"):        7,
		fqName("access_query_refusal_total"):        len(execution.QueryRefusals),
		// one series a reason, observability.PointDropReasons
		fqName("access_query_points_dropped_total"): len(observability.PointDropReasons),
		// one series a side, SharedFrameWaitSides
		fqName("access_shared_frame_wait_seconds_total"): len(SharedFrameWaitSides),
		fqName("access_query_request_end_total"):         len(observability.QueryRequestEndOutcomes),
		fqName("access_query_in_parts_total"):            3,
		fqName("access_query_parts_total"):               4,
		fqName("output_events_rejected_all_total"):       1,
		fqName("access_response_codec_total"):            3 * 3 * 4,
		// One per source answered through Elasticsearch terms.
		fqName("uq_answer_truncated_total"): 4,
		// attempt, no_attempt_reason, no_attempts, other.
		fqName("query_unavailable_attribution_total"): 16,
		fqName("query_cooldown_events_total"):         len(observability.QueryCooldownEvents) + 1,
		// Unlabelled, so one histogram: eleven buckets plus +Inf, sum and count.
		fqName("slot_readiness_slack_seconds"): histogramSeries(1, len(slotReadinessSlackBuckets)),
		// unified, mixed, none, OTHER.
		fqName("slot_readiness_boundary_total"): 4,
		// Every cohort and completion kind exists from construction.
		fqName("short_period_slot_execution_duration_seconds"): histogramSeries(len(observability.ShortPeriodCohorts)*len(observability.ShortPeriodCompletionKinds), len(shortPeriodBuckets)),
		fqName("short_period_slot_completion_lag_seconds"):     histogramSeries(len(observability.ShortPeriodCohorts)*len(observability.ShortPeriodCompletionKinds), len(shortPeriodBuckets)),
		fqName("run_one_return_total"):                         13,
		fqName("expired_range_total"):                          4,
		fqName("expired_slots_finalized_total"):                2,
		fqName("unfinished_slots_abandoned_total"):             1,
		fqName("share_refusal_gaps_total"):                     1,
		fqName("slot_gaps_total"):                              (len(observability.QueryFreeCompletionKinds) + 1) * (len(observability.QueryFreeCompletionCauses) + 1),
		fqName("execute_return_total"):                         6,
		fqName("progress_completed_total"):                     7,
		fqName("progress_completion_causes_total"):             2 * (len(observability.ProgressCompletionCauses) + 2) * observability.NormalizedReasonCount() * 2,
		fqName("scheduler_active_executions"):                  1,
		fqName("scheduler_ready_runners"):                      1,
		fqName("scheduler_delayed_runners"):                    1,
		fqName("query_permit_wait_seconds"):                    22,
		fqName("slot_operation_duration_seconds"):              55,
		fqName("active_qg_set_query_groups"):                   1,
		fqName("active_qg_set_object_bytes"):                   1,
		fqName("active_qg_set_redis_duration_seconds"):         histogramSeries(3*2, len(activeQGSetDurationBuckets)),
		fqName("schedule_cutover_payload_bytes"):               1,
		fqName("schedule_timeline_bytes_max"):                  1,
		fqName("schedule_timeline_bytes"):                      histogramSeries(1, len(scheduleTimelineBytesBuckets)),
		fqName("schedule_segments_pruned_total"):               1,
		// Every operation, waited or not, and cohort; the seconds by
		// operation and cohort.
		fqName("scheduler_execution_slot_waits_total"):        len(observability.ExecutionSlotWaitOperations) * 2 * len(dispatchTurnawayCohorts),
		fqName("scheduler_execution_slot_wait_seconds_total"): len(observability.ExecutionSlotWaitOperations) * len(dispatchTurnawayCohorts),
		// Every operation a slow attempt is counted under.
		fqName("slot_execute_slow_total"): len(observability.SlotExecuteSlowOperations),
		// Two fixed results each, and the two are separate metrics on purpose:
		// rotations and object-turns are different populations counted at
		// different rates, and one metric holding both invites a ratio between
		// a numerator and a denominator that do not describe the same thing.
		fqName("dispatch_rotation_total"): 2,
		fqName("dispatch_walk_total"):     4,
		// Two kinds of content and one count; the view is defined over the
		// owned set, so a Worker role always has a source and these are
		// always present, zeros for an idle Worker.
		fqName("local_view_object_bytes"): 2,
		fqName("local_view_query_groups"): 1,
		// The Leader's view stream: five stages, four ignore reasons, two
		// publication results, three message kinds, and four single gauges
		// or counters; all closed lists.
		fqName("view_stream_leading"):             1,
		fqName("view_revision"):                   1,
		fqName("view_stream_sessions"):            1,
		fqName("view_version_receivers"):          5,
		fqName("view_receipts_ignored_total"):     4,
		fqName("view_publications_total"):         2,
		fqName("view_messages_sent_total"):        3,
		fqName("view_stream_refusals_total"):      1,
		fqName("view_publish_failures_total"):     len(viewstream.PublishFailureReasons),
		fqName("view_publish_failing_seconds"):    1,
		fqName("view_stream_no_sessions_seconds"): 1,
		fqName("view_deltas_oversized_total"):     1,
		fqName("view_executed_query_groups"):      len(viewGateOutcomes),
		// settled, unsettled and failed, with the gate.
		fqName("view_gate_lease_renewal_total"): 3,
		// The Worker's side: closed failure and refusal words plus other.
		fqName("view_client_connected"):       1,
		fqName("view_installed_revision"):     1,
		fqName("view_objects_missing"):        1,
		fqName("view_install_total"):          len(viewClientInstallKinds) + 1,
		fqName("view_install_failure_total"):  len(viewClientInstallFailures) + 1,
		fqName("view_snapshot_request_total"): 1,
		// 015 R1: the snapshots a heartbeat ahead of the view asked for, and
		// how long ago the Leader was heard.
		fqName("view_heartbeat_version_ahead_total"): 1,
		fqName("control_view_heard_age_seconds"):     1,
		fqName("view_client_refusal_total"):          len(viewClientRefusals) + 1,
		fqName("view_client_connection_total"):       1,
		fqName("view_discovery_miss_total"):          len(viewClientDiscoveryMisses) + 1,
		// Audited dispatches only -- one Query Group per generation -- which is
		// why it is its own metric and not a cell on due_index_prediction_total,
		// whose four cells mix a sampled population with a full one.
		fqName("due_index_audit_overshoot_seconds"):       histogramSeries(2, len(dueIndexAuditOvershootBuckets)),
		fqName("schedule_prune_skipped_total"):            len(observability.SchedulePruneSkipReasons),
		fqName("schedule_cutover_query_groups_total"):     len(observability.ScheduleCutoverDecisions),
		fqName("schedule_cutover_read_hold_links_total"):  len(observability.ScheduleCutoverReadHoldLinks),
		fqName("fleet_overdue_episodes_total"):            len(fleet.OverdueHoldClasses),
		fqName("fleet_restore_unread_total"):              len(FleetRestoreUnreadReasons),
		fqName("schedule_cutover_timelines_read"):         1,
		fqName("schedule_cutover_first_duration_seconds"): 1,
		fqName("schedule_cutover_first_timelines_read"):   1,
		fqName("query_failure_total"):                     len(observability.QueryFailureStages) * len(observability.QueryFailureCategories),
		fqName("schedule_cutover_duration_seconds"):       histogramSeries(2, len(scheduleCutoverDurationBuckets)),
		// Two operations (write, renew) by three outcomes (written, present,
		// missing); two operations by two results for the duration.
		fqName("object_catalog_objects_total"): 2 * 3,
		fqName("catalog_renewals_total"):       4,
		// object, manifest.
		fqName("object_catalog_written_bytes_total"): 2,
		// One series per rollout position, all four always emitted so the
		// graph survives a cutover instead of a series vanishing at it.
		fqName("canonical_encoding_calls_total"):          3,
		fqName("canonical_encoding_records_shadow_total"): 2,
		fqName("canonical_encoder_divergences_total"):     4,
		fqName("canonical_encoder_checked_total"):         4,
		// Unlabelled: one count each.
		fqName("dataset_record_ids_kept_runs_total"):              1,
		fqName("dataset_record_ids_derived_outside_window_total"): 1,
		fqName("object_catalog_redis_duration_seconds"):           histogramSeries(2*2, len(activeQGSetDurationBuckets)),
		fqName("object_catalog_manifest_bytes"):                   1,
		// Kinds and results are closed vocabularies plus "other" for each.
		fqName("object_read_total"):           (len(observability.ObjectReadKinds) + 1) * (len(observability.ObjectReadResults) + 1),
		fqName("state_generation_skew_total"): len(observability.StateGenerationSkewKinds) + 1,
		// Every (scope, result) pair of the closed vocabulary, plus the one
		// the normalizer folds anything else into.
		fqName("state_generation_carry_total"): len(observability.StateCarryResults["plan"]) + len(observability.StateCarryResults["series"]) +
			len(observability.StateCarryResults["no_data_plan"]) + len(observability.StateCarryResults["no_data_load"]) + 1,
		fqName("undrained_draining_query_groups"):     1,
		fqName("draining_cursor_pruned_query_groups"): 1,
		fqName("rebalance_planned_moves"):             1,
		fqName("level_outcome_total"):                 3 + 3*len(observability.LevelOutcomeReasons()) + len(observability.RecoveryWithheldReasons),
		fqName("shard_unaware_ready_replicas"):        1,
		fqName("segment_skip_asked"):                  1,
		fqName("segment_skip_held"):                   1,
		fqName("segment_skip_unaware_ready_replicas"): 1,
		fqName("state_segment_renew_script_seconds"):  histogramSeries(1, len(segmentRenewScriptBuckets)),
		fqName("rebalance_gap"):                       1,
		fqName("dispatch_queue_turnaways_total"):      len(dispatchTurnawayOutcomes) * len(dispatchTurnawayCohorts),
		fqName("handover_drains_total"):               len(handoverDrainOutcomes()),
		fqName("handover_drain_seconds"):              histogramSeries(1, len(handoverDrainBuckets)),
		fqName("output_unapplied_total"):              len(ownership.RefusalReasons) + 1,
		fqName("executions_hung_total"):               len(observability.ExecutionHungOutcomes),
		fqName("control_tier_paused_total"):           len(ControlTierFunctions),
		fqName("assignment_moves_total"):              8,
		fqName("state_superseded_total"):              len(observability.AllStateSupersededSites()) * len(observability.StateSupersededOperations),
		fqName("rebalance_byte_overloaded_workers"):   1,
		fqName("rebalance_byte_most_loaded_share"):    1,
		// One series: the Levels a provable PARTIAL round wrote as a hole (016 B3b).
		fqName("realtime_partial_unavailable_levels_total"): 1,
		// One series a reason an early event closed with another (016 B5).
		fqName("realtime_early_event_mismatches_total"): len(observability.RealtimeEarlyMismatchReasons()),
		fqName("realtime_early_events_compared_total"):  len(observability.RealtimeEarlyComparedResults()),
		fqName("realtime_early_points_total"):           len(observability.RealtimeEarlyPointResults()),
		// One series: the batches those points were taken in (016 B5 section 10).
		fqName("realtime_early_batches_total"): 1,
		// One series a (result, cause) cell of an early point counted judge_failed or refused_no_lease (016 B5 section 9.5).
		fqName("realtime_early_failures_total"): len(observability.RealtimeEarlyFailureCells()),
		// One series a holding result, and one an outcome of a point, of the realtime input runtime (016 B6).
		fqName("realtime_holds_total"):         len(realtimeruntime.HoldResults()),
		fqName("realtime_points_total"):        len(realtimeruntime.PointOutcomes()),
		fqName("realtime_catchups_total"):      len(realtimeruntime.CatchUpResults()),
		fqName("realtime_coverage_gaps_total"): 1,
		// One series a way a realtime period closes, and one a reason a period is read PARTIAL by (016 B8).
		fqName("realtime_period_closes_total"):   len(realtimeperiod.ClosedByValues()),
		fqName("realtime_partial_periods_total"): len(realtimeperiod.PeriodPartialReasons()),
		// One histogram, and one series of clock skews, a path a realtime latency is counted on (016 B8).
		fqName("realtime_latency_seconds"):           histogramSeries(len(realtimeperiod.LatencyPaths()), len(realtimeLatencyBuckets)),
		fqName("realtime_latency_clock_skews_total"): len(realtimeperiod.LatencyPaths()),
		fqName("realtime_early_slot_reads_total"):    len(observability.RealtimeEarlySlotReadResults()),
		fqName("realtime_channel_reads_total"):       len(controlplane.RealtimeChannelReadResults()),
		// One series a refresh result of a topic's reader, and one a detail a realtime Slot is read refused by (016 B6).
		fqName("realtime_partition_refreshes_total"): len(realtimeruntime.RefreshResults()),
		fqName("realtime_salt_widened_total"):        len(realtimeruntime.SaltWidenReasons()),
		fqName("realtime_slots_refused_total"):       len(realtimeperiod.RefusalDetails()),
		fqName("realtime_vm_reads_total"):            len(realtimeperiod.VMReadTriggers()) * len(realtimeperiod.VMReadResults()),
		fqName("realtime_vm_read_failures_total"):    len(realtimeperiod.VMReadFailures()),
		fqName("realtime_identity_checks_total"):     len(realtimeperiod.IdentityResults()),
		fqName("realtime_route_switches_total"):      len(controlplane.RealtimeRouteDirections()),
		// One series a reason a realtime Query Group is split further by (016 B9 section 11, 3c).
		fqName("realtime_piece_splits_total"): len(controlplane.RealtimePieceSplitReasons()),
		// One series a result a Leader's read of the realtime groups' readings went by (016 B9 section 11, 3c).
		fqName("realtime_series_plan_reads_total"): len(controlplane.SeriesPlanReadResults()),
		// One series a kind and result a piece took up its sources by, and one a reason a Slot read what its group
		// consumed itself (016 B9 6.1).
		fqName("realtime_piece_inherited_total"):      len(observability.PieceInheritedKinds()) * len(observability.PieceInheritedResults()),
		fqName("realtime_piece_consumed_reads_total"): len(observability.PieceConsumedReadReasons()),
		// One series a result piece 0's round of its split went by, and one a result a piece read its split's watermark
		// by (016 B9 section 6.2, item 8).
		fqName("realtime_piece_no_data_cross_total"):       len(nodata.CrossPieceJudgeResults()),
		fqName("realtime_piece_cross_confirmations_total"): len(nodata.CrossPieceConfirmationResults()),
		fqName("realtime_piece_cross_behind_total"):        1,
		fqName("salt_switchover_reads_total"):              len(saltswitch.ReadResults()),
		fqName("salt_switchover_rounds_total"):             len(saltswitch.RoundResults()),
		fqName("source_strategies_removed_total"):          len(controlplane.StrategyRemovalCauses()),
		fqName("source_departed_mark_lookups_total"):       len(controlplane.DepartedMarkLookupResults()),
		fqName("rebalance_byte_unread_groups"):             1,
		fqName("placement_unfit_total"):                    1,
		fqName("state_series_held"):                        1,
		fqName("rebalance_paused_total"):                   1,
		fqName("control_read_round_trips_total"):           len(ControlReadKinds),
		fqName("control_read_keys_total"):                  len(ControlReadKinds),
		fqName("control_record_reads_total"):               len(observability.RecordReadReasons),
		fqName("control_record_cache_mismatch_total"):      len(observability.RecordFields),
		fqName("control_record_conflicts_total"):           2,
		fqName("control_read_duration_seconds"):            histogramSeries(len(ControlReadKinds), len(controlReadDurationBuckets)),
		fqName("assignment_index_stale_rounds"):            1,
		fqName("assignment_index_write_total"):             2,
		// Closed label sets, every series created at construction; see
		// control_facts.go.
		fqName("control_facts_read_total"):                len(controlFactNames),
		fqName("control_facts_unavailable_total"):         len(controlFactNames) * len(controlFactUnavailableReasons),
		fqName("control_facts_rebuilt_total"):             len(controlFactNames),
		fqName("control_health_facts_total"):              len(controlHealthStatuses),
		fqName("control_health_invalid_total"):            len(controlHealthInvalidFields),
		fqName("control_leader_transitions_total"):        len(controlLeaderTransitions),
		fqName("control_handback_watch_resets_total"):     len(ControlHandbackWatchResetReasons),
		fqName("trace_export"):                            len(fleet.TracingStates),
		fqName("trace_slots_total"):                       len(tracing.Decisions),
		fqName("trace_spans_dropped_total"):               len(tracing.DropReasons),
		fqName("startup_dependency_wait_total"):           len(StartupDependencies),
		fqName("activation_blocked_query_groups"):         len(ActivationBlockedReasons),
		fqName("activation_blocked_set_total"):            len(controlplane.BlockedSetAccountings),
		fqName("activation_timeline_reopened_total"):      1,
		fqName("activation_body_bytes"):                   1,
		fqName("live_query_reserve_seconds"):              1,
		fqName("slot_diverting_query_groups"):             1,
		fqName("output_unwritten_seconds"):                len(fleet.OutputUnwrittenCauses),
		fqName("fleet_round_memory_objects"):              len(fleet.RoundMemoryBuckets),
		fqName("fleet_round_memory_rounds"):               1,
		fqName("fleet_round_memory_bytes"):                1,
		fqName("fleet_round_memory_max_rounds"):           1,
		fqName("fleet_round_memory_window_sized_objects"): 1,
		fqName("fleet_round_memory_line_held_objects"):    1,
		fqName("target_group_groups"):                     len(TargetGroupStates),
		// The history store's windows and points, one series an outcome (017).
		fqName("history_store_settled_total"):    len(historystore.SettleOutcomes),
		fqName("history_store_points_total"):     len(historystore.PointOutcomes),
		fqName("history_store_rechecked_total"):  len(historystore.RecheckOutcomes),
		fqName("history_store_doubted_total"):    len(historystore.Doubts),
		fqName("history_store_queries"):          1,
		fqName("target_group_refresh_failed"):    1,
		fqName("loop_turn_age_seconds"):          len(LivenessLoops),
		fqName("loop_turn_duration_seconds"):     histogramSeries(len(LivenessLoops), len(loopTurnDurationBuckets)),
		fqName("executions_past_deadline"):       1,
		fqName("assignment_index_read_total"):    4,
		fqName("assignment_index_confirm_total"): 4,
		fqName("assignment_record_read_total"):   2,
		// Four outcomes without a refusal, plus a conflict for each refusal
		// OTHER included, each under every skip reason, and an applied skip
		// that threw away a Slot in flight under every reason: all created at
		// construction.
		fqName("schedule_cursor_advance_total"): (len(observability.CursorAdvanceStatuses) - 1 + len(observability.CursorRefusals) + 1) * len(execution.ForwardSkipReasons),
		// none, reason_not_reported and _other, and every word of the
		// contract catalogue, created at construction: none of the three is
		// a catalogue code, so the two lists add up.
		fqName("slot_completed_reasons_total"):    len(slotReasonWords) + len(contract.ReasonCatalogV2()),
		fqName("activation_held_query_groups"):    1,
		fqName("activation_held_age_seconds_max"): 1,
	}
	bounds[fqName("algorithm_evaluation_total")] = 25
	bounds[fqName("algorithm_input_total")] = 160
	bounds[fqName("trigger_recovery_beside_level_total")] = 3
	bounds[fqName("trigger_recovery_withheld_total")] = len(observability.RecoveryWithheldReasons)
	bounds[fqName("multi_detect_recovery_held_total")] = len(observability.MultiDetectHeldPositions)
	bounds[fqName("multi_detect_undecided_total")] = len(observability.MultiDetectUndecidedReasons)
	bounds[fqName("no_data_end_total")] = len(observability.NoDataEndOutcomes)
	bounds[fqName("source_liveness_checks_total")] = len(sourceliveness.Kinds) *
		(1 + len(sourceliveness.UnknownReasons) + len(sourceliveness.UnsupportedReasons))
	bounds[fqName("source_liveness_probe_deferred_total")] = 1
	bounds[fqName("realtime_crosschecks_total")] = len(realtimecrosscheck.Triggers()) * len(realtimecrosscheck.Results())
	bounds[fqName("realtime_channel_phase_reads_total")] = len(realtimecrosscheck.PhaseReads())
	// The realtime input readers' counts, one series a word of each closed set (016 section 8).
	bounds[fqName("realtime_messages_total")] = 2 * len(realtimeinput.DecoderNames())
	bounds[fqName("realtime_decode_fallbacks_total")] = len(realtimeinput.DecodeFailureReasons())
	bounds[fqName("realtime_decode_failing_topics")] = 1
	// The salt mode's readings, one series a word of each closed set (016 section 4).
	bounds[fqName("realtime_salt_groups")] = 1
	bounds[fqName("realtime_salt_held_groups")] = len(controlplane.RealtimeSaltHeldReasons())
	bounds[fqName("realtime_salt_entered_total")] = 1
	bounds[fqName("realtime_salt_left_total")] = len(controlplane.RealtimeSaltHeldReasons())
	bounds[fqName("realtime_salt_acks_writes_total")] = len(controlplane.RealtimeSaltAcksWriteResults())
	bounds[fqName("realtime_metric_fields_omitted_total")] = len(ownership.RealtimeMetricFieldsOmittedReasons())
	bounds[fqName("realtime_decode_failures_total")] = len(realtimeinput.DecoderNames()) * len(realtimeinput.DecodeFailureReasons())
	bounds[fqName("realtime_bad_points_total")] = len(realtimeinput.BadPointReasons())
	bounds[fqName("realtime_seeks_total")] = len(realtimeinput.SeekResults())
	bounds[fqName("realtime_partitions_closed_total")] = len(realtimeinput.PartitionClosedReasons())
	bounds[fqName("realtime_consumer_lag_messages")] = 1
	bounds[fqName("realtime_consumer_lag_seconds")] = 1
	bounds[fqName("realtime_crosscheck_reasks_total")] = len(realtimecrosscheck.ReaskResults())
	bounds[fqName("source_liveness_answers_evicted_total")] = 1
	bounds[fqName("source_liveness_held_evicted_total")] = 1
	bounds[fqName("source_liveness_check_seconds")] = histogramSeries(len(sourceliveness.Kinds), len(sourceLivenessBuckets))
	bounds[fqName("trigger_open_alert_gate_total")] = len(observability.OpenAlertGateOutcomes)
	bounds[fqName("effective_close_total")] = len(observability.EffectiveCloseOutcomes)
	bounds[fqName("active_copy_lookup_total")] = len(activecopy.Answers)
	bounds[fqName("active_copy_pass_total")] = len(activecopy.Outcomes)
	bounds[fqName("active_copy_entries")] = 2
	bounds[fqName("active_copy_link_unsupported")] = 1
	bounds[fqName("recovery_gate_source")] = len(activecopy.Gates)
	bounds[fqName("open_alert_record_total")] = len(activecopy.OwnOutcomes)
	bounds[fqName("open_alert_record_alerts")] = 2
	bounds[fqName("active_copy_misses_forgotten_total")] = 1
	bounds[fqName("active_copy_recoveries_held")] = 3
	bounds[fqName("active_copy_recovery_held_oldest_seconds")] = 1
	bounds[fqName("handover_ledger_total")] = len(observability.HandoverLedgerResults)
	bounds[fqName("lookback_handover_slots_total")] = len(lookback.HandoverSlotResults)
	bounds[fqName("lookback_handover_series_late_total")] = len(lookback.HandoverLateResults)
	bounds[fqName("lookback_restored_dedup_series_total")] = len(lookback.RestoredDedupSources)
	bounds[fqName("lease_short_total")] = len(execution.LeaseShortCauses())
	bounds[fqName("handover_ledger_open_alerts_total")] = len(handoverLedgerOwnDirections)
	// Every stage of the closed list, _other among them, written and limited.
	bounds[fqName("log_lines_total")] = 2 * len(observability.AllStages())
	bounds[fqName("observer_panics_total")] = len(observability.ObserverNames)
	bounds[fqName("absent_strategy_close_total")] = len(absentalerts.Outcomes)
	bounds[fqName("strategy_edit_close_total")] = len(editclose.Outcomes)
	bounds[fqName("state_cache_lookups_total")] = len(state.StateCacheLookupResults)
	bounds[fqName("state_cache_departures_total")] = len(state.StateCacheDepartureReasons) * len(state.StateCacheKinds)
	bounds[fqName("state_cache_restored_total")] = len(state.StateCacheRestoreCauses)
	bounds[fqName("state_cache_restore_declined_total")] = len(state.StateCacheDeclineReasons)
	// Every caller by both sources; every BeginSlot status; every reason a
	// begun Slot is not written down: all created at construction.
	bounds[fqName("progress_reads_total")] = len(progress.ProgressReadCallers) * len(progress.ProgressReadSources)
	bounds[fqName("slot_begin_total")] = len(execution.SlotBeginResults)
	bounds[fqName("slot_not_committed_total")] = len(execution.SlotNotCommittedReasons)
	bounds[fqName("progress_projection_superseded_total")] = len(progress.SupersededProjectionFields)
	bounds[fqName("progress_conflicts_total")] = len(progress.ProgressConflictOperations) * (len(execution.ProgressConflicts) + 1)
	bounds[fqName("progress_query_free_applied_total")] = len(progress.QueryFreeAppliedKinds)
	bounds[fqName("missed_rounds_total")] = len(execution.ReaskOutcomes)
	bounds[fqName("missed_round_reads_total")] = len(missedReadResults)
	bounds[fqName("missed_round_read_seconds_total")] = len(missedReadParts)
	bounds[fqName("missed_rounds_record_lost_total")] = 1
	bounds[fqName("dependency_failed_rounds_total")] = 1
	bounds[fqName("missed_rounds_without_input_total")] = 1
	bounds[fqName("ownership_local_check_total")] = len(ownership.OwnershipCheckCells())
	// The segment shadow: every outcome and event by every period class and
	// family, the outcomes in each round.
	families := len(observability.AllSegmentFamilies())
	bounds[fqName("state_segment_shadow_total")] = len(observability.AllSegmentShadowOutcomes()) * len(observability.AllSegmentPeriodClasses()) *
		len(observability.AllSegmentShadowRounds()) * families
	bounds[fqName("state_segment_sample_total")] = len(observability.AllSegmentPeriodClasses()) * families
	bounds[fqName("state_segment_degraded_total")] = len(observability.AllSegmentDegradations())
	bounds[fqName("state_segment_carry_total")] = len(observability.AllSegmentCarries())
	bounds[fqName("state_segment_shadow_members_total")] = len(observability.AllSegmentShadowEvents()) * len(observability.AllSegmentPeriodClasses()) * families
	bounds[fqName("state_segment_shadow_page_writes_total")] = len(observability.AllSegmentPeriodClasses())
	bounds[fqName("state_segment_shadow_page_bytes_total")] = len(observability.AllSegmentPeriodClasses())
	// A match written all the same by every gate, and the Plans' rounds by
	// every skip mode, each by every period class.
	bounds[fqName("state_segment_match_not_skipped_total")] = len(observability.AllSegmentNotSkippedGates()) * len(observability.AllSegmentPeriodClasses())
	bounds[fqName("state_segment_rounds_total")] = len(segment.SkipModes()) * len(observability.AllSegmentPeriodClasses()) * families
	// The page cache's plans, pages and bytes.
	bounds[fqName("worker_segment_shadow_memory")] = 3
	bounds[fqName("state_segment_shadow_skipped_total")] = len(observability.AllSegmentShadowSkips())
	bounds[fqName("state_segment_renewal_total")] = len(observability.AllSegmentRenewalResults())
	bounds[fqName("state_segment_skip_flag_ignored_total")] = len(observability.AllSegmentSkipIgnoredReasons())
	// The compute cost bands, a sum and a count each.
	bounds[fqName("worker_compute_cost")] = len(ComputeCostBands)
	bounds[fqName("worker_compute_cost_query_groups")] = len(ComputeCostBands)
	bounds[fqName("state_segment_read_total")] = 1 + len(segment.ReadReasons)
	bounds[fqName("state_segment_write_total")] = len(segment.WriteResults)
	bounds[fqName("state_segment_extend_total")] = len(segment.Extensions)
	bounds[fqName("state_segment_cache_drift_total")] = 1
	// Every wait outcome by every band; one sum.
	bounds[fqName("worker_slice_read_ahead_waits_total")] = len(observability.SliceReadAheadWaitOutcomes) * len(observability.SliceReadAheadWaitDurations)
	bounds[fqName("worker_slice_read_ahead_wait_seconds_total")] = 1
	bounds[fqName("worker_slice_read_ahead_waiting_seconds_total")] = 1
	bounds[fqName("state_cache_bytes")] = len(state.StateCacheKinds)
	bounds[fqName("state_cache_budget_bytes")] = 1
	bounds[fqName("state_cache_query_groups")] = 1
	bounds[fqName("state_cache_entries")] = len(state.StateCacheEntryKinds)
	bounds[fqName("state_cache_compact_slot_digests")] = 1
	bounds[fqName("state_cache_readback_inserted_total")] = len(state.StateCacheReadbackResults)
	bounds[fqName("state_cache_member_renewed_total")] = len(state.StateCacheMemberRenewalResults)
	bounds[fqName("state_cache_fallback_mget_total")] = len(state.StateCacheFallbackReasons)
	bounds[fqName("state_cache_compact_declined_total")] = len(state.StateCacheCompactDeclineReasons)
	bounds[fqName("state_cache_readback_verify_total")] = len(state.StateCacheVerifyResults)
	bounds[fqName("state_cache_sweeps_total")] = len(state.StateCacheSweepResults)
	bounds[fqName("state_cache_sweep_entries_total")] = 1
	bounds[fqName("state_cache_entry_cells")] = len(state.StateCacheCells())
	bounds[fqName("state_cache_entry_cell_bytes")] = len(state.StateCacheCells())
	bounds[fqName("state_redis_reads_total")] = len(state.StateReadPurposes)
	bounds[fqName("state_redis_read_keys_total")] = len(state.StateReadPurposes)
	bounds[fqName("state_witness_items")] = 1
	bounds[fqName("state_witness_bytes")] = 1
	// window_landed and attempt_ended.
	bounds[fqName("state_witness_released_total")] = 2
	bounds[fqName("state_witness_released_bytes_total")] = 2
	bounds[fqName("container_memory_cgroup_info")] = 1
	bounds[fqName("container_memory_v1_bytes")] = 5
	// cmd/alarmd noDataCloseOutcomes: eight words.
	bounds[fqName("no_data_close_requests_total")] = 8
	bounds[fqName("linkd_filter_close_total")] = len(filterclose.Outcomes)
	bounds[fqName("open_episode_record_total")] = len(openepisodes.Outcomes)
	bounds[fqName("open_episode_gate_total")] = len(openepisodes.GateOutcomes)
	bounds[fqName("new_opens_total")] = len(newopens.Outcomes)
	bounds[fqName("front_refused_total")] = len(obchannel.FrontRefusalCodes)
	bounds[fqName("process_resident_bytes")] = 1
	bounds[fqName("go_heap_idle_bytes")] = 1
	bounds[fqName("go_heap_released_bytes")] = 1
	bounds[fqName("container_memory_stat_bytes")] = len(cgroupMemoryKinds)
	// statm and memory_stat.
	bounds[fqName("process_memory_read_failed_total")] = 2
	bounds[fqName("strategy_scope_close_total")] = 11
	bounds[fqName("target_scope_close_total")] = len(scopeclose.Outcomes)
	bounds[fqName("absent_strategy_round_total")] = len(absentalerts.Triggers) * len(absentalerts.Refusals)
	bounds[fqName("absent_strategy_difference")] = len(differenceSides)
	// covered and short.
	bounds[fqName("fleet_tracker_dropped_total")] = len(fleet.TrackerDroppedKinds)
	bounds[fqName("effective_time_refresh_total")] = len(strategycache.EffectiveTimeRefreshResults)
	bounds[fqName("activation_rebuild_total")] = len(controlplane.ActivationRebuildOutcomes)
	bounds[fqName("activation_rebuild_unread_query_groups_total")] = len(controlplane.SkippedTimelineReasons)
	bounds[fqName("timeline_repairs_total")] = len(controlplane.TimelineRepairOutcomes)
	bounds[fqName("activation_timelines_skipped_total")] = len(controlplane.SkippedTimelineReasons)
	bounds[fqName("timeline_unreadable_reports_total")] = 1
	bounds[fqName("activation_header_rebuild_total")] = len(controlplane.ActivationHeaderRebuildOutcomes)
	bounds[fqName("activation_renewal_conflict_total")] = len(controlplane.ActivationRenewalConflicts)
	bounds[fqName("control_source_refresh_total")] = len(controlplane.SourceRefreshExits)
	bounds[fqName("catalog_strategy_returned_after_removal_total")] = 1
	bounds[fqName("leader_forward_duration_seconds")] = histogramSeries(len(LeaderForwardRoutes)*len(LeaderForwardResults), len(leaderForwardBuckets))
	bounds[fqName("apm_app_carried_responses_total")] = len(APMCarriedTables) * len(APMCarriedOutcomes)
	bounds[fqName("apm_app_carried_response_bytes")] = histogramSeries(len(APMCarriedTables), 10)
	bounds[fqName("control_source_mode")] = len(observability.ControlSourceRoles)*len(observability.ControlSourceModes) + 1
	bounds[fqName("control_source_last_success_age_seconds")] = 1
	bounds[fqName("leader_rounds_total")] = 2
	bounds[fqName("query_cooldown_saves_total")] = len(QueryCooldownSaveResults)
	bounds[fqName("fleet_control_facts_writes_total")] = len(ControlFactsWriteResults)
	bounds[fqName("fleet_plan_carries_reads_total")] = len(PlanCarriesReadResults)
	bounds[fqName("fleet_plan_segments_reads_total")] = len(PlanCarriesReadResults)
	bounds[fqName("linkd_filter_close_request_seconds")] = histogramSeries(2*len(filterclose.RequestResults), len(linkdFilterCloseRequestBuckets))
	bounds[fqName("query_cooldown_loads_total")] = len(QueryCooldownLoadResults)
	bounds[fqName("event_business_attribution_total")] = len(contract.BusinessAttributionSources)
	bounds[fqName("event_detection_snapshots_total")] = len(DetectionSnapshotResults)
	bounds[fqName("event_detection_snapshot_ref_states_total")] = len(DetectionSnapshotStates)
	bounds[fqName("diagnostic_redis_failures_total")] = len(DiagnosticRedisClients) * len(redisfailure.Reasons)
	bounds[fqName("diagnostic_redis_dial_retries_total")] = len(DiagnosticRedisClients) * len(redisfailure.Reasons)
	bounds[fqName("leader_round_stage_seconds_total")] = len(fleet.LeaderRoundStages) + 1
	for name, n := range lookbackSeriesUpperBounds() {
		bounds[fqName(name)] = n
	}
	// Five states; three operations by two results.
	// Eight SRE execution, management, Secret- and ConfigMap-read and image-change operations by six results.
	bounds[fqName("sre_actions_total")] = 48
	// Seven final states of an image change; one gauge.
	bounds[fqName("sre_rollouts_total")] = 7
	bounds[fqName("sre_rollouts_watched")] = 1
	bounds[fqName("sre_receipts_write_total")] = 2
	// cliauth.Counts, bound at wiring.
	bounds[fqName("cli_auth_total")] = len(cliauth.Counts)
	bounds[fqName("cli_roster_applied_timestamp_seconds")] = 1
	// Every Console operation by every failure class.
	bounds[fqName("control_source_retained_stale_revisions_total")] = 1
	bounds[fqName("control_source_last_good_identity_changed_total")] = 1
	// The supported data sources, plus other for one the compiler started
	// accepting without being named, plus mixed for a Query Group that reads
	// several. Bounded by that list and not by any strategy document, which
	// is why the label is the source and not the combination.
	bounds[fqName("catalog_query_groups")] = len(controlplane.SupportedSourceSemantics) + 2
	bounds[fqName("catalog_plans")] = len(controlplane.SupportedSourceSemantics) + 2
	// Every disposition, plus other for one added without being listed.
	bounds[fqName("catalog_objects")] = len(controlplane.CatalogDispositions) + 1
	// Every disposition but ACCEPTED, which is not withheld, against every
	// reason this package can attach. The reason half is not a list to keep in
	// step: controlplane's own test counts the reason-shaped literals in its
	// source and fails when they pass the headroom this number is built from,
	// so the bound is wrong only if that test is also red.
	bounds[fqName("catalog_withheld_objects")] = len(controlplane.CatalogDispositions) * catalogReasonHeadroom
	bounds[fqName("catalog_noted_objects")] = catalogReasonHeadroom
	// Every source an accepted no-data Plan can declare. There is no other
	// bucket: a source outside the list cannot be produced, because the same
	// list is what the classification returns.
	bounds[fqName("catalog_no_data_plans")] = len(controlplane.NoDataRosterSources)
	bounds[fqName("catalog_plans_by_wire_format")] = len(observability.WireFormats)
	bounds[fqName("output_events_by_wire_format_total")] = len(observability.WireFormats)
	bounds[fqName("output_events_without_message_total")] = len(observability.WireFormats) * len(observability.OutputEventKinds)
	bounds[fqName("output_events_by_kind_total")] = len(observability.WireFormats) * len(observability.OutputEventKinds)
	// One strategy label per rule for each of the first OutputRejectedStrategyLabels
	// strategies, plus _other.
	bounds[fqName("output_events_rejected_total")] = len(observability.OutputRejectRules) * (OutputRejectedStrategyLabels + 1)
	bounds[fqName("output_events_rejected_strategies_overflow_total")] = 1
	// One cell per rule normalize can refuse a coverage fact set under; the
	// label is filled from the same closed list and every cell is created at
	// startup, so a zero is "has not occurred", not "never written".
	bounds[fqName("history_coverage_rejected_total")] = len(observability.CoverageRejectionRules)
	bounds[fqName("history_coverage_unsummarised_total")] = 2
	// The four outcomes a no-data Plan can land on, and no more: the label is
	// filled from the same list the evaluation publishes, and all four are
	// created at startup so a zero on the one that never resolves on its own
	// can be told from a label nothing ever wrote.
	bounds[fqName("worker_no_data_slot_plans_total")] = len(nodata.SlotOutcomes)
	bounds[fqName("worker_no_data_absences_total")] = len(observability.NoDataAbsenceOutcomes)
	bounds[fqName("worker_no_data_manual_close_dropped_total")] = 1
	bounds[fqName("worker_no_data_manual_close_read_failures_total")] = len(noDataManualCloseReadSites)
	bounds[fqName("target_plan_resolution_total")] = len(targetplan.ResolutionStates)
	// Four kinds by four states by the closed reasons; cells are created on
	// observation because most triples cannot happen.
	bounds[fqName("target_selector_resolutions_total")] = 4 * len(targetplan.SelectorStates) * len(targetplan.SelectorReasons)
	bounds[fqName("target_excluded_absent_members_total")] = 1
	// Every outcome but EVALUATED: a Plan that evaluated has not stalled, so
	// that pair cannot happen and a label for it would be a zero that means
	// nothing rather than one that means "nothing has stopped".
	bounds[fqName("worker_no_data_persistent_skips_total")] = len(nodata.SlotOutcomes) - 1
	// One per shape a deterministic refusal takes, and no more: the pair is
	// written only from the list execution publishes, and the store's own test
	// keeps that list equal to what the store can produce.
	bounds[fqName("worker_no_data_memory_refusals_total")] = len(execution.NoDataRefusals)
	// One per outcome the store can return that is not a deterministic
	// refusal, and no more: the label is written only from the list execution
	// publishes.
	bounds[fqName("worker_no_data_memory_writes_total")] = len(execution.NoDataWriteOutcomes)
	bounds[fqName("query_free_completion_total")] =
		len(execution.QueryFreeCompletionKinds) * len(execution.ExecutionEvidenceReadings)
	// Success and degraded; the write either landed or it did not.
	bounds[fqName("execution_evidence_written_total")] = 2
	bounds[fqName("worker_no_data_memory_reads_total")] = len(execution.NoDataRepresentations)
	// One success shape and one per reason a renewal can fail with. The reasons
	// are the two the store maps its errors onto, so the bound is the shape of
	// that mapping rather than a number chosen to fit.
	bounds[fqName("worker_no_data_memory_renewals_total")] = 3
	// One per outcome a renewal can have, and no more: the label is written
	// only from the list execution publishes, and two of the four are read as
	// zeros -- missing staying at zero is the mechanism having closed the
	// silent loss, renewed staying at zero is it never having run -- so all
	// four exist from startup.
	bounds[fqName("worker_frozen_state_renewals_total")] = len(execution.FrozenRenewalOutcomes)
	// One per stage of the census and no more. All three are created at
	// startup: a replica with nothing due and a replica reporting nothing at
	// all read identically otherwise, which is the reading this family was
	// added to end.
	bounds[fqName("worker_frozen_state_census_total")] = 3
	// One per reason a Slot lets an answered series go, created at startup.
	bounds[fqName("input_series_discarded_total")] = 1
	// Every held status against every reason this build can put on a scope
	// plus the catch-all, against every place the count can stand. All three
	// come from published lists, so a value added to any of them moves this
	// bound with it rather than leaving a series outside it.
	bounds[fqName("worker_gap_guard_scope_rounds_total")] = len(execution.GapScopeStatuses) *
		(len(contract.GapScopeReasons()) + 1) * len(contract.GapScopeProgressValues)
	// One series: a count, unlabelled. Its whole job is to be read against
	// the outcome family, which carries the breakdown.
	bounds[fqName("worker_no_data_plans_seen_total")] = 1
	// One per hop between the leader's Catalog and the Slot, and no more:
	// the label is written only from the list observability publishes.
	bounds[fqName("no_data_plans_by_hop_total")] = len(observability.NoDataHops)
	// One per state a Segment can be in against the latest publication, and
	// no more: the label is written only from the list controlplane publishes.
	bounds[fqName("segment_content_freshness_total")] = len(controlplane.SegmentContentStates)
	bounds[fqName("access_inplace_readiness_waits_total")] = len(observability.InPlaceWaitBuckets)
	bounds[fqName("access_inplace_held_input_bytes")] = histogramSeries(1, len(inPlaceHeldInputBytesBuckets))
	// Every reason under failure, and one success. Success carries no reason
	// because there is nothing to explain; the label is empty there.
	bounds[fqName("schedule_cutover_total")] = len(controlplane.CutoverReasons) + 1
	// One per reason a replay can be given up on, and no more: the label is
	// written only from the list observability publishes, and the scheduler's
	// typed constants are held to that list by a test of its own.
	bounds[fqName("replay_expired_total")] = len(observability.ReplayExpiryReasons)
	bounds[fqName("replay_takeover_slots_total")] = len(observability.ReplayTakeoverOutcomes)
	// Each query-free kind and cause, and other for each: the labels are
	// written only from the two lists observability publishes.
	bounds[fqName("slot_gaps_total")] = (len(observability.QueryFreeCompletionKinds) + 1) * (len(observability.QueryFreeCompletionCauses) + 1)
	bounds[fqName("slot_diversions_total")] = len(observability.SlotDiversionReasons)
	// One per word the range gate can put on a round, applied included, and
	// no more: the label is written from the facts after normalization, which
	// folds any other word to unexplained.
	bounds[fqName("range_gate_total")] = len(observability.RangeGateOutcomes)
	bounds[fqName("state_preflight_total")] = len(observability.StatePreflightResults) * len(observability.StatePreflightReasons)
	bounds[fqName("state_admission_total")] = len(observability.StateAdmissionResults) * len(observability.StateAdmissionReasons)
	// One series per blocking wait a Slot attempt can be in, and no more: the
	// label is written only from the list observability publishes, and the
	// three call sites pass those constants.
	bounds[fqName("slot_wait_duration_seconds")] = histogramSeries(len(observability.SlotWaits), len(slotWaitBuckets))
	// Named or dropped, and no third thing: each changed object goes to one
	// of the two, both are created at startup, and the label is written only
	// from the two constants this package owns.
	bounds[fqName("control_source_withheld_lines_total")] = len(sourceWithheldLineResults)
	// One series: a count, unlabelled. There is nothing to break it down by --
	// the process either remembers the key lives it is being asked about or it
	// does not, and the whole reading is that the number never moves.
	bounds[fqName("state_renewal_gate_resets_total")] = 1
	// One series: a count, unlabelled. It stays unlabelled on purpose -- the
	// interval would be the natural label and it is user input, so labelling
	// it would put an open set on a family whose whole job is to be a steady
	// zero someone can alarm on.
	bounds[fqName("catalog_inert_plans")] = 1
	bounds[fqName("catalog_required_history_points")] = 1
	bounds[fqName("catalog_retained_history_points")] = 1
	// window and recovery: the two ways a paying Level can be shaped.
	bounds[fqName("catalog_levels_with_retention_slack")] = 2
	bounds[fqName("catalog_global_strategies")] = len(controlplane.GlobalOutcomes)
	// Every refusal word against every label GlobalQuerySource can return:
	// the supported source semantics, other, mixed and promql.
	bounds[fqName("catalog_global_strategies_unsupported")] = len(controlplane.GlobalBusinessRefusalWords) *
		(len(controlplane.SupportedSourceSemantics) + 3)
	bounds[fqName("level_abnormal_total")] = 2
	bounds[fqName("platform_settings_mode")] = len(platformsettings.Modes) + 1
	bounds[fqName("platform_settings_authoritative_age_seconds")] = 1
	bounds[fqName("platform_settings_refresh_total")] = 2
	bounds[fqName("platform_settings_unavailable_total")] = len(platformsettings.UnavailableReasons)
	bounds[fqName("platform_settings_change_total")] = len(platformsettings.Fields)
	bounds[fqName("platform_settings_read_retry_total")] = 1

	// The fleet judgment (fleet.go). Every labelled family is fed through a
	// closed fleet set or a literal list in the producer, so each bound is
	// that set's size.
	//
	// One health series a scrape, its value one of fleet.Healths.
	bounds[fqName("fleet_health")] = len(fleet.Healths)
	// expected, covered, determined and unknown, written out in Collect.
	bounds[fqName("fleet_objects")] = 4
	// healthy, anomalous, demoted, undecidable, by_design and unknown,
	// written out in Collect.
	bounds[fqName("fleet_partition_objects")] = 6
	bounds[fqName("fleet_query_cooldown_objects")] = 1
	bounds[fqName("fleet_stalled_objects")] = 1
	bounds[fqName("fleet_handover_objects")] = 1
	// acked, lagging and unknown: the producer's literal list.
	bounds[fqName("fleet_workers")] = 3
	// fleet.MetricGapKind folds a kind not of fleet.MetricGapKinds into OTHER.
	bounds[fqName("fleet_gaps")] = len(fleet.MetricGapKinds) + 1
	// fleet.MetricKind folds an unknown kind into OTHER.
	bounds[fqName("fleet_anomalies")] = len(fleet.AnomalyKinds) + 1
	bounds[fqName("fleet_anomaly_oldest_age_seconds")] = len(fleet.AnomalyKinds) + 1
	// fleet.MetricFailureCategory returns a member of the closed category
	// list, folding an unknown one into its other.
	bounds[fqName("fleet_failures")] = len(observability.QueryFailureCategories)
	bounds[fqName("fleet_checks")] = len(fleet.Checks())
	bounds[fqName("fleet_degradations")] = len(fleet.DegradationKinds)
	// Every loss kind plus GRACE_UNKNOWN.
	bounds[fqName("fleet_losses")] = len(fleet.Losses) + 1
	bounds[fqName("fleet_running_strategies")] = len(fleet.StateWords)

	// The observation memory line (observation_memory.go): two unlabelled
	// gauges, and one series a consumer for each by-consumer family.
	bounds[fqName("observation_memory_headroom_bytes")] = 1
	bounds[fqName("observation_memory_held_bytes")] = 1
	bounds[fqName("observation_memory_refused_total")] = len(memoryline.Consumers)
	bounds[fqName("observation_memory_admitted_bytes_total")] = len(memoryline.Consumers)
	bounds[fqName("observation_memory_over_total")] = len(memoryline.Consumers)
	// One series a reserved budget: memoryline.Line.Reserve reserves only
	// the names of memoryline.Budgets.
	bounds[fqName("observation_memory_budget_size_bytes")] = len(memoryline.Budgets)
	bounds[fqName("observation_memory_budget_held_bytes")] = len(memoryline.Budgets)

	// The store census (store_census.go): a store is named by the client
	// label its operations are counted under, a member of the closed client
	// set, and a census names at most storecensus.MaxFamilies families.
	bounds[fqName("store_census_keys")] = len(redisClientNames)
	bounds[fqName("store_census_exact")] = len(redisClientNames)
	bounds[fqName("store_census_timestamp_seconds")] = len(redisClientNames)
	bounds[fqName("store_census_family_keys")] = len(redisClientNames) * storecensus.MaxFamilies
	bounds[fqName("store_census_family_bytes")] = len(redisClientNames) * storecensus.MaxFamilies
	bounds[fqName("store_census_family_samples")] = len(redisClientNames) * storecensus.MaxFamilies

	// The object cache's decoded reading (decoded_objects.go): last and max,
	// written out in Collect, and one unlabelled counter.
	bounds[fqName("object_cache_decoded_ratio")] = 2
	bounds[fqName("object_cache_decoded_samples_total")] = 1
	return bounds
}

func customMetricDescriptorNames(t *testing.T, recorder *Recorder) map[string]bool {
	t.Helper()
	descriptors := make(chan *prometheus.Desc)
	go func() {
		recorder.registry.Describe(descriptors)
		close(descriptors)
	}()
	names := make(map[string]bool)
	for descriptor := range descriptors {
		name := metricNameFromDescriptor(descriptor.String())
		if strings.HasPrefix(name, "alarmd_") {
			names[name] = true
		}
	}
	return names
}

func countCustomSeriesByFamily(t *testing.T, recorder *Recorder) map[string]int {
	t.Helper()

	families, err := recorder.registry.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	counts := make(map[string]int)
	for _, family := range families {
		name := family.GetName()
		if !strings.HasPrefix(name, "alarmd_") {
			continue
		}
		switch family.GetType() {
		case dto.MetricType_HISTOGRAM:
			for _, sample := range family.Metric {
				counts[name] += len(sample.GetHistogram().Bucket) + 3
			}
		case dto.MetricType_COUNTER, dto.MetricType_GAUGE:
			counts[name] += len(family.Metric)
		default:
			t.Fatalf("custom metric %s has unsupported type %s", name, family.GetType())
		}
	}
	return counts
}

// catalogReasonHeadroom is the reason half of catalog_withheld_objects's
// cardinality bound. It is the same number controlplane's own scan holds its
// source to, repeated here rather than exported because exporting a test's
// constant would make it look like a value the package promises.
const catalogReasonHeadroom = 180

// Every route and result pair exists at zero from construction, so "no
// timeout since the release" reads as zero and not as a missing series; a
// hop is recorded under the closed words only, anything else dropped.
func TestLeaderForwardSeriesExistFromTheStartAndTakeOnlyTheClosedWords(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	counts := func() map[string]uint64 {
		families, err := r.Gatherer().Gather()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]uint64{}
		for _, family := range families {
			if family.GetName() != "alarmd_leader_forward_duration_seconds" {
				continue
			}
			for _, m := range family.GetMetric() {
				key := ""
				for _, label := range m.GetLabel() {
					key += label.GetName() + "=" + label.GetValue() + ","
				}
				out[key] = m.GetHistogram().GetSampleCount()
			}
		}
		return out
	}
	start := counts()
	if len(start) != len(LeaderForwardRoutes)*len(LeaderForwardResults) {
		t.Fatalf("series at construction %v, want every route and result pair", start)
	}
	if n, ok := start["result=timeout,route=diagnosis,"]; !ok || n != 0 {
		t.Fatalf("diagnosis/timeout at construction = %d present %v, want a zero that exists", n, ok)
	}
	r.ObserveLeaderForward("diagnosis", "timeout", 2500*time.Millisecond)
	r.ObserveLeaderForward("diagnosis", "FORWARD_FAILED", time.Second)
	r.ObserveLeaderForward("objects", "answered", time.Second)
	after := counts()
	total := uint64(0)
	for _, n := range after {
		total += n
	}
	if len(after) != len(start) || total != 1 || after["result=timeout,route=diagnosis,"] != 1 {
		t.Fatalf("after = %v, want only the closed-word hop recorded and no new series", after)
	}
}

// A carried APM response is counted by table kind and outcome, its bytes
// observed; the series exist from the start, and an unknown kind is dropped.
func TestAPMCarriedResponsesAreCountedByKindAndOutcome(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	read := func() (map[string]float64, uint64) {
		families, err := r.Gatherer().Gather()
		if err != nil {
			t.Fatal(err)
		}
		counts, samples := map[string]float64{}, uint64(0)
		for _, family := range families {
			for _, m := range family.GetMetric() {
				key := ""
				for _, label := range m.GetLabel() {
					key += label.GetName() + "=" + label.GetValue() + ","
				}
				switch family.GetName() {
				case "alarmd_apm_app_carried_responses_total":
					counts[key] = m.GetCounter().GetValue()
				case "alarmd_apm_app_carried_response_bytes":
					samples += m.GetHistogram().GetSampleCount()
				}
			}
		}
		return counts, samples
	}
	start, _ := read()
	if len(start) != len(APMCarriedTables)*len(APMCarriedOutcomes) {
		t.Fatalf("series at construction %v", start)
	}
	r.ObserveAPMCarriedResponse("metric", false, 4096)
	r.ObserveAPMCarriedResponse("metric", true, 8192)
	r.ObserveAPMCarriedResponse("logs", false, 1)
	after, samples := read()
	if after["outcome=unique,table=metric,"] != 1 || after["outcome=not_unique,table=metric,"] != 1 || samples != 2 || len(after) != len(start) {
		t.Fatalf("after %v samples %d", after, samples)
	}
}

// The pool record writes are pre-created: every result reads 0 before any
// write, so a zero is a count and not a series nobody registered.
func TestQueryCooldownSaveResultsArePreCreated(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	seen := map[string]bool{}
	for _, m := range gatherFamily(t, r, "alarmd_query_cooldown_saves_total") {
		seen[m.GetLabel()[0].GetValue()] = true
	}
	for _, result := range QueryCooldownSaveResults {
		if !seen[result] {
			t.Fatalf("result %q not pre-created: %v", result, seen)
		}
	}
}

// The fleet control record writes are pre-created, and a result outside the
// closed list creates no series.
func TestControlFactsWriteResultsArePreCreated(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	r.ObserveControlFactsWrite("oversized")
	r.ObserveControlFactsWrite("guessed")
	counts := map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_fleet_control_facts_writes_total") {
		counts[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	if len(counts) != len(ControlFactsWriteResults) || counts["oversized"] != 1 || counts["written"] != 0 {
		t.Fatalf("writes = %v, want every result present, oversized at 1, nothing else", counts)
	}
}

// The plan carries reads are pre-created, and a result outside the closed list
// creates no series.
func TestPlanCarriesReadResultsArePreCreated(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	r.ObservePlanCarriesRead("failed")
	r.ObservePlanCarriesRead("guessed")
	counts := map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_fleet_plan_carries_reads_total") {
		counts[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	if len(counts) != len(PlanCarriesReadResults) || counts["failed"] != 1 || counts["read"] != 0 || counts["no_open_segment"] != 0 {
		t.Fatalf("reads = %v, want every result present, failed at 1, nothing else", counts)
	}
}

// The plan segments reads are pre-created by the plan carries reads'
// results, and a result outside them creates no series.
func TestPlanSegmentsReadResultsArePreCreated(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	r.ObservePlanSegmentsRead("no_open_segment")
	r.ObservePlanSegmentsRead("guessed")
	counts := map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_fleet_plan_segments_reads_total") {
		counts[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	if len(counts) != len(PlanCarriesReadResults) || counts["no_open_segment"] != 1 || counts["read"] != 0 || counts["failed"] != 0 {
		t.Fatalf("reads = %v, want every result present, no_open_segment at 1, nothing else", counts)
	}
}

// The pool record reads are pre-created, and a result outside the closed
// list creates no series.
func TestQueryCooldownLoadResultsArePreCreated(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	r.ObserveQueryCooldownLoad("failed")
	r.ObserveQueryCooldownLoad("guessed")
	counts := map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_query_cooldown_loads_total") {
		counts[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	if len(counts) != len(QueryCooldownLoadResults) || counts["failed"] != 1 || counts["found"] != 0 {
		t.Fatalf("loads = %v, want every result present, failed at 1, nothing else", counts)
	}
}

// Every close goes through the link's filtered close, so no close help
// counts a broker's acknowledgement: the target scope close's close_sent is
// a close the link settled, nothing active found among them; the edit
// close counts its rounds and strategies and leaves what its closes did to
// linkd_filter_close_total; the absent close's send is a close answered
// item by item, which does not say the link closed anything. None says
// none is left open.
func TestTheCloseHelpsSayWhatTheFilteredCloseCounts(t *testing.T) {
	target := newTargetScopeCloseCollector().outcomeIs.String()
	edit := newEditCloseCollector().outcomeIs.String()
	for family, help := range map[string]string{"target_scope_close_total": target, "strategy_edit_close_total": edit,
		"absent_strategy_close_total": newAbsentCloseCollector().outcomeIs.String()} {
		if strings.Contains(help, "left open") || strings.Contains(help, "broker") || strings.Contains(help, "acknowledg") {
			t.Fatalf("%s help = %s, want no broker acknowledgement and nothing said to be left open", family, help)
		}
	}
	if !strings.Contains(target, "closes the link's filtered close settled") || !strings.Contains(target, "found nothing active of it") {
		t.Fatalf("target_scope_close_total help = %s, want close_sent a close the link settled, nothing active found among them", target)
	}
	if !strings.Contains(edit, "linkd_filter_close_total") || !strings.Contains(edit, "they stay zero") {
		t.Fatalf("strategy_edit_close_total help = %s, want what the closes did read on linkd_filter_close_total", edit)
	}
	absent := newAbsentCloseCollector().outcomeIs.String()
	if strings.Contains(absent, "left open") || !strings.Contains(absent, "whose items the link answered") ||
		!strings.Contains(absent, "neither says the link closed anything") || strings.Contains(absent, "reconcile still lists") {
		t.Fatalf("absent_strategy_close_total help = %s, want a send counted as a close the link answered item by item, not as one it closed", absent)
	}
}

// The effective-time maintenance closes through the link's filter close,
// not the broker, so its help describes every outcome it counts and none of
// the broker-era words it no longer has.
func TestTheEffectiveCloseHelpNamesItsOutcomes(t *testing.T) {
	help := newEffectiveCloseCollector().outcomes.String()
	for _, outcome := range observability.EffectiveCloseOutcomes {
		if !strings.Contains(help, string(outcome)) {
			t.Fatalf("effective_close_total help does not name %q: %s", outcome, help)
		}
	}
	for _, gone := range []string{"close_acked", "index_set", "evidence_unavailable", "close_send_failed", "calibration", "Console"} {
		if strings.Contains(help, gone) {
			t.Fatalf("effective_close_total help still says %q: %s", gone, help)
		}
	}
}

// The attribution sources are pre-created, so a zero under global is a
// count; a source outside the list creates no series.
func TestEventBusinessAttributionSourcesArePreCreated(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	r.ObserveEventBusinessAttribution(contract.BusinessAttributionTarget)
	r.ObserveEventBusinessAttribution("guessed")
	counts := map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_event_business_attribution_total") {
		counts[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	if len(counts) != len(contract.BusinessAttributionSources) || counts["target"] != 1 || counts["dimension"] != 0 || counts["global"] != 0 {
		t.Fatalf("attribution counts = %v, want the three sources with target counted once", counts)
	}
}

// Diagnostic Redis failures are counted by client and reason, every cell
// from startup; a reason outside the set folds to other and a client outside
// it is not counted.
func TestDiagnosticRedisFailuresAreCountedByReason(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	if cells := gatherFamily(t, r, "alarmd_diagnostic_redis_failures_total"); len(cells) != len(DiagnosticRedisClients)*len(redisfailure.Reasons) {
		t.Fatalf("%d cells before any failure, want every client and reason", len(cells))
	}
	r.ObserveDiagnosticRedisFailure("auth", redisfailure.ConnectionClosed)
	r.ObserveDiagnosticRedisFailure("auth", "not_a_reason")
	r.ObserveDiagnosticRedisFailure("nobody", redisfailure.Timeout)
	counts := map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_diagnostic_redis_failures_total") {
		labels := map[string]string{}
		for _, label := range m.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		counts[labels["client"]+"/"+labels["reason"]] = m.GetCounter().GetValue()
	}
	if counts["auth/connection_closed"] != 1 || counts["auth/other"] != 1 || len(counts) != len(DiagnosticRedisClients)*len(redisfailure.Reasons) {
		t.Fatalf("counts %v", counts)
	}
}

// A second dial is counted by client and by why the first failed, from
// startup; a client outside the closed set is not counted at all.
func TestDiagnosticRedisDialRetriesAreCountedByReason(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	name := "alarmd_diagnostic_redis_dial_retries_total"
	if cells := gatherFamily(t, r, name); len(cells) != len(DiagnosticRedisClients)*len(redisfailure.Reasons) {
		t.Fatalf("%d cells before any retry, want every client and reason", len(cells))
	}
	r.ObserveDiagnosticRedisDialRetry("auth", redisfailure.Timeout)
	r.ObserveDiagnosticRedisDialRetry("evidence", "not_a_reason")
	r.ObserveDiagnosticRedisDialRetry("nobody", redisfailure.Timeout)
	counts := map[string]float64{}
	for _, m := range gatherFamily(t, r, name) {
		labels := map[string]string{}
		for _, label := range m.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		counts[labels["client"]+"/"+labels["reason"]] = m.GetCounter().GetValue()
	}
	total := 0.0
	for _, count := range counts {
		total += count
	}
	if counts["auth/timeout"] != 1 || counts["evidence/other"] != 1 || total != 2 {
		t.Fatalf("counts %v", counts)
	}
}

// The three refused-record cells exist from startup, so a zero is a load
// that refused nothing and not a series nobody registered; each kind sets
// its own cell, and a kind outside the list creates none.
func TestTheRefusedRecordsGaugeHasEveryKindFromStartup(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	r.SetCMDBRecordsRefused("host", 2)
	r.SetCMDBRecordsRefused("topo_node", 3)
	r.SetCMDBRecordsRefused("guessed", 9)
	values := map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_cmdb_index_records_refused") {
		for _, label := range m.GetLabel() {
			values[label.GetValue()] = m.GetGauge().GetValue()
		}
	}
	want := map[string]float64{"host": 2, "service_instance": 0, "topo_node": 3}
	if len(values) != len(want) {
		t.Fatalf("gauge = %v, want exactly %v", values, want)
	}
	for record, value := range want {
		if values[record] != value {
			t.Fatalf("gauge = %v, want %v", values, want)
		}
	}
}

// The cluster mapping's three states exist from startup, so a zero held is
// a count of clusters and not a series nobody registered.
func TestTheBusinessMappingGaugeHasEveryCellFromStartup(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	r.SetCMDBBusinessMapping("bcs_cluster", 3, 1, 0, true, false)
	r.SetCMDBBusinessMapping("bcs_namespace", 5, 0, 2, false, true)
	r.SetCMDBBusinessMapping("guessed", 9, 9, 9, true, true)
	values := map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_cmdb_index_business_mappings") {
		labels := map[string]string{}
		for _, label := range m.GetLabel() {
			labels[label.GetName()] = label.GetValue()
		}
		values[labels["mapping"]+"/"+labels["state"]] = m.GetGauge().GetValue()
	}
	want := map[string]float64{
		"bcs_cluster/held": 3, "bcs_cluster/refused": 1, "bcs_cluster/truncated": 0, "bcs_cluster/read_failed": 1,
		"bcs_cluster/missing": 0,
		"bcs_namespace/held":  5, "bcs_namespace/refused": 0, "bcs_namespace/truncated": 2, "bcs_namespace/read_failed": 0,
		"bcs_namespace/missing": 1,
	}
	if len(values) != len(want) {
		t.Fatalf("gauge = %v, want exactly %v", values, want)
	}
	for cell, value := range want {
		if values[cell] != value {
			t.Fatalf("gauge = %v, want %v", values, want)
		}
	}
}

// observer_panics_total names every observer of the closed list from the
// first scrape, and a panic a fan-out recovered moves its observer's series.
func TestObserverPanicsAreExportedForEveryObserver(t *testing.T) {
	recorder := NewRecorder(BuildInfo{})
	read := func() map[string]float64 {
		t.Helper()
		families, err := recorder.Gatherer().Gather()
		if err != nil {
			t.Fatal(err)
		}
		values := map[string]float64{}
		for _, family := range families {
			if family.GetName() != "alarmd_observer_panics_total" {
				continue
			}
			for _, m := range family.GetMetric() {
				values[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
			}
		}
		return values
	}
	before := read()
	if len(before) != len(observability.ObserverNames) {
		t.Fatalf("observer_panics_total names %d observers, want %d", len(before), len(observability.ObserverNames))
	}
	observability.Multi(observability.Named(observability.ObserverCostSummary, observability.ObserverFunc(
		func(context.Context, observability.Observation) { panic("observer defect") }))).Observe(context.Background(), observability.Observation{})
	if after := read(); after[observability.ObserverCostSummary] != before[observability.ObserverCostSummary]+1 {
		t.Fatalf("a recovered panic did not move its observer's series: %v -> %v", before, after)
	}
}

// The in-place wait buckets are pre-created: every bucket reads 0 before any
// execution waits, so a zero is a count and not a series nobody registered.
func TestInPlaceWaitBucketsArePreCreated(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	seen := map[string]bool{}
	for _, m := range gatherFamily(t, r, "alarmd_access_inplace_readiness_waits_total") {
		seen[m.GetLabel()[0].GetValue()] = true
	}
	for _, bucket := range observability.InPlaceWaitBuckets {
		if !seen[bucket] {
			t.Fatalf("bucket %q not pre-created: %v", bucket, seen)
		}
	}
}

// A detection snapshot counts once by its result, and each named output of
// one an event carries by its state; a state this build does not name folds
// to _other, and a dropped snapshot - the event sent without it - counts no
// state. Every result and state exists before any snapshot.
func TestDetectionSnapshotsAreCountedByResultAndState(t *testing.T) {
	r := NewRecorder(BuildInfo{})
	if cells := gatherFamily(t, r, "alarmd_event_detection_snapshot_ref_states_total"); len(cells) != len(DetectionSnapshotStates) {
		t.Fatalf("%d state cells before any snapshot, want every state", len(cells))
	}
	if cells := gatherFamily(t, r, "alarmd_event_detection_snapshots_total"); len(cells) != len(DetectionSnapshotResults) {
		t.Fatalf("%d result cells before any snapshot, want every result", len(cells))
	}
	r.ObserveDetectionSnapshot([]string{"MISSING", "SUCCESS", "SUCCESS", "STALE"}, "whole")
	r.ObserveDetectionSnapshot(nil, "whole")
	r.ObserveDetectionSnapshot(nil, "truncated")
	r.ObserveDetectionSnapshot([]string{"ERROR"}, "dropped")
	r.ObserveDetectionSnapshot([]string{"ERROR"}, "guessed")
	results, states := map[string]float64{}, map[string]float64{}
	for _, m := range gatherFamily(t, r, "alarmd_event_detection_snapshots_total") {
		results[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	for _, m := range gatherFamily(t, r, "alarmd_event_detection_snapshot_ref_states_total") {
		states[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
	}
	if results["whole"] != 2 || results["truncated"] != 1 || results["dropped"] != 1 || results["without_inputs"] != 0 ||
		len(results) != len(DetectionSnapshotResults) {
		t.Fatalf("results %v, want two whole, one truncated and one dropped, every result a cell", results)
	}
	if states["SUCCESS"] != 2 || states["MISSING"] != 1 || states["_other"] != 1 || states["ERROR"] != 0 || len(states) != len(DetectionSnapshotStates) {
		t.Fatalf("states %v", states)
	}
}
