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
// 其他 namespace 的进程在转换时已经退出，就拿不到它映射的文件，perf 也只能按宿主上的同名路径
// 解析，两边的符号都不可信，这些帧记为未知。录制期间新建、转换时已经退出的子进程读不到
// namespace：目标里没有其他 namespace 的进程就按与 Beat 同一 namespace 处理，否则同样记为未知。
type mountNamespaceLocator struct {
	self          uint64
	foreignTarget bool
	namespaces    map[int64]uint64
	// mappedFiles 缓存进程在转换时映射的文件，进程已退出或 PID 已被其他 namespace 的进程复用时为 nil。
	mappedFiles map[int64]procfs.MappedFiles
	// objects 让同一 namespace 里的同一路径只对应一个文件，多个进程共用 ELF 解析器与符号缓存。
	objects map[dsoObjectKey]dsoObject
}

// newMountNamespaceLocator 在录制之前、目标确认存活时记下它们的 mount namespace：namespace 在
// 进程生命周期内不变，录制结束再读，采样窗口内退出的目标就无从判断。读不到 Beat 自身的
// namespace 时返回 nil，转换沿用 perf 输出的路径。
func newMountNamespaceLocator(targets []int32) dsoLocator {
	self, err := procfs.MountNamespace(int32(os.Getpid()))
	if err != nil {
		return nil
	}
	locator := &mountNamespaceLocator{
		self:        self,
		namespaces:  make(map[int64]uint64, len(targets)),
		mappedFiles: make(map[int64]procfs.MappedFiles),
		objects:     make(map[dsoObjectKey]dsoObject),
	}
	for _, pid := range targets {
		if namespace := locator.namespace(int64(pid)); namespace != self && namespace != unknownMountNS {
			locator.foreignTarget = true
		}
	}
	return locator
}

func (l *mountNamespaceLocator) locate(pid int64, dso string) dsoObject {
	namespace := l.namespace(pid)
	if namespace == l.self || (namespace == unknownMountNS && !l.foreignTarget) {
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
