// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package perf

import (
	"math"
	"os"
	"strings"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/tasks/active_profile/executor/procfs"
)

// unknownMountNS 标记读不到 mount namespace 的进程，它的帧不与任何真实 namespace 的帧共用 Location。
const unknownMountNS = math.MaxUint64

type dsoObjectKey struct {
	mountNS uint64
	dso     string
}

// mountNamespaceLocator 按样本进程所在的 mount namespace 决定符号化打开哪个文件。与 Beat
// 同一 namespace 的进程沿用 perf 输出的路径，行为与之前一致；其他 namespace（容器）的进程
// 改走 /proc/<pid>/map_files，宿主上恰好有同名文件时也不会读错。
//
// 不同 mount namespace 不等于看到不同的文件：systemd 的 PrivateTmp、ProtectSystem 等只替换了
// 少数挂载点，httpd、php-fpm 这类服务的库与 Beat 看到的是同一个文件。录制之前按 maps 记下的
// 设备号与 inode 逐个核对目标映射的文件，核对一致的路径与 Beat 同一 namespace 的进程完全
// 一样处理；映射的文件全部一致的 namespace，录制期间才加载的库也按同样方式处理。
//
// 其他 namespace 的进程在转换时已经退出，就拿不到它映射的文件，perf 也只能按宿主上的同名路径
// 解析，两边的符号都不可信，这些帧记为未知。录制期间新建、转换时已经退出的子进程读不到
// namespace：目标都在 Beat 的 namespace 或与 Beat 看到同样文件的 namespace 里时按 Beat 同一
// namespace 处理，否则同样记为未知。
type mountNamespaceLocator struct {
	self uint64
	// foreignTarget 表示有目标在看到不同文件的 namespace 里。
	foreignTarget bool
	namespaces    map[int64]uint64
	// hostFiles 是录制前按 namespace 核对过的路径：值表示该路径在 Beat 视角下是同一个文件。
	hostFiles map[uint64]map[string]bool
	// hostView 标记映射的文件全部核对一致的 namespace。
	hostView map[uint64]bool
	// mappedFiles 缓存进程在转换时映射的文件，进程已退出或 PID 已被其他 namespace 的进程复用时为 nil。
	mappedFiles map[int64]procfs.MappedFiles
	// objects 让同一 namespace 里的同一路径只对应一个文件，多个进程共用 ELF 解析器与符号缓存。
	objects map[dsoObjectKey]dsoObject
}

// newMountNamespaceLocator 在录制之前、目标确认存活时记下它们的 mount namespace，并核对其他
// namespace 里的目标映射的文件：namespace 与映射在录制结束后可能已经读不到了。读不到 Beat
// 自身的 namespace 时（3.8 以下内核没有 ns/mnt）返回 nil，转换沿用 perf 输出的路径。
func newMountNamespaceLocator(targets []int32) dsoLocator {
	self, err := procfs.MountNamespace(int32(os.Getpid()))
	if err != nil {
		return nil
	}
	locator := &mountNamespaceLocator{
		self:        self,
		namespaces:  make(map[int64]uint64, len(targets)),
		hostFiles:   make(map[uint64]map[string]bool),
		hostView:    make(map[uint64]bool),
		mappedFiles: make(map[int64]procfs.MappedFiles),
		objects:     make(map[dsoObjectKey]dsoObject),
	}
	hostIDs := make(map[string]*procfs.FileID)
	for _, pid := range targets {
		if namespace := locator.namespace(int64(pid)); namespace != self && namespace != unknownMountNS {
			locator.recordHostFiles(pid, namespace, hostIDs)
		}
	}
	for _, sameView := range locator.hostView {
		if !sameView {
			locator.foreignTarget = true
		}
	}
	return locator
}

// recordHostFiles 核对 pid 映射的文件在 Beat 视角下是否是同一个文件。hostIDs 缓存 Beat 视角下
// 各路径的身份，stat 失败时为 nil。读不到映射时无从确认，该 namespace 不算与 Beat 视角一致。
func (l *mountNamespaceLocator) recordHostFiles(pid int32, namespace uint64, hostIDs map[string]*procfs.FileID) {
	files := l.hostFiles[namespace]
	if files == nil {
		files = make(map[string]bool)
		l.hostFiles[namespace] = files
		l.hostView[namespace] = true
	}
	mapped, err := procfs.ReadMappedFileIDs(pid)
	if err != nil || len(mapped) == 0 {
		l.hostView[namespace] = false
		return
	}
	for path, state := range mapped {
		host, statted := hostIDs[path]
		if !statted {
			if id, statErr := procfs.StatFileID(path); statErr == nil {
				host = &id
			}
			hostIDs[path] = host
		}
		same := !state.Deleted && host != nil && *host == state.ID
		if previous, checked := files[path]; checked {
			same = same && previous
		}
		files[path] = same
		if !same {
			l.hostView[namespace] = false
		}
	}
}

// sameAsHost 判断 namespace 里的 dso 是否就是 Beat 视角下同一路径的文件：录制前核对过的路径
// 以核对结果为准，其他路径（录制期间才加载的库）按该 namespace 映射的文件是否全部一致判断。
// 带 (deleted) 的 DSO 在宿主上的同名路径已经不是它。
func (l *mountNamespaceLocator) sameAsHost(namespace uint64, dso string) bool {
	if namespace == unknownMountNS || strings.HasSuffix(dso, " (deleted)") {
		return false
	}
	if same, checked := l.hostFiles[namespace][dso]; checked {
		return same
	}
	return l.hostView[namespace]
}

func (l *mountNamespaceLocator) locate(pid int64, dso string) dsoObject {
	namespace := l.namespace(pid)
	if namespace == l.self || (namespace == unknownMountNS && !l.foreignTarget) || l.sameAsHost(namespace, dso) {
		return dsoObject{path: dso}
	}
	if namespace == unknownMountNS {
		return dsoObject{mountNS: unknownMountNS, perfSymbolUnreliable: true}
	}
	files, alive := l.processFiles(pid, namespace)
	key := dsoObjectKey{mountNS: namespace, dso: dso}
	object, ok := l.objects[key]
	if !ok {
		object = dsoObject{path: files.Entry(dso), mountNS: namespace}
		// 找不到时不缓存：同一 namespace 里的其他进程可能还映射着这个文件。
		if object.path != "" {
			// dso 引用的是 perf script 的整行，留存前复制。
			key.dso = strings.Clone(dso)
			l.objects[key] = object
		}
	}
	object.perfSymbolUnreliable = !alive
	return object
}

func (l *mountNamespaceLocator) namespace(pid int64) uint64 {
	if namespace, ok := l.namespaces[pid]; ok {
		return namespace
	}
	namespace, err := procfs.MountNamespace(int32(pid))
	if err != nil {
		namespace = unknownMountNS
	}
	l.namespaces[pid] = namespace
	return namespace
}

// processFiles 读取进程在转换时映射的文件，每个进程只读一次。进程已经退出、或 PID 已被其他
// namespace 的进程复用时返回 false。
func (l *mountNamespaceLocator) processFiles(pid int64, namespace uint64) (procfs.MappedFiles, bool) {
	files, ok := l.mappedFiles[pid]
	if !ok {
		if current, err := procfs.MountNamespace(int32(pid)); err == nil && current == namespace {
			files, _ = procfs.ReadMappedFiles(int32(pid))
		}
		l.mappedFiles[pid] = files
	}
	return files, files != nil
}
