#!/bin/sh
# Tencent is pleased to support the open source community by making
# 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
# Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
# Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
# You may obtain a copy of the License at http://opensource.org/licenses/MIT
# Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
# an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
# specific language governing permissions and limitations under the License.

# 重新生成按架构内嵌的 poll 垫片，需要 clang 与 ld.lld。Beat 以 CGO_ENABLED=0 构建，垫片
# 不在构建时编译，产物与 pollfix.c 一起入库。垫片不引用头文件和 libc，交叉编译不需要 sysroot。
set -eu

cd "$(dirname "$0")"
for target in amd64:x86_64 arm64:aarch64; do
	goarch=${target%%:*}
	clang --target="${target#*:}-linux-gnu" -std=c11 -O2 -Wall -Werror \
		-fPIC -ffreestanding -fno-stack-protector -fno-ident \
		-fno-asynchronous-unwind-tables -fno-unwind-tables \
		-shared -nostdlib -fuse-ld=lld \
		-Wl,--hash-style=both,--build-id=none,-z,noexecstack,--strip-all \
		-o "libpollfix_${goarch}.so" pollfix.c
done
