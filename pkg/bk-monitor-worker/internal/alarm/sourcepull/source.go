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
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Shopify/sarama"
	"github.com/jinzhu/gorm"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/resulttable"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/service"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/ingester/define"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/ingester/poller"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

type instance struct {
	PluginID     string
	DataID       int
	IngestConfig string
	ConfigParams string
}

func sources(db *gorm.DB) *gorm.DB {
	return db.Table("event_plugin_instance AS i").
		Joins("JOIN metadata_datasource AS d ON d.bk_data_id = i.data_id AND d.is_enable = ?", true).
		Joins("JOIN event_plugin AS p ON p.plugin_id = i.plugin_id AND p.version = i.version").
		Where("p.plugin_type = ? AND p.is_deleted = ? AND i.is_enabled = ? AND i.is_deleted = ? AND i.data_id > 0", "http_pull", false, true, false)
}

var parameter = regexp.MustCompile(`{{\s*([A-Za-z_]\w*)\s*}}`)

func (i instance) plugin() (*define.HttpPullPlugin, error) {
	var params []struct {
		Field, Value string
		Default      string `json:"default_value"`
	}
	if raw := strings.TrimSpace(i.ConfigParams); raw != "" {
		if err := json.Unmarshal([]byte(raw), &params); err != nil {
			return nil, err
		}
	}
	values := make(map[string]string, len(params))
	for _, p := range params {
		v := p.Value
		if v == "" {
			v = p.Default
		}
		values[p.Field] = v
	}
	var option map[string]any
	if err := json.Unmarshal([]byte(i.IngestConfig), &option); err != nil {
		return nil, err
	}
	render(option, values)
	for _, key := range []string{"interval", "overlap", "timeout"} {
		if s, ok := option[key].(string); ok {
			n, err := strconv.Atoi(s)
			if err != nil {
				return nil, fmt.Errorf("invalid %s", key)
			}
			option[key] = n
		}
	}
	cfg, err := define.NewHttpPullPlugin(option)
	if err != nil {
		return nil, err
	}
	cfg.PluginID = i.PluginID
	if cfg.Interval <= 0 {
		return nil, fmt.Errorf("invalid pull interval")
	}
	if cfg.Pagination.Type != "" && cfg.Pagination.Option.PageSize <= 0 {
		return nil, fmt.Errorf("invalid pagination page_size")
	}
	return cfg, nil
}

func render(value any, params map[string]string) any {
	switch v := value.(type) {
	case string:
		return parameter.ReplaceAllStringFunc(v, func(token string) string {
			if p, ok := params[parameter.FindStringSubmatch(token)[1]]; ok {
				return p
			}
			return token
		})
	case map[string]any:
		for k, x := range v {
			v[k] = render(x, params)
		}
	case []any:
		for k, x := range v {
			v[k] = render(x, params)
		}
	}
	return value
}

func pull(ctx context.Context, i instance, cfg *define.HttpPullPlugin, last, end time.Time) (define.Payload, error) {
	p := poller.HttpPoller{DataSource: &define.DataSource{DataID: i.DataID}, Plugin: cfg}
	if err := p.Init(); err != nil {
		return define.Payload{}, err
	}
	layout, ok := define.GetTimeLayout(cfg.TimeFormat)
	if !ok {
		layout = "epoch_second"
	}
	begin := end.Add(-time.Duration(cfg.Interval) * time.Second)
	overlap := time.Duration(cfg.Overlap) * time.Second
	if !last.IsZero() && last.Before(begin) {
		begin = last.Add(-overlap)
		if floor := end.Add(-poller.MaxIntervalMinutes * time.Minute); begin.Before(floor) {
			// If only the overlap was clipped, report that part separately from a cursor gap.
			skippedFrom := last
			if !last.Before(floor) {
				skippedFrom = begin
			}
			logger.Warnf("alert source %s DataID %d pull window truncated: last=%s skipped=[%s, %s)", i.PluginID, i.DataID, last.UTC(), skippedFrom.UTC(), floor.UTC())
			begin = floor
		}
	} else {
		begin = begin.Add(-overlap)
	}
	payload, err := p.PullRange(ctx, poller.Context{"begin_time": define.FormatTimeByLayout(layout, begin), "end_time": define.FormatTimeByLayout(layout, end)})
	payload.DataID = i.DataID
	payload.PluginID = i.PluginID
	return payload, err
}

func (out *clusterWriter) publish(ctx context.Context, db *gorm.DB, payload *define.Payload) error {
	events, err := payload.CleanEachEvent()
	if err != nil || len(events) == 0 {
		return err
	}
	var ds resulttable.DataSource
	if err := db.Where("bk_data_id = ? AND is_enable = ?", payload.DataID, true).First(&ds).Error; err != nil {
		return err
	}
	var topic storage.KafkaTopicInfo
	if err := storage.NewKafkaTopicInfoQuerySet(db).BkDataIdEq(ds.BkDataId).One(&topic); err != nil {
		return err
	}
	var cluster storage.ClusterInfo
	tenantDB := db.Where("bk_tenant_id = ?", ds.BkTenantId)
	if ds.BkTenantId == "" || ds.BkTenantId == "system" {
		tenantDB = db.Where("(bk_tenant_id IS NULL OR bk_tenant_id IN (?))", []string{"", "system"})
	}
	if err := storage.NewClusterInfoQuerySet(tenantDB).ClusterIDEq(ds.MqClusterId).One(&cluster); err != nil {
		return err
	}
	meta, err := service.NewClusterInfoSvc(&cluster).ConsulConfig() // Converts the SQL row to connection settings.
	if err != nil {
		return err
	}
	producer, err := out.producer(kafkaEndpoint{
		tenant: ds.BkTenantId, clusterID: cluster.ClusterID,
		address: net.JoinHostPort(cluster.DomainName, strconv.Itoa(int(cluster.Port))), auth: meta.AuthInfo,
		tls: cluster.IsSslVerify, insecure: cluster.SslInsecureSkipVerify,
		ca: cluster.SslCertificateAuthorities, cert: cluster.SslCertificate, key: cluster.SslCertificateKey,
	}, meta)
	if err != nil {
		return err
	}
	messages := make([]*sarama.ProducerMessage, 0, len(events))
	for _, event := range events {
		messages = append(messages, &sarama.ProducerMessage{Topic: topic.Topic, Value: sarama.ByteEncoder(event)})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return producer.SendMessages(messages)
}
