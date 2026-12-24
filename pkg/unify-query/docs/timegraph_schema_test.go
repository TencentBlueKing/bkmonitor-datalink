// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package docs

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/relation"
)

func readSwaggerDocument(t *testing.T) map[string]any {
	t.Helper()
	body, err := os.ReadFile("swagger.json")
	require.NoError(t, err)
	var document map[string]any
	require.NoError(t, json.Unmarshal(body, &document))
	return document
}

func schemaObject(t *testing.T, value any) map[string]any {
	t.Helper()
	result, ok := value.(map[string]any)
	require.True(t, ok, "expected schema object, got %T", value)
	return result
}

func resolveSwaggerSchema(t *testing.T, document map[string]any, schema map[string]any) map[string]any {
	t.Helper()
	if ref, ok := schema["$ref"].(string); ok {
		require.True(t, strings.HasPrefix(ref, "#/definitions/"), ref)
		definitions := schemaObject(t, document["definitions"])
		return schemaObject(t, definitions[strings.TrimPrefix(ref, "#/definitions/")])
	}
	return schema
}

func TestTimeGraphSwaggerArtifactsAgree(t *testing.T) {
	want := readSwaggerDocument(t)
	for name, body := range map[string][]byte{
		"registered Go document": []byte(SwaggerInfo.ReadDoc()),
		"YAML": func() []byte {
			body, err := os.ReadFile("swagger.yaml")
			require.NoError(t, err)
			var document map[string]any
			require.NoError(t, yaml.Unmarshal(body, &document))
			encoded, err := json.Marshal(document)
			require.NoError(t, err)
			return encoded
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			var got map[string]any
			require.NoError(t, json.Unmarshal(body, &got))
			// The runtime template exposes these configurable, initially empty fields.
			if got["host"] == "" {
				delete(got, "host")
			}
			if schemes, ok := got["schemes"].([]any); ok && len(schemes) == 0 {
				delete(got, "schemes")
			}
			require.Equal(t, want, got)
		})
	}
}

func TestTimeGraphSwaggerPublicFieldsAndRoutes(t *testing.T) {
	document := readSwaggerDocument(t)
	definitions := schemaObject(t, document["definitions"])
	for _, name := range []string{"cmdb.RelationMultiResourceResponseData", "cmdb.RelationMultiResourceRangeResponseData"} {
		properties := schemaObject(t, schemaObject(t, definitions[name])["properties"])
		for _, field := range []string{"partial", "partial_reason", "truncated", "truncated_reason"} {
			require.NotContains(t, properties, field, "legacy relation quality belongs in telemetry")
		}
	}
	for _, value := range []any{
		cmdb.SharedTopologyQuery{},
		cmdb.RelationMultiResourceResponseData{},
		cmdb.RelationMultiResourceRangeResponseData{},
		cmdb.CompactTopology{},
		cmdb.CompactTopologyNode{},
		cmdb.CompactTopologyEdge{},
		cmdb.CompactTopologyPartial{},
		cmdb.TopologyNodeInfoStatus{},
	} {
		typeOf := reflect.TypeOf(value)
		t.Run(typeOf.Name(), func(t *testing.T) {
			properties := schemaObject(t, schemaObject(t, definitions["cmdb."+typeOf.Name()])["properties"])
			for index := 0; index < typeOf.NumField(); index++ {
				name := strings.Split(typeOf.Field(index).Tag.Get("json"), ",")[0]
				if name != "" && name != "-" {
					require.Contains(t, properties, name, "published field missing from schema")
				}
			}
		})
	}
	paths := schemaObject(t, document["paths"])
	for _, path := range []string{
		"/api/v1/relation/v1beta3/multi_resource", "/api/v1/relation/v1beta3/multi_resource_range",
		"/api/v1/relation/v1beta3/topology", "/api/v1/relation/v1beta3/topology_range",
	} {
		operation := schemaObject(t, schemaObject(t, paths[path])["post"])
		require.NotEmpty(t, operation["operationId"])
		responses := schemaObject(t, operation["responses"])
		response := schemaObject(t, responses["200"])
		require.NotEmpty(t, resolveSwaggerSchema(t, document, schemaObject(t, response["schema"])))
	}
	for name, fields := range map[string][]string{
		"cmdb.CompactTopologyNode": {"id"}, "cmdb.CompactTopologyEdge": {"source", "target"},
	} {
		properties := schemaObject(t, schemaObject(t, definitions[name])["properties"])
		for _, field := range fields {
			require.Equal(t, "string", schemaObject(t, properties[field])["type"], "compact identities must retain uint64 precision")
		}
	}
	queryProperties := schemaObject(t, schemaObject(t, definitions["cmdb.SharedTopologyQuery"])["properties"])
	require.ElementsMatch(t, []any{"snapshots", cmdb.CompactTopologyFormat}, schemaObject(t, queryProperties["response_format"])["enum"])
	// 节点属性状态的取值有界，与模型常量一致。
	statusProperties := schemaObject(t, schemaObject(t, definitions["cmdb.TopologyNodeInfoStatus"])["properties"])
	require.ElementsMatch(t, []any{cmdb.TopologyNodeInfoOK, cmdb.TopologyNodeInfoNoRoute, cmdb.TopologyNodeInfoError, cmdb.TopologyNodeInfoTruncated}, schemaObject(t, statusProperties["status"])["enum"])
	itemProperties := schemaObject(t, schemaObject(t, definitions["service_http_api.SharedTopologyResponseItemDocumentation"])["properties"])
	require.NotEmpty(t, schemaObject(t, itemProperties["node_info_status"])["description"])
}

