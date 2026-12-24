// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"context"
	"io"
	"net"
	gohttp "net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDrainServer 按滚动发布的顺序驱动真实连接：停机开始后到达的新请求和已在执行的请求都要得到完整响应，
// 之后端口关闭；超过上限仍未结束的请求不能让停机无限等待。
func TestDrainServer(t *testing.T) {
	start := func(t *testing.T) (server *gohttp.Server, addr string, entered chan struct{}, release chan struct{}) {
		entered, release = make(chan struct{}, 1), make(chan struct{})
		mux := gohttp.NewServeMux()
		mux.HandleFunc("/fast", func(w gohttp.ResponseWriter, _ *gohttp.Request) { _, _ = io.WriteString(w, "fast") })
		mux.HandleFunc("/slow", func(w gohttp.ResponseWriter, _ *gohttp.Request) {
			entered <- struct{}{}
			<-release
			_, _ = io.WriteString(w, "slow")
		})
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		server = &gohttp.Server{Handler: mux}
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })
		return server, listener.Addr().String(), entered, release
	}
	// 每次都新建连接，和刚被 Service 转发过来的请求一样。
	get := func(url string) (string, error) {
		client := &gohttp.Client{Transport: &gohttp.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
		resp, err := client.Get(url)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}
	type answer struct {
		body string
		err  error
	}

	t.Run("requests before the port closes are answered", func(t *testing.T) {
		server, addr, entered, release := start(t)
		slow := make(chan answer, 1)
		go func() {
			body, err := get("http://" + addr + "/slow")
			slow <- answer{body, err}
		}()
		<-entered

		drained := make(chan error, 1)
		begin := time.Now()
		go func() { drained <- drainServer(server, 500*time.Millisecond, 10*time.Second) }()
		time.Sleep(100 * time.Millisecond)
		body, err := get("http://" + addr + "/fast")
		require.NoError(t, err, "a new connection during the delay is served")
		assert.Equal(t, "fast", body)
		require.Less(t, time.Since(begin), 500*time.Millisecond, "the request above ran inside the delay")

		require.Eventually(t, func() bool {
			_, err := net.DialTimeout("tcp", addr, time.Second)
			return err != nil
		}, 5*time.Second, 20*time.Millisecond, "the port closes after the delay")
		select {
		case err = <-drained:
			t.Fatalf("drain returned %v while a request was running", err)
		default:
		}

		close(release)
		got := <-slow
		require.NoError(t, got.err, "the running request is not cut")
		assert.Equal(t, "slow", got.body)
		assert.NoError(t, <-drained)
	})

	t.Run("a request that never ends does not hold the stop", func(t *testing.T) {
		server, addr, entered, release := start(t)
		defer close(release)
		go func() { _, _ = get("http://" + addr + "/slow") }()
		<-entered
		assert.ErrorIs(t, drainServer(server, 0, 100*time.Millisecond), context.DeadlineExceeded)
	})
}
