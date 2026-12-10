// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License").

package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/internal/executortest"
)

func testGuardPolicy(t *testing.T) ResourceGuardPolicy {
	t.Helper()
	return ResourceGuardPolicy{
		RunDir:             t.TempDir(),
		MinFreeMemoryBytes: 1024,
		MaxDiskUsageBytes:  4096,
	}
}

func TestResourceGuardDisabledDoesNotProbe(t *testing.T) {
	probe := &executortest.FakeResourceProbe{}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()

	unregister, err := guard.Register("disabled", time.Now(), ResourceGuardPolicy{}, func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	unregister()
	if probe.MemoryCalls != 0 || probe.DiskCalls != 0 {
		t.Fatalf("disabled guard probed resources: memory=%d disk=%d", probe.MemoryCalls, probe.DiskCalls)
	}
}

// TestResourceGuardThresholdsAreIndependent 覆盖两项保护互不牵连：只配置一项时
// 另一项不参与判断，也不会因为对方缺省而整体失效。
func TestResourceGuardThresholdsAreIndependent(t *testing.T) {
	t.Run("only disk quota", func(t *testing.T) {
		probe := &executortest.FakeResourceProbe{MemoryAvailable: 1, DiskUsage: 0}
		guard := NewResourceGuardWithProbe(probe, time.Hour)
		defer guard.Close()
		unregister, err := guard.Register("disk-only", time.Now(), ResourceGuardPolicy{
			RunDir:            t.TempDir(),
			MaxDiskUsageBytes: 4096,
		}, func(error) {})
		if err != nil {
			t.Fatalf("disk-only admission must not read host memory: %v", err)
		}
		defer unregister()
		if probe.MemoryCalls != 0 {
			t.Fatalf("disk-only policy read host memory %d times", probe.MemoryCalls)
		}
	})

	t.Run("only memory watermark", func(t *testing.T) {
		probe := &executortest.FakeResourceProbe{MemoryAvailable: 4096, DiskUsage: 1 << 30}
		guard := NewResourceGuardWithProbe(probe, time.Hour)
		defer guard.Close()
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		unregister, err := guard.Register("memory-only", time.Now(), ResourceGuardPolicy{
			RunDir:             t.TempDir(),
			MinFreeMemoryBytes: 1024,
		}, cancel)
		if err != nil {
			t.Fatal(err)
		}
		defer unregister()
		guard.checkRunning()
		select {
		case <-ctx.Done():
			t.Fatalf("memory-only policy must ignore run directory usage: %v", context.Cause(ctx))
		default:
		}
	})
}

func TestResourceGuardAdmissionRejectsEqualLowWatermark(t *testing.T) {
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 512}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()

	policy := testGuardPolicy(t)
	policy.MinFreeMemoryBytes = 512
	_, err := guard.Register("memory-low", time.Now(), policy, func(error) {})
	var guardErr *ResourceGuardError
	if !errors.As(err, &guardErr) || guardErr.Resource != resourceMemory || guardErr.Kind != guardKindPressure {
		t.Fatalf("Register() error = %#v", err)
	}
}

// TestResourceGuardCancelsOnDiskQuota 覆盖新的磁盘语义：限制的是本次采集临时文件
// 的占用，而不是宿主剩余空间。
func TestResourceGuardCancelsOnDiskQuota(t *testing.T) {
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 1 << 30, DiskUsage: 0}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	unregister, err := guard.Register("quota", time.Now(), testGuardPolicy(t), cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()

	guard.checkRunning()
	select {
	case <-ctx.Done():
		t.Fatal("run below its disk quota must keep going")
	default:
	}

	probe.Set(1<<30, 4096)
	guard.checkRunning()
	assertGuardCause(t, ctx, resourceDisk, guardKindQuota)
}

func TestResourceGuardCancelsNewestRunThenRechecks(t *testing.T) {
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 4096}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()
	policy := testGuardPolicy(t)

	oldCtx, oldCancel := context.WithCancelCause(context.Background())
	defer oldCancel(nil)
	unregisterOld, err := guard.Register("old", time.Now().Add(-time.Minute), policy, oldCancel)
	if err != nil {
		t.Fatal(err)
	}
	defer unregisterOld()
	newCtx, newCancel := context.WithCancelCause(context.Background())
	defer newCancel(nil)
	unregisterNew, err := guard.Register("new", time.Now(), policy, newCancel)
	if err != nil {
		t.Fatal(err)
	}
	defer unregisterNew()

	probe.Set(512, 0)
	guard.checkRunning()
	assertGuardCause(t, newCtx, resourceMemory, guardKindPressure)
	select {
	case <-oldCtx.Done():
		t.Fatal("one check must not cancel more than the newest run")
	default:
	}

	guard.checkRunning()
	assertGuardCause(t, oldCtx, resourceMemory, guardKindPressure)
}

