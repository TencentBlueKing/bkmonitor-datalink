// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sourcepull

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shopify/sarama"
	"github.com/jinzhu/gorm"
	_ "github.com/jinzhu/gorm/dialects/mysql"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/service"
)

func TestInstancePull(t *testing.T) {
	var pages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages = append(pages, r.URL.Query().Get("page"))
		if r.URL.Query().Get("begin") != "810" || r.Header.Get("Authorization") != "Bearer secret" {
			http.Error(w, "bad request", 400)
			return
		}
		fmt.Fprint(w, `{"count":2,"items":[{"name":"alert"}]}`)
	}))
	defer server.Close()
	inst := instance{
		DataID:   42,
		PluginID: "sample",
		IngestConfig: `{
			"url":"{{ endpoint }}","interval":"60","events_path":"items","multiple_events":true,
			"pagination":{"type":"page_number","option":{"page_size":1,"total_path":"count"}},
			"query_params":[{"key":"page","value":"{{page}}","is_enabled":true},{"key":"begin","value":"{{begin_time}}","is_enabled":true}],
			"authorize":{"auth_type":"bearer_token","auth_config":{"token":"{{token}}"}}
		}`,
		ConfigParams: fmt.Sprintf(`[{"field":"endpoint","value":%q},{"field":"token","value":"","default_value":"secret"}]`, server.URL),
	}
	cfg, err := inst.plugin()
	require.NoError(t, err)
	payload, err := pull(context.Background(), inst, cfg, time.Unix(820, 0), time.Unix(960, 0))
	require.NoError(t, err)
	require.Equal(t, []string{"1", "2"}, pages)
	messages, err := payload.CleanEachEvent()
	require.NoError(t, err)
	require.Len(t, messages, 2)
	var record struct {
		DataID int    `json:"bk_data_id"`
		Plugin string `json:"bk_plugin_id"`
		Data   []map[string]string
	}
	require.NoError(t, json.Unmarshal(messages[0], &record))
	require.Equal(t, 42, record.DataID)
	require.Equal(t, "sample", record.Plugin)
	require.Equal(t, "alert", record.Data[0]["name"])
	require.NotEmpty(t, record.Data[0]["__bk_event_id__"])
	cfg.EventsPath = "["
	_, err = pull(context.Background(), inst, cfg, time.Time{}, time.Now())
	require.Error(t, err)
}

func TestPullCancelsHTTPRequest(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	i := instance{DataID: 42, PluginID: "sample", ConfigParams: "[]", IngestConfig: fmt.Sprintf(`{"url":%q}`, server.URL)}
	cfg, err := i.plugin()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := pull(ctx, i, cfg, time.Time{}, time.Now())
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("HTTP request did not start")
	}
	cancel()
	select {
	case err := <-result:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("pull did not stop")
	}
}

