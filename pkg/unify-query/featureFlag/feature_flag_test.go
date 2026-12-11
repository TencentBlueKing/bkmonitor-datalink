// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package featureFlag

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

func TestValidateFeatureFlagSnapshot(t *testing.T) {
	for _, test := range []struct {
		name    string
		data    string
		wantErr bool
	}{
		{name: "empty snapshot", data: `{}`},
		{name: "legacy format", data: `{"test-flag":{"rule":"key eq \"test-user\"","percentage":100,"true":true,"false":false,"default":false}}`},
		{name: "current format", data: `{"test-flag":{"variations":{"enabled":true},"defaultRule":{"variation":"enabled"}}}`},
		{name: "disabled flag", data: `{"test-flag":{"disable":true,"variations":{"enabled":true},"defaultRule":{"variation":"enabled"}}}`},
		{name: "missing default rule", data: `{"test-flag":{"variations":{"enabled":true}}}`, wantErr: true},
		{name: "targeting without query", data: `{"test-flag":{"variations":{"enabled":true},"defaultRule":{"variation":"enabled"},"targeting":[{"variation":"enabled"}]}}`, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := ValidateFeatureFlagSnapshot([]byte(test.data)); (err != nil) != test.wantErr {
				t.Fatalf("expected error=%v, got %v", test.wantErr, err)
			}
		})
	}
}

func TestGetBkDataTableIDCheck(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	metadata.InitMetadata()

	MockFeatureFlag(ctx, `{
    "bk-data-table-id-auth": {
        "variations": {
            "Default": true,
            "true": true,
            "false": false
        },
        "targeting": [
            {
                "query": "spaceUid in [\"bkdata\", \"bkdata_1\"]",
                "percentage": {
                    "false": 100,
					"true": 0
                }
            },
			{
                "query": "tableID sw \"10000_\"",
                "percentage": {
                    "false": 100,
					"true": 0
                }
            }
        ],
        "defaultRule": {
            "variation": "Default"
        }
    }
}`)

	var actual bool

	metadata.SetUser(ctx, &metadata.User{SpaceUID: "bkdata_1"})
	actual = GetBkDataTableIDCheck(ctx, "")
	assert.Equal(t, false, actual)

	metadata.SetUser(ctx, &metadata.User{SpaceUID: "bkmonitor"})
	actual = GetBkDataTableIDCheck(ctx, "")
	assert.Equal(t, true, actual)

	metadata.SetUser(ctx, &metadata.User{SpaceUID: "bkmonitor"})
	actual = GetBkDataTableIDCheck(ctx, "10000_demo")
	assert.Equal(t, false, actual)

	metadata.SetUser(ctx, &metadata.User{SpaceUID: "bkdata_1_1"})
	actual = GetBkDataTableIDCheck(ctx, "")
	assert.Equal(t, true, actual)

	metadata.SetUser(ctx, &metadata.User{SpaceUID: "bkdata"})
	actual = GetBkDataTableIDCheck(ctx, "")
	assert.Equal(t, false, actual)
}

func TestGetQueryGuardrailBypassFeatureFlag(t *testing.T) {
	ctx := metadata.InitHashID(context.Background())
	metadata.InitMetadata()

	assert.NoError(t, MockFeatureFlag(ctx, `{
		"query-guardrail-bypass": {
			"variations": {
				"enabled": true,
				"disabled": false
			},
			"targeting": [
				{
					"query": "authVerified eq true and authAppCode eq \"bk_monitorv3\" and spaceUid eq \"bkcc__2\"",
					"variation": "enabled"
				}
			],
			"defaultRule": {
				"variation": "disabled"
			}
		}
	}`))

	// 伪造 Bk-Query-Source 请求头但未经认证（AuthVerified=false），不得命中豁免。
	metadata.SetUser(ctx, &metadata.User{Key: "strategy:101", SpaceUID: "bkcc__2"})
	assert.False(t, GetQueryGuardrailBypassFeatureFlag(ctx))

	// 经 JWT 验签写入可信应用身份后，命中对应空间与 appCode 的规则可放行。
	metadata.SetAuthIdentity(ctx, "bk_monitorv3", "alice")
	assert.True(t, GetQueryGuardrailBypassFeatureFlag(ctx))

	// 非授权应用或不同空间不可豁免。
	metadata.SetUser(ctx, &metadata.User{Key: "strategy:101", SpaceUID: "bkcc__2"})
	metadata.SetAuthIdentity(ctx, "other_app", "alice")
	assert.False(t, GetQueryGuardrailBypassFeatureFlag(ctx))

	metadata.SetUser(ctx, &metadata.User{Key: "strategy:101", SpaceUID: "bkcc__3"})
	metadata.SetAuthIdentity(ctx, "bk_monitorv3", "alice")
	assert.False(t, GetQueryGuardrailBypassFeatureFlag(ctx))
}

func TestGetMustVmQueryFeatureFlag(t *testing.T) {
	ctx := context.Background()

	log.InitTestLogger()
	metadata.InitMetadata()

	MockFeatureFlag(ctx, `{
	  	"must-vm-query": {
	  		"variations": {
	  			"Default": false,
	  			"true": true,
	  			"false": false
	  		},
	  		"targeting": [{
	  			"query": "tableID in [\"table_id_1\", \"table_id_2\"]",
	  			"percentage": {
	  				"true": 100,
	  				"false":0 
	  			}
	  		}],
	  		"defaultRule": {
	  			"variation": "Default"
	  		}
	  	},
		"range-vm-query": {
			"variations": {
	  			"Default": 0,
	  			"true": 30000
	  		},
			"targeting": [{
	  			"query": "tableID in [\"table_id_1\", \"table_id_3\"]",
	  			"percentage": {
	  				"true": 100
	  			}
	  		}],
	  		"defaultRule": {
	  			"variation": "Default"
	  		}
		}
	  }`)

	for name, c := range map[string]struct {
		TableID string

		Start int64
		End   int64

		Expected bool
	}{
		"vm 查询，时间区间不符合配置中的时间 - 1": {
			TableID:  "table_id_1",
			Start:    10000,
			End:      20000,
			Expected: false,
		},
		"vm 查询，时间区间不符合配置中的时间 - 2": {
			TableID:  "table_id_1",
			Start:    30000,
			End:      40000,
			Expected: false,
		},
		"vm 查询，时间区间符合配置中的时间": {
			TableID:  "table_id_1",
			Start:    30001,
			End:      40000,
			Expected: true,
		},
		"vm 未配置时间限制": {
			TableID:  "table_id_2",
			Start:    10000,
			End:      20000,
			Expected: true,
		},
		"vm 查询，不符合时间区间配置中的时间，但是不在 must-vm-query 中": {
			TableID:  "table_id_3",
			Start:    30000,
			End:      40000,
			Expected: false,
		},
		"vm 查询，时间区间符合配置中的时间，但是不在 must-vm-query 中": {
			TableID:  "table_id_3",
			Start:    30001,
			End:      40000,
			Expected: true,
		},
		"未配置 任何 vm 查询": {
			TableID:  "table_id_4",
			Start:    30001,
			End:      40000,
			Expected: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()

			start, end := time.Unix(c.Start, 0), time.Unix(c.End, 0)
			metadata.GetQueryParams(ctx).SetTime(start, start, end, 0, "", "")

			actual := GetMustVmQueryFeatureFlag(ctx, c.TableID)
			assert.Equal(t, c.Expected, actual)
		})
	}
}