func TestResourceGuardUnregisterPreventsCancellation(t *testing.T) {
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 4096}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	unregister, err := guard.Register("finished", time.Now(), testGuardPolicy(t), cancel)
	if err != nil {
		t.Fatal(err)
	}
	unregister()
	unregister()
	probe.Set(512, 1<<30)
	guard.checkRunning()
	select {
	case <-ctx.Done():
		t.Fatalf("unregistered run was cancelled: %v", context.Cause(ctx))
	default:
	}
}

func TestResourceGuardCancelAndUnregisterAreAtomic(t *testing.T) {
	for i := 0; i < 100; i++ {
		probe := &executortest.FakeResourceProbe{MemoryAvailable: 4096}
		guard := NewResourceGuardWithProbe(probe, time.Hour)
		ctx, cancel := context.WithCancelCause(context.Background())
		unregister, err := guard.Register("race", time.Now(), testGuardPolicy(t), cancel)
		if err != nil {
			t.Fatal(err)
		}
		cancelled := make(chan bool, 1)
		unregistered := make(chan struct{})
		cause := newResourcePressureError(resourceMemory, 512, 1024)
		go func() {
			cancelled <- guard.cancelRun("race", cause)
		}()
		go func() {
			unregister()
			close(unregistered)
		}()
		wasCancelled := <-cancelled
		<-unregistered
		if wasCancelled {
			assertGuardCause(t, ctx, resourceMemory, guardKindPressure)
		} else {
			select {
			case <-ctx.Done():
				t.Fatalf("unregistered run received a late cause: %v", context.Cause(ctx))
			default:
			}
		}
		cancel(nil)
		guard.Close()
	}
}

func TestMegabytesToBytes(t *testing.T) {
	if got, want := megabytesToBytes(1024), uint64(1024*1024*1024); got != want {
		t.Fatalf("megabytesToBytes(1024) = %d, want %d", got, want)
	}
	if got := megabytesToBytes(0); got != 0 {
		t.Fatalf("megabytesToBytes(0) = %d, want 0", got)
	}
	if got := megabytesToBytes(-5); got != 0 {
		t.Fatalf("megabytesToBytes(-5) = %d, want 0", got)
	}
}

// TestDirectoryUsageProbeMeasuresRunDir 覆盖真实的运行目录统计实现。
func TestDirectoryUsageProbeMeasuresRunDir(t *testing.T) {
	runDir := t.TempDir()
	nested := filepath.Join(runDir, "nested")
	if err := os.MkdirAll(nested, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "perf.data"), make([]byte, 300), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "profile.pprof"), make([]byte, 200), 0o600); err != nil {
		t.Fatal(err)
	}

	used, err := directoryUsageProbe{}.DirectoryUsageBytes(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if used != 500 {
		t.Fatalf("run directory usage = %d, want 500", used)
	}
}

func assertGuardCause(t *testing.T, ctx context.Context, resource, kind string) {
	t.Helper()
	select {
	case <-ctx.Done():
		guardErr := AsResourceGuardError(context.Cause(ctx))
		if guardErr == nil || guardErr.Resource != resource || guardErr.Kind != kind {
			t.Fatalf("context cause = %#v, want %s/%s", context.Cause(ctx), resource, kind)
		}
	default:
		t.Fatalf("context was not cancelled with %s/%s", resource, kind)
	}
}

// 上层按触发类别归类 error_type：内存低于阈值匹配 ErrMemoryLimit，临时文件超限匹配 ErrDiskLimit。
func TestResourceGuardErrorMatchesLimitKind(t *testing.T) {
	pressure := newResourcePressureError(resourceMemory, 1, 2)
	quota := newResourceQuotaError(resourceDisk, 2, 1)
	checkFailed := newResourceCheckError(resourceMemory, errors.New("read /proc/meminfo"))
	if !errors.Is(pressure, ErrMemoryLimit) || errors.Is(pressure, ErrDiskLimit) {
		t.Errorf("memory pressure must match only ErrMemoryLimit")
	}
	if !errors.Is(quota, ErrDiskLimit) || errors.Is(quota, ErrMemoryLimit) {
		t.Errorf("disk quota must match only ErrDiskLimit")
	}
	if errors.Is(checkFailed, ErrMemoryLimit) || errors.Is(checkFailed, ErrDiskLimit) {
		t.Errorf("a failed resource check is not a limit")
	}
}

