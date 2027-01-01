// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package worker

import (
	"reflect"
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// differ sets the first settable thing in value to something not its zero.
func differ(t *testing.T, value reflect.Value) {
	t.Helper()
	switch value.Kind() {
	case reflect.String:
		value.SetString("other")
	case reflect.Bool:
		value.SetBool(true)
	case reflect.Int, reflect.Int64:
		value.SetInt(1)
	case reflect.Uint32, reflect.Uint64:
		value.SetUint(1)
	case reflect.Pointer:
		value.Set(reflect.New(value.Type().Elem()))
	case reflect.Slice:
		value.Set(reflect.MakeSlice(value.Type(), 1, 1))
	case reflect.Struct:
		differ(t, value.Field(0))
	default:
		t.Fatalf("a field of kind %s: say how one differs", value.Kind())
	}
}

// Two bindings that differ in any one field are two shared bindings. A field
// left out of the comparison would hand the series settled by a completion the
// binding they were streamed with, and the Slot would fail.
func TestBindingsThatDifferInAnyFieldAreNotShared(t *testing.T) {
	kind := reflect.TypeOf(execution.NamedInputBinding{})
	for index := 0; index < kind.NumField(); index++ {
		var one, other execution.NamedInputBinding
		differ(t, reflect.ValueOf(&other).Elem().Field(index))
		if sameSharedBinding(&one, &other) {
			t.Errorf("bindings that differ in %s are taken for one", kind.Field(index).Name)
		}
	}
	if one, other := (execution.NamedInputBinding{}), (execution.NamedInputBinding{}); !sameSharedBinding(&one, &other) {
		t.Error("two equal bindings are not taken for one")
	}
}
