// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License").

//go:build linux

package executor

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/moby/sys/mountinfo"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const cgroupUnlimitedV1 = uint64(1) << 60

type cgroupMemoryLocation struct {
	version    int
	mountpoint string
	path       string
}

type linuxResourceProbe struct {
	directoryUsageProbe

	meminfoPath    string
	selfCgroupPath string

	cgroupOnce     sync.Once
	cgroupLocation *cgroupMemoryLocation
	cgroupError    error
	cgroupWarnOnce sync.Once
}

func newHostResourceProbe() ResourceProbe {
	return &linuxResourceProbe{
		meminfoPath:    "/proc/meminfo",
		selfCgroupPath: "/proc/self/cgroup",
	}
}

func (p *linuxResourceProbe) MemoryAvailableBytes() (uint64, error) {
	hostAvailable, err := readHostMemoryAvailable(p.meminfoPath)
	if err != nil {
		return 0, err
	}

	p.discoverCgroup()
	if p.cgroupError != nil {
		p.cgroupWarnOnce.Do(func() {
			logger.Warnf("[active_profile] resource guard cgroup memory detection degraded to host MemAvailable: %v", p.cgroupError)
		})
		return hostAvailable, nil
	}
	if p.cgroupLocation == nil {
		return hostAvailable, nil
	}
	cgroupAvailable, limited, err := readCgroupMemoryAvailable(*p.cgroupLocation)
	if err != nil {
		p.cgroupWarnOnce.Do(func() {
			logger.Warnf("[active_profile] resource guard cgroup memory read degraded to host MemAvailable: %v", err)
		})
		return hostAvailable, nil
	}
	if limited && cgroupAvailable < hostAvailable {
		return cgroupAvailable, nil
	}
	return hostAvailable, nil
}

// MemoryLimitBytes 与 MemoryAvailableBytes 一样在 cgroup 探测失败时退化为没有上限。
func (p *linuxResourceProbe) MemoryLimitBytes() uint64 {
	p.discoverCgroup()
	if p.cgroupError != nil || p.cgroupLocation == nil {
		return 0
	}
	limit, err := readCgroupMemoryLimit(*p.cgroupLocation)
	if err != nil {
		return 0
	}
	return limit
}

func (p *linuxResourceProbe) discoverCgroup() {
	p.cgroupOnce.Do(func() {
		p.cgroupLocation, p.cgroupError = discoverCgroupMemoryLocation(p.selfCgroupPath)
	})
}

func readHostMemoryAvailable(path string) (uint64, error) {
	values, err := readMeminfo(path)
	if err != nil {
		return 0, err
	}
	if value, ok := values["MemAvailable"]; ok {
		return kibToBytes(value)
	}

	// Linux < 3.14 may not expose MemAvailable. This approximation follows
	// the same reclaimable-memory shape without counting swap.
	memFree, freeOK := values["MemFree"]
	buffers, buffersOK := values["Buffers"]
	cached, cachedOK := values["Cached"]
	if !freeOK || !buffersOK || !cachedOK {
		return 0, errors.New("/proc/meminfo has neither MemAvailable nor fallback fields")
	}
	available := SaturatingAdd(memFree, buffers)
	available = SaturatingAdd(available, cached)
	available = SaturatingAdd(available, values["SReclaimable"])
	shmem := values["Shmem"]
	if shmem >= available {
		available = 0
	} else {
		available -= shmem
	}
	return kibToBytes(available)
}

func readMeminfo(path string) (map[string]uint64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close()

	values := make(map[string]uint64)
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		value, parseErr := strconv.ParseUint(fields[1], 10, 64)
		if parseErr != nil {
			continue
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", path, err)
	}
	return values, nil
}

func kibToBytes(value uint64) (uint64, error) {
	if value > math.MaxUint64/1024 {
		return 0, errors.New("memory value overflows bytes")
	}
	return value * 1024, nil
}

func discoverCgroupMemoryLocation(cgroupPath string) (*cgroupMemoryLocation, error) {
	raw, err := os.ReadFile(cgroupPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", cgroupPath, err)
	}
	v2Path, v1Path := parseSelfCgroup(string(raw))
	mounts, err := mountinfo.GetMounts(nil)
	if err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	location := locateCgroupMemory(mounts, v2Path, v1Path)
	if location == nil && (v1Path != "" || v2Path != "") {
		return nil, fmt.Errorf("the memory cgroup in %s is not visible here", cgroupPath)
	}
	return location, nil
}

