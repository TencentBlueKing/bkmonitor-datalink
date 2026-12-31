// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"reflect"
	"testing"
	"time"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
)

// Every word of how a query is read in parts reaches the row of its object.
func TestHowAQueryIsReadInPartsReachesItsRow(t *testing.T) {
	at := time.Unix(1_700_000_000, 0).UTC()
	facts := queryPartsFacts(func() map[execution.QueryGroupIdentity]accessuq.PartsReading {
		return map[execution.QueryGroupIdentity]accessuq.PartsReading{
			"read":     {Of: 11, ReadAt: at, Took: 1500 * time.Millisecond, NotRead: "channel ^.*[3]$", AtMost: true},
			"not read": {Of: 11},
		}
	})()
	want := map[string]fleet.QueryPartsFacts{
		"read":     {Of: 11, ReadAt: &at, TookSeconds: 1.5, NotRead: "channel ^.*[3]$", AtMost: true},
		"not read": {Of: 11},
	}
	if !reflect.DeepEqual(facts, want) {
		t.Errorf("the rows carry %+v, want %+v", facts, want)
	}
}
