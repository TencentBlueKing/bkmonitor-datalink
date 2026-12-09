// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"encoding/json"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// NullDimension is the JSON value bound to a declared identity dimension a
// series does not carry.
var NullDimension = json.RawMessage("null")

// SaltLabel is the label a salted table adds to every series, its bucket by a
// hash of the series' key (the query service treats it as a system label). It
// is no dimension of a group whose dimensions are dynamic, whatever the
// contract excludes: a series is the series it was before its table was
// salted, and its State reads on across the salting. It is left out here and
// not named in the contract's list: no series carries it before its table is
// salted, so a series' identity is the same with or without the rule, and a
// list that named it would move every such Plan to another Query Group, which
// carries nothing. An item grouped by it by name keeps it.
const SaltLabel = "bk_salt"

// SeriesIdentity is one series' dimension identity under its Query Group's
// normalization (DeriveSeriesIdentity). Fields is the list Encoding is of: a
// record of the series carries this very list, which is what lets the
// series' delivery digest take the fields' encoding from Encoding
// (contract.DeriveSeriesRecordsDigestV2). NullFields is how many identity
// fields the series lacked and were bound to null.
type SeriesIdentity struct {
	Fields     []contract.DimensionFieldV2
	Encoding   contract.DimensionIdentityEncodingV2
	NullFields uint64
}

// DeriveSeriesIdentity is a series' identity from its dimensions, named and
// encoded as its Query Group's normalization has them: the dataset
// contract's identity fields - every dimension, where its dimensions are
// dynamic, but those the contract excludes and the salt label, which are
// taken out of dimensions too - in name order, one the series lacks bound to null, added
// to dimensions and counted. One derivation for every provider of a group, so
// a series read from a realtime input and the same series queried are one
// series, its State the same whichever way it is read.
func DeriveSeriesIdentity(facts QueryPlanFacts, dimensions map[string]json.RawMessage) (SeriesIdentity, error) {
	var nullFields uint64
	identityFields := make([]contract.DimensionFieldV2, 0, len(facts.Normalization.DatasetContract.IdentityFields))
	names := facts.Normalization.DatasetContract.IdentityFields
	if facts.Normalization.DatasetContract.DynamicDimensions {
		for _, name := range facts.Normalization.DatasetContract.DynamicDimensionsExclude {
			delete(dimensions, name)
		}
		delete(dimensions, SaltLabel)
		names = make([]string, 0, len(dimensions))
		for name := range dimensions {
			names = append(names, name)
		}
	}
	for _, name := range names {
		value, ok := dimensions[name]
		if !ok {
			value = NullDimension
			dimensions[name] = value
			nullFields++
		}
		identityFields = append(identityFields, contract.DimensionFieldV2{Name: name, Value: value})
	}
	// Canonical identity requires deterministic field order, independent of
	// the order the provider returned them in.
	for left := 0; left < len(identityFields); left++ {
		for right := left + 1; right < len(identityFields); right++ {
			if identityFields[right].Name < identityFields[left].Name {
				identityFields[left], identityFields[right] = identityFields[right], identityFields[left]
			}
		}
	}
	encoding, err := contract.EncodeDimensionIdentityV2(facts.TenantID, facts.BusinessID, identityFields)
	if err != nil {
		return SeriesIdentity{}, err
	}
	return SeriesIdentity{Fields: identityFields, Encoding: encoding, NullFields: nullFields}, nil
}
