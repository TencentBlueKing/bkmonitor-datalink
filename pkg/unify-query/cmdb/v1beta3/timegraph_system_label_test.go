// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package v1beta3

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
	routerInfluxdb "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

// TimeGraph's VM queries decide on the system label the way the query path does (internal/query
// ToVmExpandForExpression): a query over salted tables decides on it, so its result paths strip the label; one over
// tables without a switchover does not.
func TestTimeGraphVMQueryDecidesOnTheSystemLabelPerTable(t *testing.T) {
	mock.Init()
	influxdb.MockSpaceRouter(metadata.InitHashID(context.Background()))
	old := systemlabel.Enabled()
	systemlabel.SetEnabled(true)
	t.Cleanup(func() { systemlabel.SetEnabled(old) })

	decide := func(t *testing.T) bool {
		t.Helper()
		ctx := metadata.InitHashID(context.Background())
		metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid})
		q := &structured.QueryTs{SpaceUid: influxdb.SpaceUid, Start: "1741056443", End: "1741060043", Step: "1m",
			MetricMerge: "a", QueryList: []*structured.Query{{
				TableID: structured.TableID(influxdb.ResultTableVM), FieldName: "kube_pod_info", ReferenceName: "a",
			}}}
		_, params, err := (&Model{}).prepareTimeGraphVMQuery(ctx, q)
		require.NoError(t, err)
		require.True(t, params.IsDirectQuery())
		return params.SystemLabelActive
	}
	assert.False(t, decide(t), "tables without a switchover")
	restore := influxdb.MockSaltAllVMTables(metadata.InitHashID(context.Background()),
		[]routerInfluxdb.SaltSwitchover{{Kind: "enable", From: 1700000000, Applied: true}})
	t.Cleanup(restore)
	assert.True(t, decide(t), "salted tables")
}
