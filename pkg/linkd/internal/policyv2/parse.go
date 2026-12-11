// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

const maxDecodeDepth = 64

// ParsePolicy 自动识别 JSON 或 YAML 文本并严格解析为 Policy AST，拒绝未知字段与重复键。
func ParsePolicy(raw []byte) (Policy, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Policy{}, fmt.Errorf("%w: empty policy payload", ErrInvalid)
	}
	if trimmed[0] == '{' {
		return ParsePolicyJSON(trimmed)
	}
	return ParsePolicyYAML(trimmed)
}

// ParsePolicyJSON 严格解析 JSON 格式的 Policy AST，拒绝未知字段、重复键与多余尾部数据。
func ParsePolicyJSON(raw []byte) (Policy, error) {
	var p Policy
	if err := decodeStrictJSONBytes(raw, &p); err != nil {
		return Policy{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return p, nil
}

// ParsePolicyYAML 严格解析 YAML 格式的 Policy AST，拒绝重复键、非字符串键与未知字段。
func ParsePolicyYAML(raw []byte) (Policy, error) {
	jsonBytes, err := yamlToStrictJSON(raw)
	if err != nil {
		return Policy{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return ParsePolicyJSON(jsonBytes)
}

// UnmarshalJSON 根据顶层 kind 严格解码 Policy 与每条规则的强分型 then 分支。
func (p *Policy) UnmarshalJSON(data []byte) error {
	rawMap, err := decodeStrictObjectMap(data)
	if err != nil {
		return err
	}

	type rawRule struct {
		ID      string          `json:"id"`
		Name    string          `json:"name,omitempty"`
		Stage   EnrichStage     `json:"stage,omitempty"`
		Enabled *bool           `json:"enabled,omitempty"`
		When    WhenSpec        `json:"when"`
		Then    json.RawMessage `json:"then"`
	}
	type rawPolicySpec struct {
		Timezone  string    `json:"timezone,omitempty"`
		TimeBasis string    `json:"timeBasis,omitempty"`
		Priority  *int      `json:"priority,omitempty"`
		Rules     []rawRule `json:"rules"`
	}

	var parsed Policy
	var specRaw json.RawMessage
	for k, v := range rawMap {
		switch k {
		case "apiVersion":
			if err := decodeStrictJSONBytes(v, &parsed.APIVersion); err != nil {
				return fmt.Errorf("apiVersion: %w", err)
			}
		case "kind":
			if err := decodeStrictJSONBytes(v, &parsed.Kind); err != nil {
				return fmt.Errorf("kind: %w", err)
			}
		case "metadata":
			if err := decodeStrictJSONBytes(v, &parsed.Metadata); err != nil {
				return fmt.Errorf("metadata: %w", err)
			}
		case "scope":
			if err := decodeStrictJSONBytes(v, &parsed.Scope); err != nil {
				return fmt.Errorf("scope: %w", err)
			}
		case "spec":
			specRaw = v
		default:
			return fmt.Errorf("unknown policy field %q", k)
		}
	}

	if len(specRaw) > 0 && string(bytes.TrimSpace(specRaw)) != "null" {
		var rs rawPolicySpec
		if err := decodeStrictJSONBytes(specRaw, &rs); err != nil {
			return fmt.Errorf("spec: %w", err)
		}
		parsed.Spec.Timezone = rs.Timezone
		parsed.Spec.TimeBasis = rs.TimeBasis
		parsed.Spec.Priority = rs.Priority
		parsed.Spec.Rules = make([]Rule, 0, len(rs.Rules))
		for i, rr := range rs.Rules {
			rule := Rule{
				ID:      rr.ID,
				Name:    rr.Name,
				Stage:   rr.Stage,
				Enabled: rr.Enabled,
				When:    rr.When,
			}
			then, err := decodeRuleThenByKind(parsed.Kind, rr.Then)
			if err != nil {
				return fmt.Errorf("spec.rules[%d].then: %w", i, err)
			}
			rule.Then = then
			parsed.Spec.Rules = append(parsed.Spec.Rules, rule)
		}
	}

	*p = parsed
	return nil
}

func decodeRuleThenByKind(kind Kind, raw json.RawMessage) (RuleThen, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return RuleThen{}, nil
	}
	switch kind {
	case KindEnrich:
		var t EnrichThen
		if err := decodeStrictJSONBytes(trimmed, &t); err != nil {
			return RuleThen{}, err
		}
		return RuleThen{Enrich: &t}, nil
	case KindSuppression:
		var t SuppressionThen
		if err := decodeStrictJSONBytes(trimmed, &t); err != nil {
			return RuleThen{}, err
		}
		return RuleThen{Suppression: &t}, nil
	case KindShield:
		var t ShieldThen
		if err := decodeStrictJSONBytes(trimmed, &t); err != nil {
			return RuleThen{}, err
		}
		return RuleThen{Shield: &t}, nil
	case KindConvergence:
		var t ConvergenceThen
		if err := decodeStrictJSONBytes(trimmed, &t); err != nil {
			return RuleThen{}, err
		}
		return RuleThen{Convergence: &t}, nil
	case KindHandle:
		var t HandleThen
		if err := decodeStrictJSONBytes(trimmed, &t); err != nil {
			return RuleThen{}, err
		}
		return RuleThen{Handle: &t}, nil
	default:
		// 未知 kind 保留原始字节，交由 Compile 返回带路径的 ValidationError。
		return RuleThen{raw: append(json.RawMessage(nil), trimmed...)}, nil
	}
}

// decodeStrictJSONBytes 拒绝重复键、未知字段与多余尾部数据。
func decodeStrictJSONBytes(raw []byte, dst any) error {
	if err := checkNoDuplicateJSONKeys(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected trailing JSON content")
	}
	return nil
}

func decodeStrictObjectMap(raw []byte) (map[string]json.RawMessage, error) {
	if err := checkNoDuplicateJSONKeys(raw); err != nil {
		return nil, err
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, fmt.Errorf("expected JSON object")
	}
	return out, nil
}

func decodeJSONValue(raw []byte, dst *any) error {
	if err := checkNoDuplicateJSONKeys(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return err
	}
	*dst = normalizeDecodedNumber(val)
	return nil
}

func decodeJSONValuesSlice(raw []byte, dst *[]any) error {
	if err := checkNoDuplicateJSONKeys(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var vals []any
	if err := dec.Decode(&vals); err != nil {
		return err
	}
	for i := range vals {
		vals[i] = normalizeDecodedNumber(vals[i])
	}
	*dst = vals
	return nil
}

func normalizeDecodedNumber(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := x.String()
		if !strings.ContainsAny(s, ".eE") {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f
		}
		return s
	case []any:
		for i := range x {
			x[i] = normalizeDecodedNumber(x[i])
		}
		return x
	case map[string]any:
		for k, mv := range x {
			x[k] = normalizeDecodedNumber(mv)
		}
		return x
	default:
		return v
	}
}

// checkNoDuplicateJSONKeys 递归检查 JSON 文档中是否存在重复键与过深嵌套。
func checkNoDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := scanJSONToken(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected trailing JSON token")
	}
	return nil
}

func scanJSONToken(dec *json.Decoder, depth int) error {
	if depth > maxDecodeDepth {
		return fmt.Errorf("JSON nesting depth exceeds %d", maxDecodeDepth)
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("expected object key string")
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			seen[key] = struct{}{}
			if err := scanJSONToken(dec, depth+1); err != nil {
				return err
			}
		}
		_, err := dec.Token() // consume '}'
		return err
	case '[':
		for dec.More() {
			if err := scanJSONToken(dec, depth+1); err != nil {
				return err
			}
		}
		_, err := dec.Token() // consume ']'
		return err
	default:
		return fmt.Errorf("unexpected delimiter %q", delim)
	}
}

// yamlToStrictJSON 将单文档 YAML 转为严格 JSON，拒绝多文档、重复键与非字符串映射键。
func yamlToStrictJSON(raw []byte) ([]byte, error) {
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	var second yaml.Node
	if err := dec.Decode(&second); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("multiple YAML documents are not allowed")
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return nil, fmt.Errorf("empty YAML document")
	}
	val, err := yamlNodeToValue(doc.Content[0], 0)
	if err != nil {
		return nil, err
	}
	return json.Marshal(val)
}

