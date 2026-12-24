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
	"fmt"
	"time"

	"github.com/cstockton/go-conv"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	json "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
)

func autoTimestamp(v any) (any, error) {
	t, err := conv.DefaultConv.Time(v)
	if err == nil {
		return t.Unix(), nil
	}
	return conv.DefaultConv.Int64(v)
}

var timeLayouts = map[string]string{
	"default": "epoch_second", "timestamp": "epoch_second", "epoch_second": "epoch_second", "epoch_minute": "epoch_minute",
	"epoch_millisecond": "epoch_millis", "epoch_millis": "epoch_millis", "epoch_microsecond": "epoch_micros", "epoch_micros": "epoch_micros", "epoch_nanosecond": "epoch_nanos", "epoch_nanos": "epoch_nanos",
	"rfc822": time.RFC822, "rfc3339": time.RFC3339, "rfc3339_nano": time.RFC3339Nano, "date": "2006-01-02", "datetime": "2006-01-02 15:04:05", "ISO8601": "2006-01-02T15:04:05.000-0700", "strict_date_optional_time_nanos": "2006-01-02T15:04:05.000000Z", "YYYY-MM-DDTHH:mm:ss.SSSSSSZ": "2006-01-02T15:04:05.000000Z",
}

var epochUnits = map[string]time.Duration{"epoch_minute": time.Minute, "epoch_second": time.Second, "epoch_millis": time.Millisecond, "epoch_micros": time.Microsecond, "epoch_nanos": time.Nanosecond}

func timestampConverter(field *config.FTAField) func(any) (any, error) {
	format, ok := field.Option["time_format"].(string)
	if !ok {
		return autoTimestamp
	}
	layout := timeLayouts[format]
	if layout == "" {
		layout, _ = field.Option["time_layout"].(string)
	}
	zone := time.FixedZone("UTC", conv.Int(field.Option["time_zone"])*3600)
	return func(v any) (any, error) {
		if layout == "" {
			return nil, fmt.Errorf("unknown time format %q", format)
		}
		var t time.Time
		switch val := v.(type) {
		case string:
			if unit, ok := epochUnits[layout]; ok {
				t = time.Unix(0, conv.Int64(val)*int64(unit))
			} else {
				var err error
				t, err = time.ParseInLocation(layout, val, zone)
				if err != nil {
					return nil, err
				}
			}
		case float64, int, int64:
			n := conv.Int64(val)
			switch {
			case n < 1e9:
				t = time.Unix(n*60, 0)
			case n < 1e12:
				t = time.Unix(n, 0)
			case n < 1e15:
				t = time.UnixMilli(n)
			case n < 1e18:
				t = time.UnixMicro(n)
			default:
				t = time.Unix(0, n)
			}
		default:
			return autoTimestamp(v)
		}
		switch field.Option["timestamp_unit"] {
		case "ms":
			return t.UnixMilli(), nil
		case "µs":
			return t.UnixMicro(), nil
		case "ns":
			return t.UnixNano(), nil
		default:
			return t.Unix(), nil
		}
	}
}

func fieldConverter(field *config.FTAField) func(any) (any, error) {
	if field.Type == "timestamp" {
		return timestampConverter(field)
	}
	if field.Type == "string" && conv.Bool(field.Option["dbm_enabled"]) {
		url, _ := field.Option["dbm_url"].(string)
		target, _ := field.Option["dbm_field"].(string)
		if url != "" && target != "" {
			return dbmConverter(field.FieldName, target, url, conv.Int(field.Option["dbm_retry"]))
		}
	}
	return func(v any) (any, error) {
		switch field.Type {
		case "object":
			if obj, ok := v.(map[string]any); ok {
				return obj, nil
			}
			obj := map[string]any{}
			if s, ok := v.(string); ok && s != "" {
				err := json.Unmarshal([]byte(s), &obj)
				return obj, err
			}
			return obj, nil
		case "nested":
			switch val := v.(type) {
			case map[string]any, []any:
				return val, nil
			case string:
				if val != "" {
					var obj any
					err := json.Unmarshal([]byte(val), &obj)
					return obj, err
				}
			}
			return []any{}, nil
		}
		if v == nil {
			return nil, nil
		}
		switch field.Type {
		case "int":
			return conv.DefaultConv.Int64(v)
		case "uint":
			return conv.DefaultConv.Uint64(v)
		case "float":
			return conv.DefaultConv.Float64(v)
		case "bool":
			return conv.DefaultConv.Bool(v)
		case "string":
			return conv.DefaultConv.String(v)
		default:
			return v, nil
		}
	}
}
