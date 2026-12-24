// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package alertsource

import (
	"encoding/json"
	"strings"
	"time"

	xml "github.com/clbanning/mxj/v2"
	"gopkg.in/yaml.v3"
)

// Decode parses a push body or a page from an HTTP pull source.
func Decode(body []byte, format string) (any, error) {
	var value any
	var err error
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

// Encode keeps each event in its own Ingester-compatible Kafka record.
func Encode(dataID int, pluginID string, events []map[string]any) ([][]byte, error) {
	records := make([][]byte, 0, len(events))
	now := time.Now().Unix()
	for _, event := range events {
		record, err := json.Marshal(map[string]any{"bk_data_id": dataID, "bk_plugin_id": pluginID, "bk_ingest_time": now, "data": []map[string]any{event}})
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	return records, nil
}
