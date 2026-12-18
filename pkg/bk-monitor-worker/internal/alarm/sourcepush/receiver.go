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
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/Shopify/sarama"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmespath/go-jmespath"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/alarm/alertsource"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// Receiver serves the original Ingester push protocol on the Web process.
type Receiver struct {
	mu     sync.RWMutex
	routes map[string]map[string]*source // receiver ID -> data source token
}

type source struct {
	PluginID  string `gorm:"column:plugin_id"`
	BizID     int    `gorm:"column:bk_biz_id"`
	DataID    int    `gorm:"column:data_id"`
	Tenant    string `gorm:"column:bk_tenant_id"`
	Token     string
	Topic     string
	ClusterID uint `gorm:"column:mq_cluster_id"`

	cluster  storage.ClusterInfo
	format   string
	multiple bool
	path     *jmespath.JMESPath
	output   *publisher
}

func (s *source) id() string {
	if s.BizID == 0 {
		return s.PluginID
	}
	return fmt.Sprintf("%s_%d", s.PluginID, s.DataID)
}

func (s *source) parse(body []byte) ([]map[string]any, error) {
	value, err := alertsource.Decode(body, s.format)
	if err != nil {
		return nil, err
	}
	if s.path != nil {
		value, err = s.path.Search(value)
		if err != nil {
			return nil, err
		}
	}
	items := []any{value}
	if s.multiple {
		var ok bool
		items, ok = value.([]any)
		if !ok {
			return nil, fmt.Errorf("events_path did not select a list")
		}
	}
	var events []map[string]any
	for _, item := range items {
		event, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("expected an event object")
		}
		event["__bk_event_id__"] = strings.ReplaceAll(uuid.NewString(), "-", "")
		events = append(events, event)
	}
	return events, nil
}

func (s *source) publish(ctx context.Context, events []map[string]any, ignore bool) error {
	records, err := alertsource.Encode(s.DataID, s.PluginID, events)
	if err != nil || len(records) == 0 {
		return err
	}
	messages := make([]*sarama.ProducerMessage, 0, len(records))
	for _, record := range records {
		messages = append(messages, &sarama.ProducerMessage{Topic: s.Topic, Value: sarama.ByteEncoder(record)})
	}
	return s.output.publish(ctx, messages, ignore)
}

// Receive accepts POST /event/:receiverID with or without the trailing slash.
func (r *Receiver) Receive(c *gin.Context) {
	rid := c.GetHeader("X-Request-ID")
	if rid == "" {
		rid = uuid.NewString()
	}
	c.Header("X-Request-ID", rid)
	reply := func(status int, message string, data any) {
		c.JSON(status, gin.H{"result": status == http.StatusOK, "data": data, "message": message, "request_id": rid})
	}
	id := c.Param("receiverID")
	r.mu.RLock()
	routes := r.routes
	r.mu.RUnlock()
	if routes == nil {
		reply(http.StatusServiceUnavailable, "receivers not ready", nil)
		return
	}
	candidates := routes[id]
	if len(candidates) == 0 {
		reply(http.StatusNotFound, fmt.Sprintf("plugin(%s) does not exist", id), nil)
		return
	}
	s := candidates[c.GetHeader("X-Bk-Fta-Token")]
	if s == nil {
		reply(http.StatusUnauthorized, "invalid token, please provide `X-Bk-Fta-Token` header correctly", nil)
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		reply(http.StatusBadRequest, "could not read request body", nil)
		return
	}
	events, err := s.parse(body)
	if err != nil {
		reply(http.StatusBadRequest, "invalid event data: "+err.Error(), nil)
		return
	}
	if c.Query("debug") != "" {
		reply(http.StatusOK, "", events)
		return
	}
	if err := s.publish(c.Request.Context(), events, c.Query("ignore_result") != ""); err != nil {
		logger.Errorf("publish HTTP events for DataID %d request %s: %v", s.DataID, rid, err)
		reply(http.StatusInternalServerError, "could not publish events", nil)
		return
	}
	reply(http.StatusOK, "", nil)
}