// locateCgroupMemory 找到内存上限所在的 cgroup 目录，找不到时返回 nil。memory 控制器只能挂在 v1 或 v2 的
// 一边：hybrid 模式下进程在两边都有路径，v1 有 memory 这一行就说明上限在 v1，v2 那边读不到
// memory.max，看 v2 会误判成没有上限。
func locateCgroupMemory(mounts []*mountinfo.Info, v2Path, v1Path string) *cgroupMemoryLocation {
	version, path := 2, v2Path
	if v1Path != "" {
		version, path = 1, v1Path
	}
	if path == "" {
		return nil
	}
	for _, mount := range mounts {
		if version == 2 && mount.FSType != "cgroup2" ||
			version == 1 && (mount.FSType != "cgroup" || !commaListContains(mount.VFSOptions, "memory")) {
			continue
		}
		if resolved, ok := resolveCgroupMountPath(mount, path); ok {
			return &cgroupMemoryLocation{version: version, mountpoint: mount.Mountpoint, path: resolved}
		}
	}
	return nil
}

func parseSelfCgroup(raw string) (v2Path, v1MemoryPath string) {
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			v2Path = parts[2]
		}
		if commaListContains(parts[1], "memory") {
			v1MemoryPath = parts[2]
		}
	}
	return v2Path, v1MemoryPath
}

func commaListContains(raw, expected string) bool {
	for _, value := range strings.Split(raw, ",") {
		if strings.TrimSpace(value) == expected {
			return true
		}
	}
	return false
}

func resolveCgroupMountPath(mount *mountinfo.Info, cgroupPath string) (string, bool) {
	// 以 /.. 开头表示那个 cgroup 在本进程的 cgroup 命名空间之外。
	if cgroupPath == "/.." || strings.HasPrefix(cgroupPath, "/../") {
		return "", false
	}
	cgroupPath = filepath.Clean("/" + strings.TrimPrefix(cgroupPath, "/"))
	root := filepath.Clean("/" + strings.TrimPrefix(mount.Root, "/"))
	var relative string
	switch {
	case root == "/":
		relative = strings.TrimPrefix(cgroupPath, "/")
	case cgroupPath == root:
		relative = ""
	case strings.HasPrefix(cgroupPath, root+"/"):
		relative = strings.TrimPrefix(cgroupPath, root+"/")
	default:
		return "", false
	}
	resolved := filepath.Join(mount.Mountpoint, relative)
	if resolved != filepath.Clean(mount.Mountpoint) &&
		!strings.HasPrefix(resolved, filepath.Clean(mount.Mountpoint)+string(os.PathSeparator)) {
		return "", false
	}
	return resolved, true
}

func readCgroupMemoryAvailable(location cgroupMemoryLocation) (uint64, bool, error) {
	room, limited, err := readCgroupMemoryRoom(location)
	return room.Available, limited, err
}

// readCgroupMemoryRoom 返回 cgroup 链路上余量最小的一层，各层都没有上限时 limited 为 false。
func readCgroupMemoryRoom(location cgroupMemoryLocation) (room MemoryRoom, limited bool, err error) {
	room.Available = math.MaxUint64
	err = walkCgroupLevels(location, func(path string) error {
		value, finite, err := readCgroupLevelMemory(location.version, path)
		if err != nil {
			return err
		}
		if finite {
			limited = true
			if value < room.Available {
				room.Available, room.Cgroup = value, path
			}
		}
		return nil
	})
	if err != nil {
		return MemoryRoom{}, false, err
	}
	return room, limited, nil
}

// MemoryRoom 是某一刻还能增长的内存。
type MemoryRoom struct {
	Available uint64
	// Cgroup 是余量最小的那层 cgroup 的目录，由宿主可用内存决定时为空。
	Cgroup string
	// Limit 是 Cgroup 的内存上限。
	Limit uint64
}

// ProcessMemory 读取一个进程还能增长多少内存，供会在目标进程里占用内存的采集方式判断会不会把它推到
// OOM。进程所在的 cgroup 只在创建时查一次。
type ProcessMemory struct {
	meminfoPath string
	location    *cgroupMemoryLocation
}

func NewProcessMemory(pid int32) (*ProcessMemory, error) {
	location, err := discoverCgroupMemoryLocation(filepath.Join("/proc", strconv.FormatInt(int64(pid), 10), "cgroup"))
	if err != nil {
		return nil, err
	}
	return &ProcessMemory{meminfoPath: "/proc/meminfo", location: location}, nil
}

// Room 取宿主可用内存与 cgroup 各层余量中最小的一个，页缓存的扣除方式与资源保护相同。
func (m *ProcessMemory) Room() (MemoryRoom, error) {
	host, err := readHostMemoryAvailable(m.meminfoPath)
	if err != nil {
		return MemoryRoom{}, err
	}
	if m.location == nil {
		return MemoryRoom{Available: host}, nil
	}
	room, limited, err := readCgroupMemoryRoom(*m.location)
	if err != nil {
		return MemoryRoom{}, err
	}
	if !limited || host < room.Available {
		return MemoryRoom{Available: host}, nil
	}
	room.Limit, _, err = readCgroupLevelLimit(m.location.version, room.Cgroup)
	return room, err
}

