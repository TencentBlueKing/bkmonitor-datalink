// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License").

//go:build linux

package executor

import (
	"os"
	"path/filepath"
	"reflect"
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
	// Beat 自己在容器里、看不到宿主的 cgroup 命名空间时，其他容器的进程就是这种路径。
	mount.Root = "/"
	if got, ok := resolveCgroupMountPath(mount, "/../pod-2/container-1"); ok {
		t.Fatalf("resolveCgroupMountPath() = %q for a cgroup outside the namespace", got)
	}
}

// 有 memory cgroup 却定位不到它的目录时要报错，不能当成没有上限放行。
func TestDiscoverCgroupMemoryLocationReportsHiddenCgroups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cgroup")
	for _, test := range []struct {
		raw     string
		wantErr bool
	}{
		{raw: "4:memory:/../pod-2/container-1\n0::/../pod-2/container-1\n", wantErr: true},
		{raw: "0::/../pod-2/container-1\n", wantErr: true},
		{raw: "3:cpu,cpuacct:/pod-2\n"},
	} {
		if err := os.WriteFile(path, []byte(test.raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if location, err := discoverCgroupMemoryLocation(path); (err != nil) != test.wantErr || location != nil {
			t.Errorf("discoverCgroupMemoryLocation(%q) = %+v, %v", test.raw, location, err)
		}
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

// hybrid 模式同时挂着 cgroup v1 与 cgroup2，memory 控制器在 v1：先看 cgroup2 会读不到 memory.max、误判成
// 没有上限，资源保护就拦不住 Beat 被自己的 cgroup OOM。
func TestLocateCgroupMemoryFollowsTheMemoryController(t *testing.T) {
	v1 := &mountinfo.Info{FSType: "cgroup", VFSOptions: "rw,memory", Root: "/", Mountpoint: "/sys/fs/cgroup/memory"}
	cpu := &mountinfo.Info{FSType: "cgroup", VFSOptions: "rw,cpu,cpuacct", Root: "/", Mountpoint: "/sys/fs/cgroup/cpu"}
	v2 := &mountinfo.Info{FSType: "cgroup2", VFSOptions: "rw", Root: "/", Mountpoint: "/sys/fs/cgroup/unified"}
	for _, test := range []struct {
		name           string
		mounts         []*mountinfo.Info
		v2Path, v1Path string
		want           *cgroupMemoryLocation
	}{
		{name: "hybrid", mounts: []*mountinfo.Info{v2, cpu, v1}, v2Path: "/beat", v1Path: "/collector-beat",
			want: &cgroupMemoryLocation{version: 1, mountpoint: v1.Mountpoint, path: "/sys/fs/cgroup/memory/collector-beat"}},
		{name: "legacy", mounts: []*mountinfo.Info{cpu, v1}, v1Path: "/collector-beat",
			want: &cgroupMemoryLocation{version: 1, mountpoint: v1.Mountpoint, path: "/sys/fs/cgroup/memory/collector-beat"}},
		{name: "unified", mounts: []*mountinfo.Info{v2}, v2Path: "/beat",
			want: &cgroupMemoryLocation{version: 2, mountpoint: v2.Mountpoint, path: "/sys/fs/cgroup/unified/beat"}},
		// 上限在 v1 却看不到它的挂载点，不能退回 cgroup2：那边没有上限。
		{name: "hybrid without the v1 mount", mounts: []*mountinfo.Info{v2, cpu}, v2Path: "/beat", v1Path: "/collector-beat"},
		{name: "no memory controller", mounts: []*mountinfo.Info{cpu}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := locateCgroupMemory(test.mounts, test.v2Path, test.v1Path)
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("locateCgroupMemory() = %+v, want %+v", got, test.want)
			}
		})
	}
}

// ProcessMemory 取宿主可用内存与 cgroup 各层余量中最小的一个，并说明是哪一层。
func TestProcessMemoryRoom(t *testing.T) {
	mountpoint := t.TempDir()
	leaf := filepath.Join(mountpoint, "pod", "container")
	if err := os.MkdirAll(leaf, 0o700); err != nil {
		t.Fatal(err)
	}
	writeCgroupV2Memory(t, mountpoint, "max", "0", "0")
	writeCgroupV2Memory(t, filepath.Dir(leaf), "4096000", "2048000", "0")
	writeCgroupV2Memory(t, leaf, "2048000", "1536000", "102400")
	location := &cgroupMemoryLocation{version: 2, mountpoint: mountpoint, path: leaf}
	meminfo := filepath.Join(t.TempDir(), "meminfo")
	for _, test := range []struct {
		name     string
		host     string
		location *cgroupMemoryLocation
		want     MemoryRoom
	}{
		{name: "container", host: "10000", location: location, want: MemoryRoom{Available: 614400, Cgroup: leaf, Limit: 2048000}},
		{name: "host is tighter", host: "500", location: location, want: MemoryRoom{Available: 500 * 1024}},
		{name: "no cgroup", host: "10000", want: MemoryRoom{Available: 10000 * 1024}},
		{name: "unlimited cgroup", host: "10000", location: &cgroupMemoryLocation{version: 2, mountpoint: mountpoint, path: mountpoint},
			want: MemoryRoom{Available: 10000 * 1024}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(meminfo, []byte("MemAvailable: "+test.host+" kB\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			memory := &ProcessMemory{meminfoPath: meminfo, location: test.location}
			if got, err := memory.Room(); err != nil || got != test.want {
				t.Fatalf("Room() = %+v, %v, want %+v", got, err, test.want)
			}
		})
	}
	if room, err := NewProcessMemory(int32(os.Getpid())); err != nil {
		t.Fatal(err)
	} else if got, err := room.Room(); err != nil || got.Available == 0 {
		t.Fatalf("Room() of this process = %+v, %v", got, err)
	}
}

// cgroup v2 的根节点没有 memory.max，未启用 memory 控制器的子树同样没有。这表示
// 该层不设限制，必须降级为宿主 MemAvailable 且不报错，否则会丢掉其他层级的真实限制。
func TestCgroupLevelMemoryCountsTheFileCacheAsAvailable(t *testing.T) {
	for version, files := range map[int]map[string]string{
		// v1 取含下级 cgroup 的 total_ 统计，与 usage 的口径一致。
		1: {
			"memory.limit_in_bytes": "1000",
			"memory.usage_in_bytes": "900",
			"memory.stat":           "inactive_file 1\nactive_file 2\ntotal_inactive_file 100\ntotal_active_file 500\n",
		},
		2: {
			"memory.max":     "1000",
			"memory.current": "900",
			"memory.stat":    "anon 200\nfile 600\ninactive_file 100\nactive_file 500\n",
		},
	} {
		dir := t.TempDir()
		for name, value := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if available, limited, err := readCgroupLevelMemory(version, dir); err != nil || !limited || available != 700 {
			t.Errorf("readCgroupLevelMemory(v%d) = %d, %t, %v, want 700 with only 300 not reclaimable", version, available, limited, err)
		}
	}
}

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
