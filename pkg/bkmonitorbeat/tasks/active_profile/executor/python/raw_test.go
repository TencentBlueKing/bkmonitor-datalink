// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package python

import (
	"reflect"
	"testing"
)

func TestParseRawLine(t *testing.T) {
	for _, test := range []struct {
		name   string
		line   string
		frames []rawFrame
		count  int64
	}{
		{
			name: "plain stack",
			line: "<module> (/srv/app/main.py:36);cpu_loop (/srv/app/main.py:27);hot (/srv/app/main.py:6) 219",
			frames: []rawFrame{
				{Name: "<module>", File: "/srv/app/main.py", Line: 36},
				{Name: "cpu_loop", File: "/srv/app/main.py", Line: 27},
				{Name: "hot", File: "/srv/app/main.py", Line: 6},
			},
			count: 219,
		},
		{
			name: "qualified names from python 3.11+",
			line: "Thread._bootstrap (/usr/lib64/python3.11/threading.py:1002);Event.wait (/usr/lib64/python3.11/threading.py:629) 499",
			frames: []rawFrame{
				{Name: "Thread._bootstrap", File: "/usr/lib64/python3.11/threading.py", Line: 1002},
				{Name: "Event.wait", File: "/usr/lib64/python3.11/threading.py", Line: 629},
			},
			count: 499,
		},
		{
			// 实测：路径里的 ";" 会把一帧切成两段，路径里的空格与括号也要保留。
			name: "semicolon, space and parentheses in the path",
			line: "<module> (/w/odd dir/we;ird (x).py:20);rec (/w/odd dir/we;ird (x).py:10) 7",
			frames: []rawFrame{
				{Name: "<module>", File: "/w/odd dir/we;ird (x).py", Line: 20},
				{Name: "rec", File: "/w/odd dir/we;ird (x).py", Line: 10},
			},
			count: 7,
		},
		{
			name: "frames without line or file",
			line: "<module> (<string>:1);builtin (native);anonymous 3",
			frames: []rawFrame{
				{Name: "<module>", File: "<string>", Line: 1},
				{Name: "builtin", File: "native"},
				{Name: "anonymous"},
			},
			count: 3,
		},
		{
			// 实测：线程当时没有 Python 帧时 py-spy 输出只有次数的一行。
			name:  "empty stack",
			line:  " 5",
			count: 5,
		},
		{
			name: "colon in a windows-like path keeps the line",
			line: "main (C:/app/main.py:5) 1",
			frames: []rawFrame{
				{Name: "main", File: "C:/app/main.py", Line: 5},
			},
			count: 1,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			frames, count, err := parseRawLine(test.line, nil)
			if err != nil {
				t.Fatalf("parseRawLine() error = %v", err)
			}
			if count != test.count || !reflect.DeepEqual(frames, test.frames) {
				t.Fatalf("parseRawLine() = %+v, %d; want %+v, %d", frames, count, test.frames, test.count)
			}
		})
	}
}

func TestParseRawLineRejectsMalformed(t *testing.T) {
	for _, line := range []string{
		"",
		"219",
		"main (/a.py:1) not-a-number",
		"main (/a.py:1) 0",
		"main (/a.py:1) -3",
		"main (/a.py:1",
		"main (/a.py:1);broken (/b.py 2",
		";main (/a.py:1) 2",
	} {
		if frames, count, err := parseRawLine(line, nil); err == nil {
			t.Errorf("parseRawLine(%q) = %+v, %d; want an error", line, frames, count)
		}
	}
}