// checkWireFields follows the published references for the concrete response.
// It checks field coverage and shapes, including a nullable compact error result.
func checkWireFields(t *testing.T, document, schema map[string]any, value any, path string) {
	t.Helper()
	if value == nil {
		require.Equal(t, true, schema["x-nullable"], "unexpected null at %s", path)
		return
	}
	schema = resolveSwaggerSchema(t, document, schema)
	if alternatives, ok := schema["allOf"].([]any); ok {
		for _, alternative := range alternatives {
			checkWireFields(t, document, schemaObject(t, alternative), value, path)
		}
		return
	}
	switch schema["type"] {
	case "object":
		object := schemaObject(t, value)
		properties, _ := schema["properties"].(map[string]any)
		for key, child := range object {
			childSchema, ok := properties[key].(map[string]any)
			if !ok {
				childSchema, ok = schema["additionalProperties"].(map[string]any)
			}
			require.True(t, ok, "wire field absent from schema: %s.%s", path, key)
			checkWireFields(t, document, childSchema, child, path+"."+key)
		}
	case "array":
		array, ok := value.([]any)
		require.True(t, ok, path)
		for index, child := range array {
			checkWireFields(t, document, schemaObject(t, schema["items"]), child, fmt.Sprintf("%s[%d]", path, index))
		}
	case "string":
		require.IsType(t, "", value, path)
	case "integer", "number":
		require.IsType(t, float64(0), value, path)
	case "boolean":
		require.IsType(t, false, value, path)
	default:
		t.Fatalf("unsupported schema at %s: %+v", path, schema)
	}
}

func TestTimeGraphSwaggerDescribesMixedWireResponse(t *testing.T) {
	document := readSwaggerDocument(t)
	// Use production response structs, including their distinct omission rules.
	payload := struct {
		TraceID string `json:"trace_id"`
		Data    []any  `json:"data"`
	}{Data: []any{
		cmdb.SharedTopologyResponseData{Code: 200, PointCount: 1, Snapshots: []cmdb.SharedTopologySnapshot{{
			Timestamp: 1000, Nodes: []cmdb.SharedTopologyNode{{ID: 42, ResourceType: "node", Dimensions: cmdb.Matcher{"id": "root"}}},
			Edges: []cmdb.SharedTopologyEdge{}, Partial: true, PartialReason: "backend_partial",
		}}},
		cmdb.SharedTopologyResponseData{Code: 200, PointCount: 1, NodeInfoStatus: map[string]cmdb.TopologyNodeInfoStatus{
			"host": {Status: cmdb.TopologyNodeInfoError, FailedBatches: 1, FailedNodes: 2}, "module": {Status: cmdb.TopologyNodeInfoOK},
		}, Snapshots: []cmdb.SharedTopologySnapshot{}},
		cmdb.CompactTopologyResponseData{Code: 200, PointCount: 1, ResponseFormat: cmdb.CompactTopologyFormat, NodeInfoStatus: map[string]cmdb.TopologyNodeInfoStatus{
			"host": {Status: cmdb.TopologyNodeInfoTruncated, FailedBatches: 1, FailedNodes: 1},
		}, Compact: &cmdb.CompactTopology{Version: 1, Timestamps: []int64{1000}, Nodes: []cmdb.CompactTopologyNode{}, Edges: []cmdb.CompactTopologyEdge{}, Partial: []cmdb.CompactTopologyPartial{}}},
		cmdb.CompactTopologyResponseData{Code: 200, PointCount: 1, ResponseFormat: cmdb.CompactTopologyFormat, Compact: &cmdb.CompactTopology{
			Version: 1, Timestamps: []int64{1000}, Nodes: []cmdb.CompactTopologyNode{{ID: "18446744073709551615", ResourceType: "node", Dimensions: cmdb.Matcher{"id": "root"}, Mask: []string{"0000000000000001"}}},
			Edges: []cmdb.CompactTopologyEdge{}, Partial: []cmdb.CompactTopologyPartial{}, NodeOccurrences: 1,
		}},
		cmdb.CompactTopologyResponseData{Code: 400, ResponseFormat: cmdb.CompactTopologyFormat, Message: "invalid request"},
		cmdb.SharedTopologyResponseData{Code: 400, Message: "invalid request", Snapshots: []cmdb.SharedTopologySnapshot{}},
	}}
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(body, &wire))
	paths := schemaObject(t, document["paths"])
	for _, route := range []string{"/api/v1/relation/v1beta3/topology", "/api/v1/relation/v1beta3/topology_range"} {
		operation := schemaObject(t, schemaObject(t, paths[route])["post"])
		response := schemaObject(t, schemaObject(t, operation["responses"])["200"])
		checkWireFields(t, document, schemaObject(t, response["schema"]), wire, route)
	}
}

