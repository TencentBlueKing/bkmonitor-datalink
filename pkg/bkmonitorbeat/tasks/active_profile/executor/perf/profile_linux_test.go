// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

//go:build linux

package perf

import (
	"os"
	"strings"
	"testing"
)

func TestProfileBuilderResolvesFunctionsOfARealExecutable(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	address, ok := addressOf(t, executable, "TestProfileBuilderResolvesFunctionsOfARealExecutable")
	if !ok {
		t.Skip("test function not present in the ELF symbol table")
	}
	builder := newProfileBuilderWithSymbolizer(validPerfConfig(), nil)
	defer builder.close()
	name, _, _, ok := builder.resolve(perfFrame{IP: address, DSO: executable, Object: dsoObject{path: executable}})
	if !ok || !strings.HasSuffix(name, "TestProfileBuilderResolvesFunctionsOfARealExecutable") {
		t.Fatalf("resolve() = %q, %t for the test function at %#x", name, ok, address)
	}
	resolver := builder.getELFResolver(executable)
	if entries, names := resolver.file.SymbolTableBytes(); resolver.functions.Bytes() >= entries+names {
		t.Fatalf("the function index takes %d bytes, as much as the %d byte symbol table", resolver.functions.Bytes(), entries+names)
	}
}
