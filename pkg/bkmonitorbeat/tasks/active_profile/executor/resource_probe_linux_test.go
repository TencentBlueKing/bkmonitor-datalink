// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License").

//go:build linux

package executor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moby/sys/mountinfo"
)

func TestReadHostMemoryAvailable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(path, []byte("MemTotal: 4096 kB\nMemAvailable: 1536 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	available, err := readHostMemoryAvailable(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(1536 * 1024); available != want {
		t.Fatalf("available = %d, want %d", available, want)
	}
}

func TestReadHostMemoryAvailableFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meminfo")
	raw := "MemFree: 100 kB\nBuffers: 20 kB\nCached: 80 kB\nSReclaimable: 10 kB\nShmem: 30 kB\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	available, err := readHostMemoryAvailable(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(180 * 1024); available != want {
		t.Fatalf("available = %d, want %d", available, want)
	}
}

func TestResolveCgroupMountPathHonorsMountRoot(t *testing.T) {
	mount := &mountinfo.Info{Root: "/kubepods.slice", Mountpoint: "/sys/fs/cgroup"}
	got, ok := resolveCgroupMountPath(mount, "/kubepods.slice/pod-1/container-2")
	if !ok || got != "/sys/fs/cgroup/pod-1/container-2" {
		t.Fatalf("resolveCgroupMountPath() = %q, %t", got, ok)
	}
	if _, ok := resolveCgroupMountPath(mount, "/other.slice/process"); ok {
		t.Fatal("path outside mount root must be rejected")
	}
}

func TestProcessMemoryCgroup(t *testing.T) {
	v1Memory := &mountinfo.Info{FSType: "cgroup", Root: "/", Mountpoint: "/sys/fs/cgroup/memory", VFSOptions: "rw,memory"}
	v1CPU := &mountinfo.Info{FSType: "cgroup", Root: "/", Mountpoint: "/sys/fs/cgroup/cpu", VFSOptions: "rw,cpu,cpuacct"}
	unified := &mountinfo.Info{FSType: "cgroup2", Root: "/", Mountpoint: "/sys/fs/cgroup/unified"}
	v2 := &mountinfo.Info{FSType: "cgroup2", Root: "/", Mountpoint: "/sys/fs/cgroup"}
	for _, test := range []struct {
		name    string
		raw     string
		mounts  []*mountinfo.Info
		want    *cgroupMemoryLocation
		wantErr string
	}{
		{
			name:   "cgroup v1",
			raw:    "4:cpu,cpuacct:/kubepods/pod-1/c-2\n9:memory:/kubepods/pod-1/c-2\n",
			mounts: []*mountinfo.Info{v1CPU, v1Memory},
			want:   &cgroupMemoryLocation{version: 1, mountpoint: "/sys/fs/cgroup/memory", path: "/sys/fs/cgroup/memory/kubepods/pod-1/c-2"},
		},
		{
			// hybrid：统一层级里没有 memory 控制器，限制在 v1 的 memory 层级上。
			name:   "hybrid prefers the v1 memory hierarchy",
			raw:    "9:memory:/system.slice/app.service\n0::/system.slice/app.service\n",
			mounts: []*mountinfo.Info{unified, v1Memory},
			want:   &cgroupMemoryLocation{version: 1, mountpoint: "/sys/fs/cgroup/memory", path: "/sys/fs/cgroup/memory/system.slice/app.service"},
		},
		{
			name:   "cgroup v2",
			raw:    "0::/kubepods.slice/pod-1/c-2\n",
			mounts: []*mountinfo.Info{v2},
			want:   &cgroupMemoryLocation{version: 2, mountpoint: "/sys/fs/cgroup", path: "/sys/fs/cgroup/kubepods.slice/pod-1/c-2"},
		},
		{
			// 没有挂载 memory 控制器：进程不受任何 memory cgroup 限制。
			name:   "no memory controller",
			raw:    "4:cpu,cpuacct:/user.slice\n",
			mounts: []*mountinfo.Info{v1CPU},
		},
		{
			// Beat 在自己的 cgroup namespace 里时，namespace 之外的路径以 ".." 开头。
			name:    "outside the cgroup namespace",
			raw:     "0::/../../kubepods.slice/pod-1/c-2\n",
			mounts:  []*mountinfo.Info{v2},
			wantErr: "outside the cgroup namespace",
		},
		{
			name:    "memory hierarchy not mounted for bkmonitorbeat",
			raw:     "9:memory:/kubepods/pod-1/c-2\n",
			mounts:  []*mountinfo.Info{v1CPU},
			wantErr: "no cgroup mount visible to bkmonitorbeat",
		},
		{
			name:    "mount root does not contain the cgroup",
			raw:     "0::/kubepods.slice/pod-1/c-2\n",
			mounts:  []*mountinfo.Info{{FSType: "cgroup2", Root: "/docker/abc", Mountpoint: "/sys/fs/cgroup"}},
			wantErr: "no cgroup2 mount visible to bkmonitorbeat",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := processMemoryCgroup(test.raw, test.mounts)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("processMemoryCgroup() = %+v, %v, want an error containing %q", got, err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("processMemoryCgroup() error = %v", err)
			}
			switch {
			case test.want == nil && got != nil:
				t.Fatalf("processMemoryCgroup() = %+v, want nil", got)
			case test.want != nil && (got == nil || *got != *test.want):
				t.Fatalf("processMemoryCgroup() = %+v, want %+v", got, test.want)
			}
		})
	}
}