func TestTimeGraphCatalogue(t *testing.T) {
	body, err := os.ReadFile("api/timegraph-schema.json")
	require.NoError(t, err)
	var got struct {
		Resources []*relation.ResourceDefinition `json:"resources"`
		Relations []*relation.RelationDefinition `json:"relations"`
	}
	require.NoError(t, json.Unmarshal(body, &got))
	require.Equal(t, relation.DefaultResourceDefinitions(), got.Resources, "regenerate the published resource catalogue")
	require.Equal(t, relation.DefaultRelationDefinitions(), got.Relations, "regenerate the published relation catalogue")
	doc, err := os.ReadFile("api/timegraph-schema.md")
	require.NoError(t, err)
	for _, resource := range got.Resources {
		require.Contains(t, string(doc), "| "+resource.Name+" | "+strings.Join(resource.GetPrimaryKeys(), ", ")+" |")
	}
	for _, definition := range got.Relations {
		require.Contains(t, string(doc), "| "+definition.Name+" | "+definition.FromResource+" | "+definition.ToResource+" |")
	}
}

func TestTimeGraphSwaggerUsageContract(t *testing.T) {
	document := readSwaggerDocument(t)
	definitions := schemaObject(t, document["definitions"])
	topology := schemaObject(t, definitions["cmdb.SharedTopologyQuery"])
	require.Contains(t, topology["required"], "sources")
	source := schemaObject(t, definitions["cmdb.TopologySource"])
	require.Contains(t, source["required"], "source_type")
	properties := schemaObject(t, topology["properties"])
	for _, removed := range []string{"source_type", "source_info", "source_expand_info", "dynamic_relation_direction"} {
		require.NotContains(t, properties, removed, "replaced topology field %s is not published", removed)
	}
	for name, value := range properties {
		field := schemaObject(t, value)
		require.NotEmpty(t, field["description"], "public topology field %s needs usage semantics", name)
	}
	for name, expected := range map[string]any{"step": "1m", "max_hops": float64(2), "look_back_delta": "24h", "direction": "both", "response_format": "snapshots"} {
		require.Equal(t, expected, schemaObject(t, properties[name])["default"])
	}
	paths := schemaObject(t, document["paths"])
	count := 0
	for path, value := range paths {
		if !strings.HasPrefix(path, "/api/v1/relation/") {
			continue
		}
		count++
		post := schemaObject(t, schemaObject(t, value)["post"])
		require.Contains(t, post["description"], "each data item code")
		require.Contains(t, schemaObject(t, post["responses"]), "401")
		headers := make(map[string]map[string]any)
		for _, value := range post["parameters"].([]any) {
			parameter := schemaObject(t, value)
			if parameter["in"] == "header" {
				headers[parameter["name"].(string)] = parameter
			}
		}
		require.Contains(t, headers["X-Bkapi-Jwt"]["description"], "jwt.enabled")
		require.NotContains(t, headers["X-Bk-Scope-Space-Uid"], "default", "space must not silently default to another scope")
	}
	require.Equal(t, 6, count)
}
