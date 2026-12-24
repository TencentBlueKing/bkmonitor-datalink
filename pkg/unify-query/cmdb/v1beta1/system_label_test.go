// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package v1beta1

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/mock"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb/victoriaMetrics"
	routerInfluxdb "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

// The relation queries decide on the system label the way the query path does (internal/query ToVmExpandForExpression)
// and their result paths follow that decision: over salted tables the label VM returns is stripped from the target
// list, over tables without a switchover it is kept as VM returned it.
func TestQueryResourceMatcherDecidesOnTheSystemLabelPerTable(t *testing.T) {
	mock.Init()
	ctx := metadata.InitHashID(context.Background())
	influxdb.MockSpaceRouter(ctx)
	old := systemlabel.Enabled()
	systemlabel.SetEnabled(true)
	t.Cleanup(func() { systemlabel.SetEnabled(old) })

	const timestamp = "1693973987"
	mock.Vm.Set(map[string]any{
		"query:1693973987count by (bcs_cluster_id, namespace, pod, container, version) (a)": victoriaMetrics.Data{
			ResultType: victoriaMetrics.VectorType,
			Result: []victoriaMetrics.Series{{
				Metric: map[string]string{"bcs_cluster_id": "BCS-K8S-00000", "namespace": "bkmonitor-operator", "pod": "bkm-pod-2", "version": "1.2.3", "bk_salt": "7"},
				Value:  []any{1693973987, "1"},
			}},
		},
	})
	run := func(t *testing.T) cmdb.Matchers {
		t.Helper()
		ctx := metadata.InitHashID(context.Background())
		metadata.SetUser(ctx, &metadata.User{SpaceUID: influxdb.SpaceUid, SkipSpace: "skip"})
		_, _, _, _, rets, err := testModel.QueryResourceMatcher(ctx, "", influxdb.SpaceUid, timestamp, "", "container",
			cmdb.Matcher{"container": "container"}, nil, true, nil)
		require.NoError(t, err)
		return rets
	}
	plain := cmdb.Matcher{"bcs_cluster_id": "BCS-K8S-00000", "namespace": "bkmonitor-operator", "pod": "bkm-pod-2", "version": "1.2.3"}

	t.Run("tables without a switchover", func(t *testing.T) {
		withSalt := cmdb.Matcher{"bk_salt": "7"}
		for k, v := range plain {
			withSalt[k] = v
		}
		assert.Equal(t, cmdb.Matchers{withSalt}, run(t))
	})
	t.Run("salted tables", func(t *testing.T) {
		restore := influxdb.MockSaltAllVMTables(metadata.InitHashID(context.Background()),
			[]routerInfluxdb.SaltSwitchover{{Kind: "enable", From: 1600000000, Applied: true}})
		t.Cleanup(restore)
		assert.Equal(t, cmdb.Matchers{plain}, run(t))
	})
}
