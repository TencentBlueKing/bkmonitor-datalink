package influxdb

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestResultTableDetailTraceSourcesRoundTrip(t *testing.T) {
	tests := []struct {
		name               string
		rawJSON            string
		wantIsShared       bool
		wantHasTraceSource bool
		wantTraceSources   []TraceSource
		checkJSONRoundTrip bool
	}{
		{
			name:               "missing trace_sources",
			rawJSON:            `{"storage_id":10,"table_id":"2_bkapm.trace"}`,
			wantIsShared:       false,
			wantHasTraceSource: false,
			wantTraceSources:   nil,
		},
		{
			name:               "null trace_sources",
			rawJSON:            `{"storage_id":10,"table_id":"2_bkapm.trace","trace_sources":null}`,
			wantIsShared:       false,
			wantHasTraceSource: false,
			wantTraceSources:   nil,
		},
		{
			name:               "empty trace_sources with is_shared true",
			rawJSON:            `{"storage_id":10,"table_id":"2_bkapm.trace","is_shared":true,"trace_sources":[]}`,
			wantIsShared:       true,
			wantHasTraceSource: true,
			wantTraceSources:   []TraceSource{},
		},
		{
			name: "non-empty trace_sources preserves history_link_info order",
			rawJSON: `{
				"storage_id": 10,
				"table_id": "2_bkapm.trace",
				"is_shared": true,
				"trace_sources": [
					{
						"bk_tenant_id": "system",
						"bk_biz_id": 2,
						"app_name": "demo_app",
						"is_active": true,
						"retention": 7,
						"updated_at": 1710000100,
						"history_link_info": [
							{
								"table_id": "2_bkapm.trace_old_1",
								"route_tenant": "tenant_a",
								"is_shared": true,
								"switched_at": 1700000000,
								"retention": 3
							},
							{
								"table_id": "2_bkapm.trace_old_2",
								"route_tenant": "tenant_b",
								"is_shared": false,
								"switched_at": 1705000000,
								"retention": 14
							}
						]
					},
					{
						"bk_tenant_id": "tenant_c",
						"bk_biz_id": 3,
						"app_name": "other_app",
						"is_active": false,
						"retention": 30,
						"updated_at": 1710000200,
						"history_link_info": [
							{
								"table_id": "3_bkapm.trace_old",
								"route_tenant": "tenant_c",
								"is_shared": false,
								"switched_at": 1708000000,
								"retention": 15
							}
						]
					}
				]
			}`,
			wantIsShared:       true,
			wantHasTraceSource: true,
			wantTraceSources: []TraceSource{
				{
					BkTenantID: "system",
					BkBizID:    2,
					AppName:    "demo_app",
					IsActive:   true,
					Retention:  7,
					UpdatedAt:  1710000100,
					HistoryLinkInfo: []TraceHistoryLink{
						{
							TableID:     "2_bkapm.trace_old_1",
							RouteTenant: "tenant_a",
							IsShared:    true,
							SwitchedAt:  1700000000,
							Retention:   3,
						},
						{
							TableID:     "2_bkapm.trace_old_2",
							RouteTenant: "tenant_b",
							IsShared:    false,
							SwitchedAt:  1705000000,
							Retention:   14,
						},
					},
				},
				{
					BkTenantID: "tenant_c",
					BkBizID:    3,
					AppName:    "other_app",
					IsActive:   false,
					Retention:  30,
					UpdatedAt:  1710000200,
					HistoryLinkInfo: []TraceHistoryLink{
						{
							TableID:     "3_bkapm.trace_old",
							RouteTenant: "tenant_c",
							IsShared:    false,
							SwitchedAt:  1708000000,
							Retention:   15,
						},
					},
				},
			},
			checkJSONRoundTrip: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var detail ResultTableDetail
			if err := json.Unmarshal([]byte(tc.rawJSON), &detail); err != nil {
				t.Fatalf("json.Unmarshal failed: %v", err)
			}
			if detail.IsShared != tc.wantIsShared {
				t.Fatalf("json decode IsShared = %v, want %v", detail.IsShared, tc.wantIsShared)
			}
			if detail.HasTraceSources != tc.wantHasTraceSource {
				t.Fatalf("json decode HasTraceSources = %v, want %v", detail.HasTraceSources, tc.wantHasTraceSource)
			}
			if len(detail.TraceSources) != len(tc.wantTraceSources) {
				t.Fatalf("json decode len(TraceSources) = %d, want %d", len(detail.TraceSources), len(tc.wantTraceSources))
			}
			if len(tc.wantTraceSources) > 0 && !reflect.DeepEqual(detail.TraceSources, tc.wantTraceSources) {
				t.Fatalf("json decode TraceSources = %+v, want %+v", detail.TraceSources, tc.wantTraceSources)
			}

			msgBytes, err := detail.Marshal(nil)
			if err != nil {
				t.Fatalf("msgp Marshal failed: %v", err)
			}
			var decoded ResultTableDetail
			if _, err := decoded.Unmarshal(msgBytes); err != nil {
				t.Fatalf("msgp Unmarshal failed: %v", err)
			}
			if decoded.IsShared != tc.wantIsShared {
				t.Fatalf("msgp round-trip IsShared = %v, want %v", decoded.IsShared, tc.wantIsShared)
			}
			if decoded.HasTraceSources != tc.wantHasTraceSource {
				t.Fatalf("msgp round-trip HasTraceSources = %v, want %v", decoded.HasTraceSources, tc.wantHasTraceSource)
			}
			if len(decoded.TraceSources) != len(tc.wantTraceSources) {
				t.Fatalf("msgp round-trip len(TraceSources) = %d, want %d", len(decoded.TraceSources), len(tc.wantTraceSources))
			}
			if len(tc.wantTraceSources) > 0 && !reflect.DeepEqual(decoded.TraceSources, tc.wantTraceSources) {
				t.Fatalf("msgp round-trip TraceSources = %+v, want %+v", decoded.TraceSources, tc.wantTraceSources)
			}

			if tc.checkJSONRoundTrip {
				encodedJSON, err := json.Marshal(decoded)
				if err != nil {
					t.Fatalf("json.Marshal failed: %v", err)
				}
				if strings.Contains(string(encodedJSON), "HasTraceSources") {
					t.Fatalf("json.Marshal unexpectedly serialized HasTraceSources: %s", string(encodedJSON))
				}
				var jsonRoundTrip ResultTableDetail
				if err := json.Unmarshal(encodedJSON, &jsonRoundTrip); err != nil {
					t.Fatalf("json round-trip Unmarshal failed: %v", err)
				}
				if jsonRoundTrip.IsShared != tc.wantIsShared {
					t.Fatalf("json round-trip IsShared = %v, want %v", jsonRoundTrip.IsShared, tc.wantIsShared)
				}
				if jsonRoundTrip.HasTraceSources != tc.wantHasTraceSource {
					t.Fatalf("json round-trip HasTraceSources = %v, want %v", jsonRoundTrip.HasTraceSources, tc.wantHasTraceSource)
				}
				if !reflect.DeepEqual(jsonRoundTrip.TraceSources, tc.wantTraceSources) {
					t.Fatalf("json round-trip TraceSources = %+v, want %+v", jsonRoundTrip.TraceSources, tc.wantTraceSources)
				}
			}
		})
	}
}
