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
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	xml "github.com/clbanning/mxj/v2"
	"github.com/google/uuid"
	"github.com/jmespath/go-jmespath"
	"gopkg.in/yaml.v3"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

func formatTime(format string, t time.Time) string {
	switch format {
	case "rfc822":
		return t.Format(time.RFC822)
	case "rfc3339":
		return t.Format(time.RFC3339)
	case "rfc3339_nano":
		return t.Format(time.RFC3339Nano)
	case "date":
		return t.Format("2006-01-02")
	case "datetime":
		return t.Format("2006-01-02 15:04:05")
	case "epoch_minute":
		return strconv.FormatInt(t.UnixNano()/int64(time.Minute), 10)
	case "epoch_millis", "epoch_millisecond":
		return strconv.FormatInt(t.UnixMilli(), 10)
	case "epoch_micros", "epoch_microsecond":
		return strconv.FormatInt(t.UnixMicro(), 10)
	case "epoch_nanos", "epoch_nanosecond":
		return strconv.FormatInt(t.UnixNano(), 10)
	default:
		return strconv.FormatInt(t.Unix(), 10)
	}
}

type eventBatch struct {
	DataID   int
	PluginID string
	events   []map[string]any
}

func (b *eventBatch) CleanEachEvent() ([][]byte, error) {
	records := make([][]byte, 0, len(b.events))
	now := time.Now().Unix()
	for _, event := range b.events {
		record, err := json.Marshal(map[string]any{"bk_data_id": b.DataID, "bk_plugin_id": b.PluginID, "bk_ingest_time": now, "data": []map[string]any{event}})
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}

func (cfg *pullConfig) fetch(ctx context.Context, i instance, vars requestVars) (eventBatch, error) {
	batch := eventBatch{DataID: i.DataID, PluginID: i.PluginID}
	client := http.Client{Transport: http.DefaultTransport, Timeout: time.Duration(cfg.Timeout) * time.Second}
	var eventsPath, totalPath *jmespath.JMESPath
	var err error
	if cfg.EventsPath != "" {
		eventsPath, err = jmespath.Compile(cfg.EventsPath)
		if err != nil {
			return batch, err
		}
	}
	page := cfg.Pagination.Option
	if page.TotalPath != "" {
		totalPath, err = jmespath.Compile(page.TotalPath)
		if err != nil {
			return batch, err
		}
	}
	for n := 0; ; n++ {
		switch cfg.Pagination.Type {
		case "page_number":
			vars["page"] = strconv.Itoa(n + 1)
			vars["page_size"] = strconv.Itoa(page.PageSize)
		case "limit_offset":
			vars["offset"] = strconv.Itoa(n * page.PageSize)
			vars["limit"] = strconv.Itoa(page.PageSize)
		}
		req, err := cfg.request(ctx, vars)
		if err != nil {
			return batch, err
		}
		data, err := readPage(&client, req, cfg.SourceFormat)
		if err != nil {
			return batch, err
		}
		value := data
		if eventsPath != nil {
			value, err = eventsPath.Search(data)
			if err != nil {
				return batch, err
			}
		}
		if err := batch.appendEvents(value, cfg.MultipleEvents); err != nil {
			return batch, err
		}
		if cfg.Pagination.Type != "page_number" && cfg.Pagination.Type != "limit_offset" {
			break
		}
		limit := page.MaxSize
		if totalPath != nil {
			value, err := totalPath.Search(data)
			if err != nil {
				logger.Warnf("alert source %s DataID %d could not read total_path: %v", i.PluginID, i.DataID, err)
			}
			switch total := value.(type) {
			case float64:
				limit = int(total) // JSON
			case int:
				limit = total // YAML
			default:
				limit = 0
			}
			if page.MaxSize > 0 {
				limit = min(limit, page.MaxSize)
			}
		}
		if (n+1)*page.PageSize >= limit {
			break
		}
	}
	return batch, nil
}

func (b *eventBatch) appendEvents(value any, multiple bool) error {
	items := []any{value}
	if multiple {
		var ok bool
		items, ok = value.([]any)
		if !ok {
			return fmt.Errorf("events_path did not select a list")
		}
	}
	for _, item := range items {
		event, ok := item.(map[string]any)
		if !ok {
			if !multiple {
				return fmt.Errorf("events_path did not select an object")
			}
			logger.Warnf("alert source %s DataID %d skipped non-object event", b.PluginID, b.DataID)
			continue
		}
		event["__bk_event_id__"] = strings.ReplaceAll(uuid.NewString(), "-", "")
		b.events = append(b.events, event)
	}
	return nil
}

func readPage(client *http.Client, req *http.Request, format string) (any, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var value any
	switch strings.ToLower(format) {
	case "txt", "text":
		return map[string]any{"text": string(body)}, nil
	case "xml":
		m, err := xml.NewMapXml(body)
		if err != nil {
			return nil, err
		}
		return m.Old(), nil
	case "yaml", "yml":
		err = yaml.Unmarshal(body, &value)
	default:
		err = json.Unmarshal(body, &value)
	}
	return value, err
}