// 开关打开时内存低水位不低于 Beat 的保留余量 max(64MB, 上限的 20%)，min_mem_level 更高时以它为准。
func TestResourceGuardProtectBeatRaisesWatermark(t *testing.T) {
	const mb = BytesPerMB
	tests := []struct {
		name       string
		limit      uint64
		configured uint64
		want       uint64
	}{
		{name: "no cgroup limit keeps the floor", limit: 0, configured: 0, want: 64 * mb},
		{name: "small limit keeps the floor", limit: 100 * mb, configured: 0, want: 64 * mb},
		{name: "large limit reserves a fifth", limit: 1000 * mb, configured: 100 * mb, want: 200 * mb},
		{name: "higher configured watermark wins", limit: 1000 * mb, configured: 300 * mb, want: 300 * mb},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			probe := &executortest.FakeResourceProbe{MemoryAvailable: 4096 * mb, MemoryLimit: test.limit}
			guard := NewResourceGuardWithProbe(probe, time.Hour)
			defer guard.Close()
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			unregister, err := guard.Register("reserve", time.Now(), ResourceGuardPolicy{
				MinFreeMemoryBytes: test.configured,
				ProtectBeat:        true,
			}, cancel)
			if err != nil {
				t.Fatal(err)
			}
			defer unregister()

			probe.Set(test.want+1, 0)
			guard.checkRunning()
			if ctx.Err() != nil {
				t.Fatalf("run above the watermark was cancelled: %v", context.Cause(ctx))
			}
			probe.Set(test.want, 0)
			guard.checkRunning()
			assertGuardCause(t, ctx, resourceMemory, guardKindPressure)
		})
	}
}

func TestResourceGuardAdmissionRequiresStartHeadroom(t *testing.T) {
	const mb = BytesPerMB
	policy := ResourceGuardPolicy{ProtectBeat: true, StartHeadroomBytes: perfStartHeadroomBytes}
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 64*mb + perfStartHeadroomBytes}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()

	_, err := guard.Register("tight", time.Now(), policy, func(error) {})
	var guardErr *ResourceGuardError
	if !errors.As(err, &guardErr) || guardErr.Kind != guardKindPressure ||
		guardErr.Threshold != 64*mb+perfStartHeadroomBytes {
		t.Fatalf("Register() error = %#v, want a pressure error at reserve + start headroom", err)
	}

	probe.Set(64*mb+perfStartHeadroomBytes+1, 0)
	unregister, err := guard.Register("enough", time.Now(), policy, func(error) {})
	if err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	unregister()
}

// checkMemory 与定时复查走同一条取消路径：触发时取消本次执行并返回同一个原因。
func TestResourceGuardCheckMemoryCancelsRun(t *testing.T) {
	const mb = BytesPerMB
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 1024 * mb}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	unregister, err := guard.Register("convert", time.Now(), ResourceGuardPolicy{ProtectBeat: true}, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()

	if err := guard.CheckMemory("convert"); err != nil {
		t.Fatalf("checkMemory() error = %v", err)
	}
	probe.Set(64*mb, 0)
	err = guard.CheckMemory("convert")
	if !errors.Is(err, ErrMemoryLimit) {
		t.Fatalf("checkMemory() error = %v, want ErrMemoryLimit", err)
	}
	assertGuardCause(t, ctx, resourceMemory, guardKindPressure)
	if err := guard.CheckMemory("unregistered"); err != nil {
		t.Fatalf("checkMemory() on an unregistered run = %v", err)
	}
}

// 进程内并发的一次性分配按账本累计：前一份占住的估算没有释放时，后一份按剩余部分判断。
func TestResourceGuardReserveMemoryAccountsConcurrentRuns(t *testing.T) {
	const mb = BytesPerMB
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 1000 * mb}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()
	for _, id := range []string{"first", "second"} {
		unregister, err := guard.Register(id, time.Now(), ResourceGuardPolicy{ProtectBeat: true}, func(error) {})
		if err != nil {
			t.Fatal(err)
		}
		defer unregister()
	}

	releaseFirst, err := guard.ReserveMemory("first", 500*mb)
	if err != nil {
		t.Fatal(err)
	}
	if headroom, protected, err := guard.MemoryHeadroom("second"); err != nil || !protected ||
		headroom != 1000*mb-64*mb-500*mb {
		t.Fatalf("memoryHeadroom() = %d, %t, %v", headroom, protected, err)
	}
	if _, err := guard.ReserveMemory("second", 500*mb); !errors.Is(err, ErrMemoryLimit) {
		t.Fatalf("reserveMemory() error = %v, want ErrMemoryLimit while the first estimate is held", err)
	}
	releaseFirst()
	releaseFirst()
	releaseSecond, err := guard.ReserveMemory("second", 500*mb)
	if err != nil {
		t.Fatalf("reserveMemory() after release error = %v", err)
	}
	releaseSecond()
	if guard.reservedMemory != 0 {
		t.Fatalf("reserved memory = %d after releasing everything", guard.reservedMemory)
	}
}