// 读不到目标进程的 cgroup 时不能退化为宿主可用量。
func TestProcessMemoryAvailableBytesFailsWhenTheProcessIsGone(t *testing.T) {
	if _, err := ProcessMemoryAvailableBytes(-1); err == nil {
		t.Fatal("ProcessMemoryAvailableBytes(-1) = nil error, want the cgroup read to fail")
	}
}

func TestReadCgroupV2MemoryUsesTightestAncestor(t *testing.T) {
	mountpoint := t.TempDir()
	parent := filepath.Join(mountpoint, "parent")
	leaf := filepath.Join(parent, "leaf")
	if err := os.MkdirAll(leaf, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCgroupV2Memory(t, mountpoint, "max", "0", "0")
	writeCgroupV2Memory(t, parent, "1000", "600", "100")
	writeCgroupV2Memory(t, leaf, "800", "200", "0")

	available, limited, err := readCgroupMemoryAvailable(cgroupMemoryLocation{
		version:    2,
		mountpoint: mountpoint,
		path:       leaf,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !limited || available != 500 {
		t.Fatalf("available = %d, limited=%t, want 500,true", available, limited)
	}

	limit, err := readCgroupMemoryLimit(cgroupMemoryLocation{version: 2, mountpoint: mountpoint, path: leaf})
	if err != nil || limit != 800 {
		t.Fatalf("limit = %d, %v, want the tightest finite limit 800", limit, err)
	}
	limit, err = readCgroupMemoryLimit(cgroupMemoryLocation{version: 2, mountpoint: mountpoint, path: mountpoint})
	if err != nil || limit != 0 {
		t.Fatalf("unlimited root limit = %d, %v, want 0", limit, err)
	}
}

func TestLinuxResourceProbeUsesMinimumOfHostAndCgroup(t *testing.T) {
	root := t.TempDir()
	meminfo := filepath.Join(root, "meminfo")
	if err := os.WriteFile(meminfo, []byte("MemAvailable: 700 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cgroup := filepath.Join(root, "cgroup")
	if err := os.Mkdir(cgroup, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCgroupV2Memory(t, cgroup, "716800", "307200", "102400") // 500 KiB available

	probe := &linuxResourceProbe{
		meminfoPath: meminfo,
		cgroupLocation: &cgroupMemoryLocation{
			version:    2,
			mountpoint: cgroup,
			path:       cgroup,
		},
	}
	probe.cgroupOnce.Do(func() {})
	available, err := probe.MemoryAvailableBytes()
	if err != nil {
		t.Fatal(err)
	}
	if want := uint64(500 * 1024); available != want {
		t.Fatalf("available = %d, want %d", available, want)
	}
}

// cgroup v2 的根节点没有 memory.max，未启用 memory 控制器的子树同样没有。这表示
// 该层不设限制，必须降级为宿主 MemAvailable 且不报错，否则会丢掉其他层级的真实限制。
func TestCgroupLevelWithoutLimitFileIsUnlimited(t *testing.T) {
	t.Run("v2", func(t *testing.T) {
		_, limited, err := readCgroupLevelMemory(2, t.TempDir())
		if err != nil || limited {
			t.Fatalf("readCgroupLevelMemory(v2) limited=%t err=%v, want false/nil", limited, err)
		}
	})
	t.Run("v1", func(t *testing.T) {
		_, limited, err := readCgroupLevelMemory(1, t.TempDir())
		if err != nil || limited {
			t.Fatalf("readCgroupLevelMemory(v1) limited=%t err=%v, want false/nil", limited, err)
		}
	})
}

// 进程位于根 cgroup 时（普通云主机的常见情况），内存保护应当安静地按宿主
// MemAvailable 判定，不应产生探测失败。
func TestRootCgroupFallsBackToHostMemoryWithoutError(t *testing.T) {
	mountpoint := t.TempDir()
	available, limited, err := readCgroupMemoryAvailable(cgroupMemoryLocation{
		version:    2,
		mountpoint: mountpoint,
		path:       mountpoint,
	})
	if err != nil {
		t.Fatalf("root cgroup must not be reported as a probe failure: %v", err)
	}
	if limited {
		t.Fatalf("root cgroup must be unlimited, got available=%d", available)
	}
}

// 运行目录中的临时文件随时可能被采集器删除，目录不存在时按 0 占用处理，
// 不能让磁盘配额因为探测抖动误判为超限。
func TestRunDirUsageTreatsMissingDirectoryAsEmpty(t *testing.T) {
	probe := &linuxResourceProbe{}
	used, err := probe.DirectoryUsageBytes(filepath.Join(t.TempDir(), "not-created", "leaf"))
	if err != nil {
		t.Fatal(err)
	}
	if used != 0 {
		t.Fatalf("missing run directory usage = %d, want 0", used)
	}
}

func writeCgroupV2Memory(t *testing.T, dir, maximum, current, inactive string) {
	t.Helper()
	files := map[string]string{
		"memory.max":     maximum + "\n",
		"memory.current": current + "\n",
		"memory.stat":    "inactive_file " + inactive + "\n",
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
