// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sourcepush

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/Shopify/sarama"
	"github.com/jinzhu/gorm"
	_ "github.com/jinzhu/gorm/dialects/mysql"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
)

func TestRefreshRetriesFailedClusterOnlyNextRound(t *testing.T) {
	failed := storage.ClusterInfo{ClusterID: 1, BkTenantID: "a"}
	healthy := storage.ClusterInfo{ClusterID: 1, BkTenantID: "b"}
	sources := []*source{
		{PluginID: "one", ClusterID: 1, cluster: failed, Token: "first"},
		{PluginID: "two", ClusterID: 1, cluster: failed, Token: "second"},
		{PluginID: "three", ClusterID: 1, cluster: healthy, Token: "third"},
	}
	attempts := 0
	open := func(cluster *storage.ClusterInfo) (*publisher, error) {
		if *cluster == failed {
			attempts++
			if attempts == 1 {
				return nil, errors.New("unavailable")
			}
		}
		return &publisher{}, nil
	}

	var r Receiver
	active := publishers{}
	r.refreshRoutes(sources, active, open)
	require.Equal(t, 1, attempts)
	require.NotContains(t, active, failed)
	require.Len(t, r.routes, 1)
	require.Same(t, sources[2], r.routes["three"]["third"])

	r.refreshRoutes(sources, active, open)
	require.Equal(t, 2, attempts)
	require.Len(t, r.routes, 3)
	require.Same(t, sources[0].output, sources[1].output)
}

func TestRefreshHTTPReceivers(t *testing.T) {
	dsn := os.Getenv("BMW_FTA_TEST_DSN")
	if dsn == "" {
		t.Skip("set BMW_FTA_TEST_DSN for MySQL temporary tables")
	}
	db, err := gorm.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.DB().SetMaxOpenConns(1)
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 1).SetLeader("events", 0, 1),
		"ProduceRequest":  sarama.NewMockProduceResponse(t).SetVersion(2).SetError("events", 0, sarama.ErrNoError),
	})
	host, port, err := net.SplitHostPort(broker.Addr())
	require.NoError(t, err)
	for _, stmt := range []string{
		"CREATE TEMPORARY TABLE event_plugin_instance (id INT,plugin_id VARCHAR(64),version VARCHAR(8),bk_biz_id INT,is_enabled BOOL,is_deleted BOOL,data_id INT)",
		"CREATE TEMPORARY TABLE event_plugin (plugin_id VARCHAR(64),version VARCHAR(8),plugin_type VARCHAR(32),is_deleted BOOL)",
		"CREATE TEMPORARY TABLE metadata_datasource (bk_data_id INT PRIMARY KEY,bk_tenant_id VARCHAR(32),mq_cluster_id INT,is_enable BOOL,etl_config VARCHAR(32),token VARCHAR(64))",
		"CREATE TEMPORARY TABLE metadata_kafkatopicinfo (bk_data_id INT,topic VARCHAR(128))",
		"CREATE TEMPORARY TABLE metadata_datasourceoption (bk_data_id INT,bk_tenant_id VARCHAR(32),name VARCHAR(32),value TEXT)",
		"CREATE TEMPORARY TABLE metadata_clusterinfo (cluster_id INT,bk_tenant_id VARCHAR(32),domain_name VARCHAR(128),port INT,cluster_type VARCHAR(32),username TEXT,password TEXT,is_ssl_verify BOOL,ssl_insecure_skip_verify BOOL,ssl_certificate_authorities TEXT,ssl_certificate TEXT,ssl_certificate_key TEXT)",
		"INSERT INTO event_plugin VALUES ('alarm','1','http_push',0),('alarm','2','http_pull',0)",
		"INSERT INTO event_plugin_instance VALUES (1,'alarm','1',0,1,0,42),(2,'alarm','1',9,1,0,43),(3,'alarm','2',9,1,0,44)",
		"INSERT INTO metadata_datasource VALUES (42,'a',1,1,'bk_fta_event','first'),(43,'a',1,1,'bk_fta_event','second'),(44,'a',1,1,'bk_fta_event','third')",
		"INSERT INTO metadata_kafkatopicinfo VALUES (42,'events'),(43,'events'),(44,'events')",
		"INSERT INTO metadata_datasourceoption VALUES (42,'a','events_path','events'),(42,'a','multiple_events','true'),(42,'other','events_path','wrong'),(43,'a','source_format','text')",
	} {
		require.NoError(t, db.Exec(stmt).Error)
	}
	require.NoError(t, db.Exec("INSERT INTO metadata_clusterinfo(cluster_id,bk_tenant_id,domain_name,port,cluster_type) VALUES(1,'other','wrong',9092,'kafka'),(1,'a',?,?,'kafka')", host, port).Error)
	var r Receiver
	active := publishers{}
	defer func() {
		for _, p := range active {
			p.close()
		}
	}()
	require.NoError(t, r.refresh(db, active))
	require.Len(t, active, 1)
	require.Len(t, r.routes, 2)
	first := r.routes["alarm"]["first"]
	require.Same(t, first.output, r.routes["alarm_43"]["second"].output)
	require.Equal(t, host, first.cluster.DomainName)
	post(t, &r, "/event/alarm_44", "third", "{}", 404)
	post(t, &r, "/event/alarm_43", "first", "{}", 401)
	post(t, &r, "/event/alarm/", "first", `{"events":[{"name":"one"}]}`, 200)
	post(t, &r, "/event/alarm_43?ignore_result=true", "second", "alarm", 200)
	require.Eventually(t, func() bool {
		n := 0
		for _, h := range broker.History() {
			if req, ok := h.Request.(*sarama.ProduceRequest); ok && req.RequiredAcks == sarama.WaitForAll {
				n++
			}
		}
		return n == 2
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, db.Exec("UPDATE metadata_datasource SET token='updated' WHERE bk_data_id=42").Error)
	require.NoError(t, db.Exec("UPDATE event_plugin_instance SET is_enabled=0 WHERE id=2").Error)
	require.NoError(t, r.refresh(db, active))
	require.Same(t, first.output, r.routes["alarm"]["updated"].output)
	post(t, &r, "/event/alarm_43", "second", "alarm", 404)
	post(t, &r, "/event/alarm", "first", "{}", 401)
	post(t, &r, "/event/alarm?debug=1", "updated", `{"events":[]}`, 200)
	require.NoError(t, db.Exec("UPDATE metadata_datasource SET is_enable=0").Error)
	require.NoError(t, r.refresh(db, active))
	require.Empty(t, active)
	post(t, &r, "/event/alarm", "updated", "{}", 404)
}
