// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"errors"
	"strconv"
	"strings"
)

var errMalformedRawLine = errors.New("malformed py-spy raw line")

// rawFrame 是 py-spy raw 输出里的一帧。Line 为 0 表示 py-spy 没有给出行号。
type rawFrame struct {
	Name string
	File string
	Line int64
}

// parseRawLine 解析 py-spy `--format raw` 的一行：`根帧;…;叶帧 <次数>`，每帧是
// `函数名 (文件:行号)`，缺行号时是 `函数名 (文件)`，缺文件时只有函数名。返回的帧按根到叶的
// 顺序，复用 frames 的底层数组。
//
// 次数取最后一个空格之后，所以文件路径里的空格不影响解析。文件路径里的 `;` 会把一帧切成
// 几段：Python 的函数名（含 `<module>`、`Class.method` 这类限定名）不含空格与括号，所以
// 切出来的片段还不是完整的一帧时（有 ` (` 却不以 `)` 结尾），就与下一段拼回去。
//
// 采到的线程当时没有 Python 帧时，py-spy 照样记一行，调用栈为空、只有次数（` 1`），实测
// python_cpu 与 python_wall 每个进程每次录制都会出现。这一行返回空的帧序列，不算畸形。
func parseRawLine(line string, frames []rawFrame) ([]rawFrame, int64, error) {
	frames = frames[:0]
	split := strings.LastIndexByte(line, ' ')
	if split < 0 {
		return frames, 0, errMalformedRawLine
	}
	count, err := strconv.ParseInt(line[split+1:], 10, 64)
	if err != nil || count <= 0 {
		return frames, 0, errMalformedRawLine
	}
	stack := line[:split]
	if stack == "" {
		return frames, count, nil
	}
	start := 0
	for i := 0; i <= len(stack); i++ {
		if i < len(stack) && stack[i] != ';' {
			continue
		}
		fragment := stack[start:i]
		if !completeFrame(fragment) {
			if i == len(stack) {
				return frames, 0, errMalformedRawLine
			}
			continue
		}
		frames = append(frames, parseFrame(fragment))
		start = i + 1
	}
	return frames, count, nil
}

// completeFrame 判断一个片段是不是完整的一帧。函数名不含空格、括号与分号。
func completeFrame(fragment string) bool {
	space := strings.IndexByte(fragment, ' ')
	if space < 0 {
		return fragment != "" && !strings.ContainsAny(fragment, "();")
	}
	if space == 0 || strings.ContainsAny(fragment[:space], "();") {
		return false
	}
	rest := fragment[space+1:]
	return len(rest) >= 2 && rest[0] == '(' && rest[len(rest)-1] == ')'
}

func parseFrame(fragment string) rawFrame {
	space := strings.IndexByte(fragment, ' ')
	if space < 0 {
		return rawFrame{Name: fragment}
	}
	frame := rawFrame{Name: fragment[:space]}
	inner := fragment[space+2 : len(fragment)-1]
	colon := strings.LastIndexByte(inner, ':')
	if colon >= 0 {
		if line, err := strconv.ParseInt(inner[colon+1:], 10, 64); err == nil && line >= 0 {
			frame.File, frame.Line = inner[:colon], line
			return frame
		}
	}
	frame.File = inner
	return frame
}
