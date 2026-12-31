// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package platformsettings

import (
	"encoding/json"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/i18n"
)

// The default language is KAC's system setting where the platform keeps it - registered as base_config.<its path>
// like every dynamic setting, its i18n domain's default_language - a JSON string; null or empty states none, and a
// value of another type is refused as any field's is.
func TestTheDefaultLanguageIsReadWhereKACKeepsIt(t *testing.T) {
	if got := FieldDefaultLanguage.DBKey(); got != "base_config.domains.kac.i18n.default_language" {
		t.Fatalf("DBKey = %s", got)
	}
	for raw, want := range map[string]*string{`"en"`: ptr("en"), `"zh-hans"`: ptr("zh-hans"), `null`: nil, `""`: nil, `"  "`: nil} {
		layer, err := decodeLayer(map[Field]json.RawMessage{FieldDefaultLanguage: json.RawMessage(raw)})
		if err != nil || (want == nil) != (layer.DefaultLanguage == nil) || (want != nil && *layer.DefaultLanguage != *want) {
			t.Fatalf("%s: layer %v, %v; want %v", raw, layer.DefaultLanguage, err, want)
		}
		if err := CheckFieldValue(FieldDefaultLanguage, json.RawMessage(raw)); err != nil {
			t.Fatalf("%s: checked %v", raw, err)
		}
	}
	for _, raw := range []string{`5`, `true`, `["en"]`, `{"en":1}`} {
		if _, err := decodeLayer(map[Field]json.RawMessage{FieldDefaultLanguage: json.RawMessage(raw)}); err == nil {
			t.Fatalf("%s decoded", raw)
		}
		if err := CheckFieldValue(FieldDefaultLanguage, json.RawMessage(raw)); err == nil {
			t.Fatalf("%s checked", raw)
		}
	}
}

// The language resolves as KAC resolves its own: the system setting where it states one, else the deployment's
// rendered default, else Chinese; the first layer that states one wins whatever it states, Chinese included, and the
// source says which layer that was.
func TestTheDefaultLanguageResolvesAsKACResolvesIt(t *testing.T) {
	dynamic := func(value *string) Layer { return Layer{DefaultLanguage: value, Origin: HorizonSourceDynamic} }
	values := func(value *string) Layer { return Layer{DefaultLanguage: value, Origin: HorizonSourceValues} }
	for name, cell := range map[string]struct {
		dynamic, values *string
		want            i18n.Language
		source          HorizonSource
	}{
		"neither":                      {nil, nil, i18n.Chinese, HorizonSourceDefault},
		"values English":               {nil, ptr("en"), i18n.English, HorizonSourceValues},
		"values as the env writes it":  {nil, ptr("zh_hans"), i18n.Chinese, HorizonSourceValues},
		"dynamic English over values":  {ptr("en"), ptr("zh_hans"), i18n.English, HorizonSourceDynamic},
		"dynamic Chinese over values":  {ptr("zh-hans"), ptr("en"), i18n.Chinese, HorizonSourceDynamic},
		"an empty dynamic one is none": {ptr(""), ptr("en"), i18n.English, HorizonSourceValues},
		"traditional reads as Chinese": {ptr("zh-hant"), ptr("en"), i18n.Chinese, HorizonSourceDynamic},
		"dynamic alone, English as US": {ptr("en-US"), nil, i18n.English, HorizonSourceDynamic},
	} {
		resolved, sources := ResolveSources(CodeDefaults(), dynamic(cell.dynamic), values(cell.values))
		if resolved.DefaultLanguage != cell.want || sources[FieldDefaultLanguage] != cell.source {
			t.Errorf("%s: %s from %s, want %s from %s", name, resolved.DefaultLanguage, sources[FieldDefaultLanguage], cell.want, cell.source)
		}
	}
	chinese, english := CodeDefaults(), CodeDefaults()
	english.DefaultLanguage = i18n.English
	if chinese.Equal(english) {
		t.Fatal("two languages read as equal settings")
	}
	if changed := chinese.ChangedFields(english); len(changed) != 1 || changed[0] != FieldDefaultLanguage {
		t.Fatalf("changed %v, want the language alone", changed)
	}
}

func ptr(value string) *string { return &value }
