// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package perf

import (
	"debug/elf"
	"path/filepath"
	"testing"
)

// 垫片会被预加载进宿主机自带的 perf：只能引用 glibc 导出的 __poll，不能带依赖库或符号版本，
// 否则在 glibc 较老的机器上 perf 无法启动；栈也必须声明为不可执行。
func TestPollFixLibrariesOnlyNeedGlibcPoll(t *testing.T) {
	for name, machine := range map[string]elf.Machine{
		"libpollfix_amd64.so": elf.EM_X86_64,
		"libpollfix_arm64.so": elf.EM_AARCH64,
	} {
		t.Run(name, func(t *testing.T) {
			file, err := elf.Open(filepath.Join("pollfix", name))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if file.Class != elf.ELFCLASS64 || file.Type != elf.ET_DYN || file.Machine != machine {
				t.Fatalf("class=%s type=%s machine=%s, want a 64-bit %s shared object",
					file.Class, file.Type, file.Machine, machine)
			}
			libraries, err := file.ImportedLibraries()
			if err != nil || len(libraries) != 0 {
				t.Fatalf("needed libraries = %v (%v), want none", libraries, err)
			}
			imported, err := file.ImportedSymbols()
			if err != nil {
				t.Fatal(err)
			}
			if len(imported) != 1 || imported[0].Name != "__poll" || imported[0].Version != "" {
				t.Fatalf("imported symbols = %+v, want only an unversioned __poll", imported)
			}

			symbols, err := file.DynamicSymbols()
			if err != nil {
				t.Fatal(err)
			}
			var exported []elf.Symbol
			for _, symbol := range symbols {
				if symbol.Section == elf.SHN_UNDEF {
					if symbol.Name != "__poll" {
						t.Fatalf("undefined symbol %q, only __poll may be left to the loader", symbol.Name)
					}
					continue
				}
				exported = append(exported, symbol)
			}
			if len(exported) != 1 || exported[0].Name != "poll" ||
				elf.ST_TYPE(exported[0].Info) != elf.STT_FUNC || elf.ST_BIND(exported[0].Info) != elf.STB_GLOBAL {
				t.Fatalf("exported symbols = %+v, want only the global function poll", exported)
			}

			nonExecutableStack := false
			for _, prog := range file.Progs {
				if prog.Type == elf.PT_GNU_STACK {
					nonExecutableStack = prog.Flags&elf.PF_X == 0
				}
			}
			if !nonExecutableStack {
				t.Fatal("the library must declare a non-executable stack")
			}
		})
	}
}