func TestResourceGuardPolicyFromConfigProtectsBeat(t *testing.T) {
	conf := configs.NewActiveProfileTaskConfig()
	conf.CollectionMethod = configs.ActiveProfileMethodPerf
	if policy := ResourceGuardPolicyFromConfig(conf, "/run"); policy.Enabled() {
		t.Fatalf("switch off must disable the guard: %+v", policy)
	}
	conf.ResourceGuardConfig.AutoStopOnResourcePressure = true
	policy := ResourceGuardPolicyFromConfig(conf, "/run")
	if !policy.ProtectBeat || !policy.MemoryEnabled() || policy.StartHeadroomBytes != perfStartHeadroomBytes {
		t.Fatalf("perf policy = %+v", policy)
	}
	conf.CollectionMethod = configs.ActiveProfileMethodGolang
	if policy := ResourceGuardPolicyFromConfig(conf, "/run"); policy.StartHeadroomBytes != goStartHeadroomBytes {
		t.Fatalf("golang policy = %+v", policy)
	}
	conf.CollectionMethod = configs.ActiveProfileMethodJava
	if policy := ResourceGuardPolicyFromConfig(conf, "/run"); policy.StartHeadroomBytes != javaStartHeadroomBytes {
		t.Fatalf("java policy = %+v", policy)
	}
}

// CheckAdmission 与 Register 的准入判据相同，但不登记执行；未开启内存保护时不读内存。
func TestResourceGuardCheckAdmissionWithoutRegistering(t *testing.T) {
	const mb = BytesPerMB
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 64*mb + 8*mb}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()

	if err := guard.CheckAdmission(ResourceGuardPolicy{}); err != nil || probe.MemoryCalls != 0 {
		t.Fatalf("CheckAdmission() of a disabled policy = %v after %d probes", err, probe.MemoryCalls)
	}
	policy := ResourceGuardPolicy{ProtectBeat: true, StartHeadroomBytes: 8 * mb}
	if err := guard.CheckAdmission(policy); !errors.Is(err, ErrMemoryLimit) {
		t.Fatalf("CheckAdmission() = %v, want memory_limit at reserve + headroom", err)
	}
	probe.Set(64*mb+8*mb+1, 0)
	if err := guard.CheckAdmission(policy); err != nil {
		t.Fatalf("CheckAdmission() = %v", err)
	}
	if len(guard.runs) != 0 {
		t.Fatalf("CheckAdmission() registered %d runs", len(guard.runs))
	}
}

// 子进程写盘前按剩余配额限住文件大小；触达时与定时复查一样以磁盘配额取消执行。
func TestResourceGuardDiskQuotaRemainingAndStop(t *testing.T) {
	probe := &executortest.FakeResourceProbe{MemoryAvailable: 1 << 40, DiskUsage: 1000}
	guard := NewResourceGuardWithProbe(probe, time.Hour)
	defer guard.Close()

	if _, limited, err := guard.DiskQuotaRemaining("unknown"); limited || err != nil {
		t.Fatalf("DiskQuotaRemaining() of an unregistered run = %t, %v", limited, err)
	}
	if err := guard.StopOnDiskQuota("unknown"); err != nil {
		t.Fatalf("StopOnDiskQuota() of an unregistered run = %v", err)
	}

	var cause error
	policy := testGuardPolicy(t)
	unregister, err := guard.Register(policy.RunDir, time.Now(), policy, func(err error) { cause = err })
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	if remaining, limited, err := guard.DiskQuotaRemaining(policy.RunDir); remaining != 3096 || !limited || err != nil {
		t.Fatalf("DiskQuotaRemaining() = %d, %t, %v; want 3096 bytes left", remaining, limited, err)
	}
	probe.Set(1<<40, 5000)
	if remaining, limited, err := guard.DiskQuotaRemaining(policy.RunDir); remaining != 0 || !limited || err != nil {
		t.Fatalf("DiskQuotaRemaining() over quota = %d, %t, %v; want nothing left", remaining, limited, err)
	}
	if err := guard.StopOnDiskQuota(policy.RunDir); !errors.Is(err, ErrDiskLimit) || !errors.Is(cause, ErrDiskLimit) {
		t.Fatalf("StopOnDiskQuota() = %v, cancel cause = %v; want disk_limit for both", err, cause)
	}
}
