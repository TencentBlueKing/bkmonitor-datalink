// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package remote

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/require"
)

func TestPrometheusWriterIdleConnection(t *testing.T) {
	closed := make(chan struct{}, 3)
	peers := make(chan string, 3)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		peers <- r.RemoteAddr
		w.WriteHeader(http.StatusNoContent)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	server.Start()
	defer server.Close()
	ctx := context.Background()
	writer := NewPrometheusWriterClient("test", server.URL, nil)
	defer writer.Close(ctx)
	transport := writer.client.Transport.(*http.Transport)
	require.Equal(t, 90*time.Second, transport.IdleConnTimeout)
	transport.IdleConnTimeout = 200 * time.Millisecond

	write := func() string {
		require.NoError(t, writer.WriteBatch(ctx, "test", prompb.WriteRequest{Timeseries: []prompb.TimeSeries{
			{Labels: []prompb.Label{{Name: "__name__", Value: "test_metric"}}, Samples: []prompb.Sample{{Timestamp: 1, Value: 1}}},
		}}))
		return <-peers
	}
	first := write()
	require.Equal(t, first, write())
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("client did not retire idle connection")
	}
	require.NotEqual(t, first, write())
}