// readCgroupMemoryLimit 返回 cgroup 链路上最小的有限内存上限，没有上限时为 0。
func readCgroupMemoryLimit(location cgroupMemoryLocation) (uint64, error) {
	var limit uint64
	err := walkCgroupLevels(location, func(path string) error {
		value, finite, err := readCgroupLevelLimit(location.version, path)
		if err != nil {
			return err
		}
		if finite && (limit == 0 || value < limit) {
			limit = value
		}
		return nil
	})
	return limit, err
}

// walkCgroupLevels 从 location 所在层逐级向上访问到挂载点。
func walkCgroupLevels(location cgroupMemoryLocation, visit func(path string) error) error {
	current := filepath.Clean(location.path)
	mountpoint := filepath.Clean(location.mountpoint)
	for {
		if err := visit(current); err != nil {
			return err
		}
		if current == mountpoint {
			return nil
		}
		parent := filepath.Dir(current)
		if parent == current || (parent != mountpoint && !strings.HasPrefix(parent, mountpoint+string(os.PathSeparator))) {
			return fmt.Errorf("cgroup path %s escapes mountpoint %s", current, mountpoint)
		}
		current = parent
	}
}

// readCgroupLevelLimit 读取单层 cgroup 的内存上限。限制文件不存在表示该层不设限制，
// 而不是探测失败：cgroup v2 的根节点本身就没有 memory.max，未启用 memory 控制器的
// 子树同样没有。把这种情况当成错误会让整棵 cgroup 链路被放弃，从而丢掉真实存在于
// 其他层级的限制。
func readCgroupLevelLimit(version int, path string) (uint64, bool, error) {
	if version == 2 {
		maximumRaw, err := readTrimmedFile(filepath.Join(path, "memory.max"))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return 0, false, nil
			}
			return 0, false, err
		}
		if maximumRaw == "max" {
			return 0, false, nil
		}
		maximum, err := strconv.ParseUint(maximumRaw, 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("parse %s/memory.max: %w", path, err)
		}
		return maximum, true, nil
	}

	maximum, err := readUintFile(filepath.Join(path, "memory.limit_in_bytes"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if maximum >= cgroupUnlimitedV1 {
		return 0, false, nil
	}
	return maximum, true, nil
}

// readCgroupLevelMemory 读取单层 cgroup 在限制内的可用内存，该层不设限制时 finite 为 false。
func readCgroupLevelMemory(version int, path string) (uint64, bool, error) {
	maximum, finite, err := readCgroupLevelLimit(version, path)
	if err != nil || !finite {
		return 0, false, err
	}
	if version == 2 {
		current, err := readUintFile(filepath.Join(path, "memory.current"))
		if err != nil {
			return 0, false, err
		}
		return availableFromLimit(maximum, current, readFileCache(path, "")), true, nil
	}

	current, err := readUintFile(filepath.Join(path, "memory.usage_in_bytes"))
	if err != nil {
		return 0, false, err
	}
	// total_ 前缀的统计含下级 cgroup，与 usage 的口径一致。
	cache := readFileCache(path, "total_")
	if cache == 0 {
		cache = readFileCache(path, "")
	}
	return availableFromLimit(maximum, current, cache), true, nil
}

func availableFromLimit(limit, usage, fileCache uint64) uint64 {
	workingSet := usage
	if fileCache < workingSet {
		workingSet -= fileCache
	} else {
		workingSet = 0
	}
	if workingSet >= limit {
		return 0
	}
	return limit - workingSet
}

// readFileCache 返回一层 cgroup 的文件页缓存。碰到内存上限时内核会先回收它们，所以 inactive_file 与 active_file 都算
// 可用，与内核估算 MemAvailable 的口径一致；只算 inactive_file 时，反复读过的文件会被当成已占用，内存充足也会拒绝采集。
// 两项从同一次读取里取，页面在两个链表之间移动时不会重复计入。
func readFileCache(path, prefix string) uint64 {
	file, err := os.Open(filepath.Join(path, "memory.stat"))
	if err != nil {
		return 0
	}
	defer file.Close()
	var cache uint64
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 || (fields[0] != prefix+"inactive_file" && fields[0] != prefix+"active_file") {
			continue
		}
		value, _ := strconv.ParseUint(fields[1], 10, 64)
		cache = SaturatingAdd(cache, value)
	}
	return cache
}

func readUintFile(path string) (uint64, error) {
	raw, err := readTrimmedFile(path)
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	return value, nil
}

func readTrimmedFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return strings.TrimSpace(string(raw)), nil
}
