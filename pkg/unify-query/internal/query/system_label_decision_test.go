// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package query

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
)

// Two tables, one salted since a day before the query: an expression reading both decides for the whole request, one
// reading only the plain table does not, and with the switch off no request does, though the salted table is still
// named on the expand.
func TestSystemLabelDecisionCoversTheWholeRequest(t *testing.T) {
	// The decision is read back from the request's query params, which live in the metadata store.
	metadata.InitMetadata()
	old := systemlabel.Enabled()
	systemlabel.SetEnabled(true)
	t.Cleanup(func() { systemlabel.SetEnabled(old) })

	start, end := time.Unix(1741056000, 0), time.Unix(1741059600, 0)
	to := start.Unix() - 86400 + 300
	salted := []metadata.SaltSwitchover{{Kind: "enable", From: start.Unix() - 86400, To: &to, Applied: true}}
	qr := metadata.QueryReference{
		"a": {{QueryList: []*metadata.Query{{TableID: "t.salted", VmRt: "rt_a", VmCondition: `__name__="a_value", result_table_id="rt_a"`, SaltSwitchovers: salted}}}},
		"b": {{QueryList: []*metadata.Query{{TableID: "t.plain", VmRt: "rt_b", VmCondition: `__name__="b_value", result_table_id="rt_b"`}}}},
	}
	decide := func(t *testing.T, q string) (*metadata.VmExpand, bool) {
		t.Helper()
		ctx := metadata.InitHashID(context.Background())
		metadata.GetQueryParams(ctx).SetTime(start, start, end, time.Minute, "s", "UTC").SetLookBackDelta(5 * time.Minute)
		expr, err := parser.ParseExpr(q)
		require.NoError(t, err)
		expand, err := ToVmExpandForExpression(ctx, qr, expr)
		require.NoError(t, err)
		require.NotNil(t, expand)
		return expand, metadata.GetQueryParams(ctx).SystemLabelActive
	}

	expand, active := decide(t, `a / b`)
	assert.True(t, active, "one salted table decides for the whole expression")
	assert.Equal(t, []string{"t.salted"}, expand.SaltTables)

	expand, active = decide(t, `sum(b)`)
	assert.False(t, active, "the salted table is not read")
	assert.Empty(t, expand.SaltTables)

	systemlabel.SetEnabled(false)
	expand, active = decide(t, `a / b`)
	assert.False(t, active, "the switch is the emergency stop")
	assert.Equal(t, []string{"t.salted"}, expand.SaltTables)
}