func TestRunFromMySQLToKafka(t *testing.T) {
	dsn := os.Getenv("BMW_FTA_TEST_DSN")
	if dsn == "" {
		t.Skip("set BMW_FTA_TEST_DSN to run with MySQL temporary tables")
	}
	db, err := gorm.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.DB().SetMaxOpenConns(1)
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 1).SetLeader("events", 0, 1),
		"ProduceRequest":  sarama.NewMockProduceResponse(t).SetError("events", 0, sarama.ErrNoError),
	})
	host, port, err := net.SplitHostPort(broker.Addr())
	require.NoError(t, err)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			http.Error(w, "temporary failure", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"name":"event"}`)
	}))
	defer server.Close()
	for _, sql := range []string{
		"CREATE TEMPORARY TABLE event_plugin_instance (id INT, plugin_id VARCHAR(64), version VARCHAR(8), is_enabled BOOL, is_deleted BOOL, data_id INT, ingest_config JSON, config_params JSON)",
		"CREATE TEMPORARY TABLE event_plugin (plugin_id VARCHAR(64), version VARCHAR(8), plugin_type VARCHAR(32), is_deleted BOOL)",
		"CREATE TEMPORARY TABLE metadata_datasource (bk_data_id INT PRIMARY KEY, bk_tenant_id VARCHAR(32), mq_cluster_id INT, is_enable BOOL)",
		"CREATE TEMPORARY TABLE metadata_kafkatopicinfo (id INT PRIMARY KEY,bk_data_id INT,topic VARCHAR(128))",
		"CREATE TEMPORARY TABLE metadata_clusterinfo (cluster_id INT PRIMARY KEY,bk_tenant_id VARCHAR(32),domain_name VARCHAR(128),port INT,cluster_type VARCHAR(32))",
		"INSERT INTO event_plugin VALUES ('alerts','1','http_pull',0),('alerts','2','http_push',0)",
		"INSERT INTO metadata_datasource VALUES (42,'tenant',7,1)",
		"INSERT INTO metadata_kafkatopicinfo VALUES (1,42,'events')",
	} {
		require.NoError(t, db.Exec(sql).Error)
	}
	require.NoError(t, db.Exec("INSERT INTO metadata_clusterinfo VALUES (7,'tenant',?,?,'kafka')", host, port).Error)
	for id, version := range []string{"1", "2", "1"} {
		require.NoError(t, db.Exec("INSERT INTO event_plugin_instance VALUES (?,'alerts',?,?,0,42,JSON_OBJECT('url',?,'interval',1),NULL)", id+1, version, id != 2, server.URL).Error)
	}
	var ids []int
	require.NoError(t, sources(db).Pluck("i.id", &ids).Error)
	require.Equal(t, []int{1}, ids)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); run(ctx, db, nil) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("poll process did not stop")
		}
	}()
	require.Eventually(t, func() bool {
		for _, r := range broker.History() {
			if req, ok := r.Request.(*sarama.ProduceRequest); ok {
				return req.RequiredAcks == sarama.WaitForAll
			}
		}
		return false
	}, 10*time.Second, 20*time.Millisecond)
	require.GreaterOrEqual(t, requests.Load(), int32(2))
}

func TestPluginDefaults(t *testing.T) {
	for _, raw := range []string{"", " ", "null", "[]"} {
		i := instance{ConfigParams: raw, IngestConfig: "{}"}
		cfg, err := i.plugin()
		require.NoError(t, err)
		require.Equal(t, 10, cfg.Overlap)
		i.IngestConfig = `{"overlap":0}`
		cfg, err = i.plugin()
		require.NoError(t, err)
		require.Zero(t, cfg.Overlap)
	}
}

func TestPullWindowsShareConnection(t *testing.T) {
	type request struct{ begin, addr string }
	requests := make(chan request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- request{r.URL.Query().Get("begin"), r.RemoteAddr}
		fmt.Fprint(w, "{}")
	}))
	defer server.Close()
	i := instance{IngestConfig: fmt.Sprintf(`{"url":%q,"query_params":[{"key":"begin","value":"{{begin_time}}","is_enabled":true}]}`, server.URL)}
	cfg, err := i.plugin()
	require.NoError(t, err)
	var addr string
	for _, tc := range []struct {
		last time.Time
		want string
	}{
		{time.Time{}, "3530"}, {time.Unix(3540, 0), "3530"}, {time.Unix(3480, 0), "3470"}, {time.Unix(1200, 0), "1800"},
	} {
		_, err := pull(context.Background(), i, cfg, tc.last, time.Unix(3600, 0))
		require.NoError(t, err)
		r := <-requests
		require.Equal(t, tc.want, r.begin)
		if addr != "" {
			require.Equal(t, addr, r.addr)
		}
		addr = r.addr
	}
}

func TestProducerSharedUntilLastInstanceReleases(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 1)})
	pool := &producerPool{entries: make(map[kafkaEndpoint]*pooledProducer)}
	a, b := clusterWriter{pool: pool}, clusterWriter{pool: pool}
	defer a.release()
	defer b.release()
	endpoint := kafkaEndpoint{tenant: "one", clusterID: 7, address: broker.Addr()}
	meta := service.ClusterInfoConsulConfig{}
	p, err := a.producer(endpoint, meta)
	require.NoError(t, err)
	for _, writer := range []*clusterWriter{&a, &b} {
		other, err := writer.producer(endpoint, meta)
		require.NoError(t, err)
		require.Same(t, p, other)
	}
	endpoint.tenant = "two"
	other, err := a.producer(endpoint, meta)
	require.NoError(t, err)
	require.NotSame(t, p, other)
	require.Len(t, pool.entries, 2)
	b.release()
	require.Len(t, pool.entries, 1)
	a.release()
	require.Empty(t, pool.entries)
}

func TestOffsetPullFormAndEventFormats(t *testing.T) {
	for _, tc := range []struct{ format, body, path string }{
		{"json", `{"items":{"name":"alarm"}}`, "items"},
		{"yaml", "items:\n  name: alarm", "items"},
		{"xml", "<items><name>alarm</name></items>", "items"},
		{"text", "alarm", ""},
	} {
		t.Run(tc.format, func(t *testing.T) {
			var offsets []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				u, p, ok := r.BasicAuth()
				if !ok || u != "user" || p != "pass" || r.FormValue("limit") != "2" {
					http.Error(w, "unexpected request", 400)
					return
				}
				offsets = append(offsets, r.FormValue("offset"))
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			i := instance{DataID: 42, PluginID: "sample", IngestConfig: fmt.Sprintf(`{
				"url":%q,"method":"POST","source_format":%q,"events_path":%q,
				"authorize":{"auth_type":"basic_auth","auth_config":{"username":"user","password":"pass"}},
				"body":{"data_type":"x_www_form_urlencoded","params":[
					{"key":"limit","value":"{{limit}}","is_enabled":true},
					{"key":"offset","value":"{{offset}}","is_enabled":true}]},
				"pagination":{"type":"limit_offset","option":{"page_size":2,"max_size":4}}
			}`, server.URL, tc.format, tc.path)}
			cfg, err := i.plugin()
			require.NoError(t, err)
			payload, err := pull(context.Background(), i, cfg, time.Time{}, time.Now())
			require.NoError(t, err)
			require.Equal(t, []string{"0", "2"}, offsets)
			require.Len(t, payload.events, 2)
			key := "name"
			if tc.format == "text" {
				key = "text"
			}
			require.Equal(t, "alarm", payload.events[0][key])
		})
	}
}