func yamlNodeToValue(node *yaml.Node, depth int) (any, error) {
	if depth > maxDecodeDepth {
		return nil, fmt.Errorf("YAML nesting depth exceeds %d", maxDecodeDepth)
	}
	if node == nil {
		return nil, nil
	}
	if node.Kind == yaml.AliasNode {
		return yamlNodeToValue(node.Alias, depth+1)
	}
	switch node.Kind {
	case yaml.MappingNode:
		if len(node.Content)%2 != 0 {
			return nil, fmt.Errorf("invalid YAML mapping")
		}
		m := make(map[string]any, len(node.Content)/2)
		for i := 0; i < len(node.Content); i += 2 {
			kNode := node.Content[i]
			vNode := node.Content[i+1]
			if kNode.Kind != yaml.ScalarNode || kNode.Tag != "!!str" {
				return nil, fmt.Errorf("YAML mapping key must be string, got tag %q", kNode.Tag)
			}
			key := kNode.Value
			if _, exists := m[key]; exists {
				return nil, fmt.Errorf("duplicate YAML key %q", key)
			}
			val, err := yamlNodeToValue(vNode, depth+1)
			if err != nil {
				return nil, err
			}
			m[key] = val
		}
		return m, nil
	case yaml.SequenceNode:
		arr := make([]any, 0, len(node.Content))
		for _, elem := range node.Content {
			val, err := yamlNodeToValue(elem, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, val)
		}
		return arr, nil
	case yaml.ScalarNode:
		switch node.Tag {
		case "!!null":
			return nil, nil
		case "!!bool":
			return strconv.ParseBool(node.Value)
		case "!!int":
			n, err := strconv.ParseInt(node.Value, 0, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid YAML int %q: %w", node.Value, err)
			}
			return n, nil
		case "!!float":
			f, err := strconv.ParseFloat(node.Value, 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, fmt.Errorf("invalid YAML float %q", node.Value)
			}
			return f, nil
		case "!!str", "!!timestamp":
			return node.Value, nil
		default:
			return node.Value, nil
		}
	default:
		return nil, fmt.Errorf("unsupported YAML node kind %d", node.Kind)
	}
}
