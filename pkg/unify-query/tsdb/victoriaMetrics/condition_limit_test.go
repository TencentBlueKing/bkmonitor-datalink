// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package victoriaMetrics

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/curl"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

type countingCurl struct {
	calls int
}

func (c *countingCurl) WithDecoder(_ func(ctx context.Context, reader io.Reader, resp any) (int, error)) {
}

func (c *countingCurl) Request(_ context.Context, _ string, _ curl.Options, res any) (int, error) {
	c.calls++
	if vmResp, ok := res.(*VmResponse); ok {
		vmResp.Result = true
		vmResp.Code = OK
	}
	return 2, nil
}

func TestCountVmExpandConditions(t *testing.T) {
	require.Equal(t, 0, countVmExpandConditions(nil))
	require.Equal(t, 0, countVmExpandConditions(&metadata.VmExpand{}))

	expand := &metadata.VmExpand{
		MetricFilterCondition: map[string]string{
			"a": `bk_biz_id="2", instance=~"a,b or c", result_table_id="rt_a" or bk_biz_id="2", result_table_id="rt_b"`,
		},
	}
	// 第一分支 3 个条件（引号内的逗号和 " or " 不拆分）+ 第二分支 2 个条件 = 5
	require.Equal(t, 5, countVmExpandConditions(expand))
}

func TestInstanceMaxConditionNumGuardrail(t *testing.T) {
	metadata.InitMetadata()
	ctx := metadata.InitHashID(context.Background())
	metadata.SetUser(ctx, &metadata.User{Key: "username:alice", SpaceUID: "bkcc__2"})
	metadata.SetExpand(ctx, &metadata.VmExpand{
		ResultTableList: []string{"2_rt"},
		MetricFilterCondition: map[string]string{
			"a": `a="1", b="2", c="3"`,
		},
	})

	fakeCurl := &countingCurl{}
	inst := &Instance{
		maxConditionNum: 2,
		url:             "http://example.test/query",
		curl:            fakeCurl,
		timeout:         time.Second,
	}

	_, _, err := inst.DirectQueryRange(ctx, "a", time.Unix(0, 0), time.Unix(60, 0), time.Minute)
	require.Error(t, err)
	limitErr, ok := metadata.IsQueryLimitError(err)
	require.True(t, ok)
	require.Equal(t, metadata.CodeQueryLimitExceeded, limitErr.Code)
	require.Equal(t, "vm_max_condition_num", limitErr.Reason)
	require.Equal(t, 0, fakeCurl.calls, "超限拦截后不应再请求下游 VM")

	// QuerySeries 也受 VmConditionNum 保护
	_, err = inst.QuerySeries(ctx, &metadata.Query{VmRt: "2_rt", VmConditionNum: 3}, time.Unix(0, 0), time.Unix(60, 0))
	require.Error(t, err)
	_, ok = metadata.IsQueryLimitError(err)
	require.True(t, ok)
	require.Equal(t, 0, fakeCurl.calls)

	// DirectLabelValues 也受 VmConditionNum 保护
	_, err = inst.DirectLabelValues(ctx, "bk_target_ip", time.Unix(0, 0), time.Unix(60, 0), 100)
	require.Error(t, err)
	_, ok = metadata.IsQueryLimitError(err)
	require.True(t, ok)
	require.Equal(t, 0, fakeCurl.calls)

	// 通过 featureFlag 豁免指定空间后应放行
	prevBypass := checkVMGuardrailBypass
	checkVMGuardrailBypass = func(context.Context) bool { return true }
	defer func() {
		checkVMGuardrailBypass = prevBypass
	}()

	err = inst.checkConditionNumLimit(ctx, 3)
	require.NoError(t, err)
}
