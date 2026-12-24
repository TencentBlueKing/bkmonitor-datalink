// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ftaclean

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
)

func TestTransferCompatibility(t *testing.T) {
	spec, msgs := fixtureSpec(t, 64)
	spec.ResultTableList = spec.ResultTableList[:1]
	// Only the first event matches. Other events have no matching alert name.
	spec.Option["clean_configs"] = []any{map[string]any{"rules": []map[string]any{{"key": "name", "method": "eq", "value": []string{"alert-0"}}}, "normalization_config": spec.Option["normalization_config"]}}
	delete(spec.Option, "normalization_config")
	p, err := compile(&spec, make(slots, 4))
	require.NoError(t, err)
	result, err := p.clean(context.Background(), msgs)
	require.NoError(t, err)
	require.Len(t, result[7], 1)
	var actual map[string]any
	v, _ := result[7][0].Value.Encode()
	require.NoError(t, json.Unmarshal(v, &actual))
	require.Positive(t, actual["bk_clean_time"])
	delete(actual, "bk_clean_time")
	require.Equal(t, map[string]any{"bk_ingest_time": 1700000001.0, "time": 1700000000.0, "severity": 2.0, "event_id": "fallback", "plugin_id": "test", "alert_name": "alert-0", "dedupe_keys": []any{"tags.host"}, "tags": []any{map[string]any{"key": "host", "value": "demo"}, map[string]any{"key": "source", "value": "fixture"}}}, actual)
}

func TestIndependentFieldExpressions(t *testing.T) {
	for _, tt := range []struct {
		expr string
		want any
	}{
		{"get_field({a: 'value'}, 'a')", "value"},
		{"to_json(payload).name", "test"},
		{"regex_extract('host-42', 'host-([0-9]+)')[1]", "42"},
		{"zip(keys, values)", map[string]any{"host": "test"}},
		{"split('a:b', ':')", []string{"a", "b"}},
	} {
		t.Run(tt.expr, func(t *testing.T) {
			expr, err := compileExpression(tt.expr)
			require.NoError(t, err)
			value, err := expr.Search(map[string]any{"payload": `{"name":"test"}`, "keys": []any{"host"}, "values": []any{"test"}})
			require.NoError(t, err)
			require.Equal(t, tt.want, value)
		})
	}
}

func TestIndependentFieldConversion(t *testing.T) {
	for _, tt := range []struct {
		field       string
		opts        map[string]any
		input, want any
	}{
		{"timestamp", map[string]any{"time_format": "datetime", "time_zone": 8}, "2023-11-15 06:13:20", int64(1700000000)},
		{"timestamp", map[string]any{"time_format": "epoch_millisecond", "timestamp_unit": "ms"}, "1700000000123", int64(1700000000123)},
		{"nested", nil, `[{"a":1}]`, []any{map[string]any{"a": 1.0}}},
		{"object", nil, `{"a":"b"}`, map[string]any{"a": "b"}},
		{"bool", nil, "true", true}, {"uint", nil, "123", uint64(123)}, {"float", nil, "1.25", 1.25},
	} {
		t.Run(tt.field, func(t *testing.T) {
			fn := fieldConverter(&config.FTAField{Type: tt.field, Option: tt.opts})
			actual, err := fn(tt.input)
			require.NoError(t, err)
			require.Equal(t, tt.want, actual)
		})
	}
}
