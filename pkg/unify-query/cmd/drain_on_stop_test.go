// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cmd

import (
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

// TestRootCommandDrainsTrafficOnSIGTERM 起真实进程验证停机顺序：收到 SIGTERM 后先继续接收新连接，再关端口并等进行中的
// 请求答完，最后才停其他服务、正常退出。
func TestRootCommandDrainsTrafficOnSIGTERM(t *testing.T) {
	const otherServicesStopped = "space router loop exit"
	// 正文在端口关闭之后才发完，读超时要放宽到那之后。
	p := startRootProcess(t, miniredis.RunT(t), nil, "redis", "UNIFY-QUERY_HTTP_READ_TIMEOUT=1m")
	processLog := func() string {
		data, err := os.ReadFile(p.logPath)
		require.NoError(t, err)
		return string(data)
	}

	// 进行中的请求：停机前已到达，正文在端口关闭之后才发完。
	body, send := io.Pipe()
	answered := make(chan error, 1)
	go func() {
		response, err := (&http.Client{Timeout: time.Minute}).Post(p.baseURL+"/query/ts", "application/json", body)
		if err == nil {
			_, err = io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
		answered <- err
	}()
	_, err := io.WriteString(send, "{")
	require.NoError(t, err)

	require.NoError(t, p.process.Process.Signal(syscall.SIGTERM))
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	newConnection := func() error {
		response, err := client.Head(p.baseURL + "/")
		if err != nil {
			return err
		}
		response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		return nil
	}
	for signaled := time.Now(); time.Since(signaled) < 3*time.Second; time.Sleep(100 * time.Millisecond) {
		require.NoError(t, newConnection(), "new connections must be served until traffic is switched away")
	}
	require.Eventually(t, func() bool { return newConnection() != nil }, 10*time.Second, 100*time.Millisecond)

	require.Empty(t, answered, "the request must still be in progress when the port is closed")
	require.NotContains(t, processLog(), otherServicesStopped, "queries still run on the other services")
	_, err = io.WriteString(send, "}")
	require.NoError(t, err)
	require.NoError(t, send.Close())
	require.NoError(t, <-answered, "a request received before the stop must be answered")

	select {
	case err := <-p.done:
		p.stopped = true
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("root command did not stop after SIGTERM")
	}
	require.True(t, strings.Contains(processLog(), otherServicesStopped))
}
