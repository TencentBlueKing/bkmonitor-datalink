// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris || zos
// +build aix darwin dragonfly freebsd linux netbsd openbsd solaris zos

package gse

const (
	// defaultGSEPath : default gse ipc path
	defaultGSEPath = "/usr/local/gse/gseagent/ipc.state.report"
	unixType       = "unix"
)

// GseLinuxConnection : gse socket struct on Unix platforms.
type GseLinuxConnection struct {
	lockedConnHolder
	agentInfo AgentInfo
}

// NewGseConnection : create a gse client
// host set to default gse ipc path, different from linux and windows
func NewGseConnection() *GseLinuxConnection {
	return &GseLinuxConnection{
		lockedConnHolder: lockedConnHolder{
			host:        defaultGSEPath,
			netType:     unixType,
			dialTimeout: defaultDialTimeout,
		},
	}
}
