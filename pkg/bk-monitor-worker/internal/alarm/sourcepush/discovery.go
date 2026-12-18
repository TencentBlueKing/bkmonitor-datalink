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
	"context"
	"time"

	"github.com/jinzhu/gorm"
	"github.com/jmespath/go-jmespath"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/resulttable"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// A refresh owns the producer set. Requests only read the published routes.
type publishers map[storage.ClusterInfo]*publisher

func (r *Receiver) Run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	active := publishers{}
	for {
		session, err := mysql.OpenDBSession()
		if err == nil {
			err = r.refresh(session.DB, active)
		}
		if err != nil {
			logger.Errorf("refresh HTTP event receivers: %v", err)
		}
		select {
		case <-ctx.Done():
			for _, p := range active {
				p.close()
			}
			return
		case <-ticker.C:
		}
	}
}

func (r *Receiver) refresh(db *gorm.DB, active publishers) error {
	sources, err := loadSources(db)
	if err != nil {
		return err
	}
	r.refreshRoutes(sources, active, openPublisher)
	return nil
}

func (r *Receiver) refreshRoutes(sources []*source, active publishers, open func(*storage.ClusterInfo) (*publisher, error)) {
	routes := make(map[string]map[string]*source)
	used := make(publishers)
	failed := make(map[storage.ClusterInfo]bool)
	for _, s := range sources {
		if failed[s.cluster] {
			continue
		}
		p := active[s.cluster]
		if p == nil {
			var err error
			p, err = open(&s.cluster)
			if err != nil {
				failed[s.cluster] = true
				logger.Errorf("open HTTP event producer for cluster %d: %v", s.ClusterID, err)
				continue
			}
			active[s.cluster] = p
		}
		used[s.cluster] = p
		s.output = p
		id := s.id()
		if routes[id] == nil {
			routes[id] = make(map[string]*source)
		}
		routes[id][s.Token] = s
	}
	r.mu.Lock()
	r.routes = routes
	r.mu.Unlock()
	for cluster, p := range active {
		if used[cluster] == nil {
			delete(active, cluster)
			p.close()
		}
	}
}

// Legacy single-tenant rows can carry either an empty tenant or "system".
func tenant(id string) string {
	if id == "" {
		return "system"
	}
	return id
}

func loadSources(db *gorm.DB) ([]*source, error) {
	var instances []*source
	err := db.Table("event_plugin_instance AS i").
		Select("i.plugin_id, i.bk_biz_id, i.data_id, d.bk_tenant_id, d.token, d.mq_cluster_id, t.topic").
		Joins("JOIN event_plugin AS p ON p.plugin_id = i.plugin_id AND p.version = i.version").
		Joins("JOIN metadata_datasource AS d ON d.bk_data_id = i.data_id").
		Joins("JOIN metadata_kafkatopicinfo AS t ON t.bk_data_id = i.data_id").
		Where("i.is_enabled = ? AND i.is_deleted = ? AND p.plugin_type = ? AND p.is_deleted = ?", true, false, "http_push", false).
		Where("d.is_enable = ? AND d.etl_config = ? AND d.token <> ''", true, config.FTAEvent).
		Scan(&instances).Error
	if err != nil || len(instances) == 0 {
		return nil, err
	}

	dataIDs := make([]int, 0, len(instances))
	clusterIDs := make([]uint, 0, len(instances))
	for _, s := range instances {
		dataIDs = append(dataIDs, s.DataID)
		clusterIDs = append(clusterIDs, s.ClusterID)
	}

	// Read the rendered options that Ingester received, not the plugin's parameter templates.
	var options []resulttable.DataSourceOption
	if err := db.Where("bk_data_id IN (?) AND name IN (?)", dataIDs, []string{"source_format", "events_path", "multiple_events", "collect_type"}).Find(&options).Error; err != nil {
		return nil, err
	}
	type key struct {
		tenant string
		id     uint
	}
	settings := make(map[key]map[string]string)
	for _, opt := range options {
		k := key{tenant(opt.BkTenantId), opt.BkDataId}
		if settings[k] == nil {
			settings[k] = make(map[string]string)
		}
		settings[k][opt.Name] = opt.Value
	}

	var clusters []storage.ClusterInfo
	if err := db.Select("cluster_id, bk_tenant_id, cluster_type, domain_name, port, username, password, is_ssl_verify, ssl_insecure_skip_verify, ssl_certificate_authorities, ssl_certificate, ssl_certificate_key").
		Where("cluster_id IN (?) AND cluster_type = ?", clusterIDs, models.StorageTypeKafka).Find(&clusters).Error; err != nil {
		return nil, err
	}
	byID := make(map[key]storage.ClusterInfo)
	for _, cluster := range clusters {
		byID[key{tenant(cluster.BkTenantID), cluster.ClusterID}] = cluster
	}
	var ready []*source
	for _, s := range instances {
		cluster, ok := byID[key{tenant(s.Tenant), s.ClusterID}]
		opt := settings[key{tenant(s.Tenant), uint(s.DataID)}]
		if !ok || opt["collect_type"] == "bk_collector" {
			continue
		}
		s.cluster = cluster
		s.format = opt["source_format"]
		s.multiple = opt["multiple_events"] == "true"
		if path := opt["events_path"]; path != "" {
			s.path, err = jmespath.Compile(path)
			if err != nil {
				logger.Errorf("compile HTTP event path for DataID %d: %v", s.DataID, err)
				continue
			}
		}
		ready = append(ready, s)
	}
	return ready, nil
}
