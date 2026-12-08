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
	"reflect"
	"strings"
	"testing"

	"github.com/tinylib/msgp/msgp"
)

// metadata 下发的形状：按 from 升序，收尾前 to 为 null。
const saltSwitchoversDetail = `{"table_id":"t.__default__","vm_rt":"2_vm_t","salt_switchovers":[` +
	`{"kind":"enable","from":1765000000,"to":1765000300,"applied":true},` +
	`{"kind":"rekey","from":1766000000,"to":null,"applied":false}]}`

func saltSwitchoversWant() []SaltSwitchover {
	to := int64(1765000300)
	return []SaltSwitchover{
		{Kind: "enable", From: 1765000000, To: &to, Applied: true},
		{Kind: "rekey", From: 1766000000, To: nil, Applied: false},
	}
}

func TestSaltSwitchoversFromJSON(t *testing.T) {
	var detail ResultTableDetail
	if err := json.Unmarshal([]byte(saltSwitchoversDetail), &detail); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(detail.SaltSwitchovers, saltSwitchoversWant()) {
		t.Fatalf("salt_switchovers decoded as %+v", detail.SaltSwitchovers)
	}
}

// 本地 KV 存的是 msgp 编码，两套生成的编解码（Marshal/Unmarshal、Encode/Decode）都要带上切换区间，nil 的 to 仍为 nil。
func TestSaltSwitchoversMsgpRoundTrip(t *testing.T) {
	var original ResultTableDetail
	if err := json.Unmarshal([]byte(saltSwitchoversDetail), &original); err != nil {
		t.Fatal(err)
	}

	data, err := original.MarshalMsg(nil)
	if err != nil {
		t.Fatal(err)
	}
	var unmarshaled ResultTableDetail
	if _, err = unmarshaled.UnmarshalMsg(data); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unmarshaled.SaltSwitchovers, saltSwitchoversWant()) {
		t.Fatalf("UnmarshalMsg: %+v", unmarshaled.SaltSwitchovers)
	}

	var buf bytes.Buffer
	writer := msgp.NewWriter(&buf)
	if err = original.EncodeMsg(writer); err != nil {
		t.Fatal(err)
	}
	if err = writer.Flush(); err != nil {
		t.Fatal(err)
	}
	var decoded ResultTableDetail
	if err = decoded.DecodeMsg(msgp.NewReader(&buf)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.SaltSwitchovers, saltSwitchoversWant()) {
		t.Fatalf("DecodeMsg: %+v", decoded.SaltSwitchovers)
	}
	if decoded.TableId != original.TableId || decoded.VmRt != original.VmRt {
		t.Fatalf("other fields lost: %+v", decoded)
	}
}

// 没开过盐的表：JSON 里没有这个键，解出来为空；再编成 JSON 也不带这个键。本地 KV 里旧版本写下的 msgp（没有这个键）照常解。
func TestDetailWithoutSaltSwitchovers(t *testing.T) {
	var detail ResultTableDetail
	if err := json.Unmarshal([]byte(`{"table_id":"t.__default__","vm_rt":"2_vm_t"}`), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.SaltSwitchovers != nil {
		t.Fatalf("salt_switchovers = %+v, want nil", detail.SaltSwitchovers)
	}
	encoded, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "salt_switchovers") {
		t.Fatalf("a table without switchovers encodes the key: %s", encoded)
	}

	old := msgp.AppendMapHeader(nil, 2)
	old = msgp.AppendString(old, "TableId")
	old = msgp.AppendString(old, "t.__default__")
	old = msgp.AppendString(old, "VmRt")
	old = msgp.AppendString(old, "2_vm_t")
	var decoded ResultTableDetail
	if _, err = decoded.UnmarshalMsg(old); err != nil {
		t.Fatal(err)
	}
	if decoded.SaltSwitchovers != nil || decoded.VmRt != "2_vm_t" {
		t.Fatalf("old encoding decoded as %+v", decoded)
	}
}
