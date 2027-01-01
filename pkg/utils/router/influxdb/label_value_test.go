// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package influxdb

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
)

func TestResultTableLabelCodecs(t *testing.T) {
	const labels = `{"scene":"k8s","cluster_id":["A","B"],"empty":[],"one":["A"]}`
	var detail ResultTableDetail
	require.NoError(t, json.Unmarshal([]byte(`{"labels":`+labels+`}`), &detail))
	check := func(d ResultTableDetail) {
		t.Helper()
		encoded, err := json.Marshal(d.Labels)
		require.NoError(t, err)
		require.JSONEq(t, labels, string(encoded))
	}
	check(detail)
	data, err := detail.MarshalMsg(nil)
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), detail.Msgsize())
	var decoded ResultTableDetail
	left, err := decoded.UnmarshalMsg(data)
	require.NoError(t, err)
	require.Empty(t, left)
	check(decoded)
	var buf bytes.Buffer
	require.NoError(t, msgp.Encode(&buf, &detail))
	require.NoError(t, msgp.Decode(&buf, &decoded))
	check(decoded)
}

func TestInvalidResultTableLabels(t *testing.T) {
	for _, v := range []string{`12`, `{}`, `["A",false]`, `[["A"]]`, `["A",null]`} {
		var d ResultTableDetail
		require.Error(t, json.Unmarshal([]byte(`{"labels":{"cluster_id":`+v+`}}`), &d), v)
	}
}

func TestLabelValueRejectsBrokenMsgpack(t *testing.T) {
	for _, data := range [][]byte{
		msgp.AppendInt(nil, 42),
		msgp.AppendArrayHeader(nil, 2),
		msgp.AppendNil(msgp.AppendArrayHeader(nil, 1)),
	} {
		var label LabelValue
		_, err := label.UnmarshalMsg(data)
		require.Error(t, err)
		require.Error(t, msgp.Decode(bytes.NewReader(data), &label))
	}
}

func TestLegacyScalarLabels(t *testing.T) {
	var detail ResultTableDetail
	require.NoError(t, json.Unmarshal([]byte(`{"labels":{"scene":"k8s","old":null,"escaped":"a\/b\u4e2d","empty":""}}`), &detail))
	require.Equal(t, map[string]LabelValue{
		"scene": {Scalar: "k8s"}, "old": {}, "escaped": {Scalar: "a/b中"}, "empty": {},
	}, detail.Labels)
	packed, err := detail.MarshalMsg(nil)
	require.NoError(t, err)
	var old resultTableDetailBeforeSalt
	_, err = old.UnmarshalMsg(packed)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"scene": "k8s", "old": "", "escaped": "a/b中", "empty": ""}, old.Labels)
}

func BenchmarkResultTableScalarLabels(b *testing.B) {
	data := []byte(`{"table_id":"demo.logs","storage_id":1,"fields":["value","time"],"labels":{"scene":"k8s","cluster_id":"A"}}`)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var detail ResultTableDetail
		if err := json.Unmarshal(data, &detail); err != nil {
			b.Fatal(err)
		}
	}
}

func TestLabelValueUnmarshalJSONWhitespace(t *testing.T) {
	var label LabelValue
	for _, tc := range []struct {
		raw  string
		want LabelValue
	}{
		{`["A","B"]`, LabelValue{Values: []string{"A", "B"}}},
		{`"A"`, LabelValue{Scalar: "A"}},
		{`"A\tB"`, LabelValue{Scalar: "A\tB"}},
		{`null`, LabelValue{}},
	} {
		require.NoError(t, label.UnmarshalJSON([]byte(" \n"+tc.raw+"\t ")))
		require.Equal(t, tc.want, label)
	}
}
