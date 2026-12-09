// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution_test

import (
	"encoding/json"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A series' identity is its group's identity fields in name order, one it
// lacks bound to null - added to its dimensions and counted - and a
// dimension that is no identity field left out; where the group's
// dimensions are dynamic, every dimension it has. Its digest is the
// canonical identity digest of those fields.
func TestASeriesIdentityIsItsGroupsIdentityFieldsInNameOrder(t *testing.T) {
	facts := execution.QueryPlanFacts{TenantID: "tenant", BusinessID: "2"}
	facts.Normalization.DatasetContract.IdentityFields = []string{"ip", "device", "cloud"}
	dimensions := map[string]json.RawMessage{"ip": json.RawMessage(`"192.0.2.1"`), "device": json.RawMessage(`"eth0"`),
		"other": json.RawMessage(`"x"`)}
	identity, err := execution.DeriveSeriesIdentity(facts, dimensions)
	if err != nil {
		t.Fatal(err)
	}
	want := []contract.DimensionFieldV2{{Name: "cloud", Value: execution.NullDimension},
		{Name: "device", Value: json.RawMessage(`"eth0"`)}, {Name: "ip", Value: json.RawMessage(`"192.0.2.1"`)}}
	if len(identity.Fields) != len(want) || identity.NullFields != 1 || string(dimensions["cloud"]) != "null" {
		t.Fatalf("identity %+v, dimensions %v", identity, dimensions)
	}
	for index := range want {
		if identity.Fields[index].Name != want[index].Name || string(identity.Fields[index].Value) != string(want[index].Value) {
			t.Fatalf("field %d: %+v, want %+v", index, identity.Fields[index], want[index])
		}
	}
	digest, err := contract.DeriveDimensionIdentityDigestV2("tenant", "2", want)
	if err != nil || identity.Encoding.Digest != digest {
		t.Fatalf("identity digest %s, want %s (%v)", identity.Encoding.Digest, digest, err)
	}
	facts.Normalization.DatasetContract.DynamicDimensions = true
	dynamic, err := execution.DeriveSeriesIdentity(facts, map[string]json.RawMessage{"z": json.RawMessage(`"1"`), "a": json.RawMessage(`"2"`)})
	if err != nil || len(dynamic.Fields) != 2 || dynamic.Fields[0].Name != "a" || dynamic.Fields[1].Name != "z" || dynamic.NullFields != 0 {
		t.Fatalf("dynamic identity %+v (%v), want a and z, nothing null", dynamic, err)
	}
}

// Where a group's dimensions are dynamic and its contract excludes some labels, a series' identity is every dimension
// but those, and they are taken out of its dimensions: the series' record and its events carry none of them. A
// contract may exclude labels only beside dynamic dimensions, named, sorted and once each.
func TestADynamicSeriesIdentityLeavesOutTheLabelsItsContractExcludes(t *testing.T) {
	facts := execution.QueryPlanFacts{TenantID: "tenant", BusinessID: "2"}
	facts.Normalization.DatasetContract.IdentityFields = []string{}
	facts.Normalization.DatasetContract.DynamicDimensions = true
	facts.Normalization.DatasetContract.DynamicDimensionsExclude = []string{"__name__", "db"}
	dimensions := map[string]json.RawMessage{"host": json.RawMessage(`"192.0.2.1"`), "db": json.RawMessage(`"system"`),
		"__name__": json.RawMessage(`"usage_value"`)}
	identity, err := execution.DeriveSeriesIdentity(facts, dimensions)
	if err != nil || len(identity.Fields) != 1 || identity.Fields[0].Name != "host" {
		t.Fatalf("identity %+v (%v), want host alone", identity, err)
	}
	if len(dimensions) != 1 || dimensions["host"] == nil {
		t.Fatalf("dimensions %v, want host alone", dimensions)
	}
	for name, excluded := range map[string][]string{
		"without dynamic dimensions": nil, "unsorted": {"db", "__name__"}, "twice": {"db", "db"}, "unnamed": {""},
	} {
		spec := validNormalizationSpec()
		spec.DatasetContract.DynamicDimensionsExclude = []string{"db"}
		if excluded != nil {
			spec.DatasetContract.DynamicDimensions, spec.DatasetContract.IdentityFields = true, []string{}
			spec.DatasetContract.DynamicDimensionsExclude = excluded
		}
		if err := spec.Validate(); err == nil {
			t.Errorf("%s: an excluding contract validated", name)
		}
	}
	spec := validNormalizationSpec()
	spec.DatasetContract.DynamicDimensions, spec.DatasetContract.IdentityFields = true, []string{}
	spec.DatasetContract.DynamicDimensionsExclude = []string{"__name__", "db"}
	if err := spec.Validate(); err != nil {
		t.Fatalf("a dynamic contract excluding sorted labels: %v", err)
	}
}

// validNormalizationSpec is a complete dataset normalization contract of fixed identity fields.
func validNormalizationSpec() execution.DatasetNormalizationSpec {
	return execution.DatasetNormalizationSpec{
		DatasetContract: contract.DatasetContractV2{SchemaDigest: "schema", NormalizationDigest: "normalization",
			IdentityFields: []string{"host"}, SourceTimeField: "_time", ReceivedTimeField: "_received_time"},
		SourceTimeUnit: execution.TimeUnitMillisecond, CanonicalSourceTimeUnit: execution.TimeUnitSecond,
		SeriesIdentityMode: execution.SeriesIdentityUQGroupKeysValuesV1, GroupKeyRule: execution.GroupKeyStripTableSuffixV1,
		ValueSelectionMode: execution.ValueSelectionResultOrFirstReferenceV1, CanonicalValueField: "value",
		ReceivedTimeMode: execution.ReceivedTimeProviderReceivedAt, Version: "uq-test-normalization-v1",
	}
}
