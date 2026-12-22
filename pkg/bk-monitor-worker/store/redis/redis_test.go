// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package redis

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	redis "github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"

	redisUtils "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/register/redis"
)

var RedisClient redis.UniversalClient

var rs *Instance

var errPipelineTest = errors.New("pipeline test error")

type pipelineErrorHook struct{}

func (pipelineErrorHook) BeforeProcess(ctx context.Context, _ redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (pipelineErrorHook) AfterProcess(context.Context, redis.Cmder) error {
	return nil
}

func (pipelineErrorHook) BeforeProcessPipeline(
	ctx context.Context, _ []redis.Cmder,
) (context.Context, error) {
	return ctx, errPipelineTest
}

func (pipelineErrorHook) AfterProcessPipeline(context.Context, []redis.Cmder) error {
	return nil
}

func newRedisClient() {
	// 启动 server
	s, err := miniredis.Run()
	if err != nil {
		panic(err)
	}
	ctx := context.TODO()

	// 构建 client
	if RedisClient == nil {
		port, _ := strconv.Atoi(s.Port())
		RedisClient, err = redisUtils.NewRedisClient(
			ctx,
			&redisUtils.Option{
				Mode: redisUtils.StandAlone,
				Host: s.Host(),
				Port: port,
				Db:   0,
			},
		)
	}
	// 组装 rs
	if rs == nil {
		rs = &Instance{
			Client: RedisClient,
			ctx:    ctx,
		}
	}
}

func newIsolatedRedis(t *testing.T) (*Instance, *miniredis.Miniredis) {
	t.Helper()

	server, err := miniredis.Run()
	assert.NoError(t, err)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() {
		_ = client.Close()
		server.Close()
	})
	return &Instance{Client: client, ctx: context.Background()}, server
}

func TestPutGetDeleteData(t *testing.T) {
	newRedisClient()
	key, val := "bkm-put-test", "test case"
	err := rs.Put(key, val, 0)
	assert.Nil(t, err)

	// 获取数据
	byteData, _ := rs.Get(key)
	assert.Equal(t, string(byteData), val)

	// 删除数据
	err = rs.Delete(key)
	assert.Nil(t, err)

	// 校验数据不存在
	byteData, err = rs.Get(key)
	assert.Equal(t, string(byteData), "")
}

func TestHsetHgetData(t *testing.T) {
	newRedisClient()
	key, field, val := "bkm-put-test", "test", "test case"
	err := rs.HSet(key, field, val)
	assert.Nil(t, err)

	outputVal := rs.HGet(key, field)
	assert.Equal(t, outputVal, val)

	outputVal = rs.HGet(key, "not_found_field")
	assert.Empty(t, outputVal)
}

func TestHSetManyWithCompareAndPublishWithoutPublish(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	key := "result_table_detail"
	server.HSet(key, "exact", `{"a":1}`)
	server.HSet(key, "semantic", `{"a":1,"b":2}`)
	server.HSet(key, "changed", `{"a":1}`)

	before := server.CommandCount()
	changed, err := instance.HSetManyWithCompareAndPublish(key, map[string]string{
		"exact":    `{"a":1}`,
		"semantic": `{ "b": 2, "a": 1 }`,
		"changed":  `{"a":2}`,
		"missing":  `{"a":3}`,
	}, "", false)

	assert.NoError(t, err)
	assert.Equal(t, []string{"changed", "missing"}, changed)
	// 一次 HMGET，加上一条包含两个变化 field 的 HSET。
	assert.Equal(t, 2, server.CommandCount()-before)
	assert.Equal(t, `{"a":1}`, server.HGet(key, "exact"))
	// JSON 语义相同，不应用格式不同的新值覆盖旧值。
	assert.Equal(t, `{"a":1,"b":2}`, server.HGet(key, "semantic"))
	assert.Equal(t, `{"a":2}`, server.HGet(key, "changed"))
	assert.Equal(t, `{"a":3}`, server.HGet(key, "missing"))
}

func TestHSetManyWithCompareAndPublishReturnsNoChangedFields(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	key := "result_table_detail"
	server.HSet(key, "exact", `{"a":1}`)
	server.HSet(key, "semantic", `{"a":1,"b":2}`)

	before := server.CommandCount()
	changed, err := instance.HSetManyWithCompareAndPublish(key, map[string]string{
		"exact":    `{"a":1}`,
		"semantic": `{ "b": 2, "a": 1 }`,
	}, "", false)

	assert.NoError(t, err)
	assert.Empty(t, changed)
	// 所有 field 都未变化时只执行一次 HMGET，不写 Redis。
	assert.Equal(t, 1, server.CommandCount()-before)
}

func TestHSetManyWithCompareAndPublishPublishesChangedFields(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	key := "result_table_detail"
	channelName := "result_table_detail_channel"
	server.HSet(key, "unchanged", `{"a":1}`)
	server.HSet(key, "changed", `{"a":1}`)

	pubsub := instance.Client.Subscribe(instance.ctx, channelName)
	t.Cleanup(func() { _ = pubsub.Close() })
	_, err := pubsub.Receive(instance.ctx)
	assert.NoError(t, err)

	before := server.CommandCount()
	changed, err := instance.HSetManyWithCompareAndPublish(key, map[string]string{
		"unchanged": `{"a":1}`,
		"missing":   `{"a":3}`,
		"changed":   `{"a":2}`,
	}, channelName, true)
	assert.NoError(t, err)
	assert.Equal(t, []string{"changed", "missing"}, changed)
	// 一次 HMGET、一条多 field HSET、两个逐 field PUBLISH。
	assert.Equal(t, 4, server.CommandCount()-before)

	messages := make([]string, 0, len(changed))
	for range changed {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		message, receiveErr := pubsub.ReceiveMessage(ctx)
		cancel()
		assert.NoError(t, receiveErr)
		messages = append(messages, message.Payload)
	}
	assert.Equal(t, []string{"changed", "missing"}, messages)
}

func TestHSetManyWithCompareAndPublishEmptyAndValidation(t *testing.T) {
	instance, _ := newIsolatedRedis(t)

	changed, err := instance.HSetManyWithCompareAndPublish("", nil, "", true)
	assert.NoError(t, err)
	assert.Empty(t, changed)

	_, err = instance.HSetManyWithCompareAndPublish("", map[string]string{"field": `{}`}, "", false)
	assert.Error(t, err)
	_, err = instance.HSetManyWithCompareAndPublish("key", map[string]string{"field": `{}`}, "", true)
	assert.Error(t, err)
	_, err = instance.HSetManyWithCompareAndPublish("key", map[string]string{"": `{}`}, "", false)
	assert.Error(t, err)
}

func TestHSetManyWithCompareAndPublishReturnsPipelineError(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	instance.Client.AddHook(pipelineErrorHook{})

	changed, err := instance.HSetManyWithCompareAndPublish(
		"result_table_detail", map[string]string{"field": `{"a":1}`}, "", false,
	)
	assert.ErrorIs(t, err, errPipelineTest)
	assert.Empty(t, changed)
	assert.Empty(t, server.HGet("result_table_detail", "field"))
}

func TestHSetManyWithCompareAndPublishReturnsHMGetError(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	err := server.Set("result_table_detail", "not-a-hash")
	assert.NoError(t, err)

	changed, err := instance.HSetManyWithCompareAndPublish(
		"result_table_detail", map[string]string{"field": `{"a":1}`}, "", false,
	)
	assert.Error(t, err)
	assert.Empty(t, changed)
}

func TestHSetManyWithCompareAndPublishHandlesLargeBatch(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	values := make(map[string]string, 500)
	for i := 0; i < 500; i++ {
		values["field-"+strconv.Itoa(i)] = `{"a":1}`
	}

	before := server.CommandCount()
	changed, err := instance.HSetManyWithCompareAndPublish("result_table_detail", values, "", false)
	assert.NoError(t, err)
	assert.Len(t, changed, 500)
	assert.Contains(t, changed, "field-0")
	assert.Contains(t, changed, "field-499")
	// 大批量读取和写入分别只有一条 HMGET/HSET。
	assert.Equal(t, 2, server.CommandCount()-before)
}

func TestHSetManyWithCompareAndPublishPreservesStorageSegmentOrder(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	key := "result_table_detail"
	field := "2_bklog.test"
	oldValue := `{"storage_cluster_records":[{"storage_id":1},{"storage_id":2}]}`
	newValue := `{"storage_cluster_records":[{"storage_id":2},{"storage_id":1}]}`
	server.HSet(key, field, oldValue)

	changed, err := instance.HSetManyWithCompareAndPublish(
		key, map[string]string{field: newValue}, "", false,
	)

	assert.NoError(t, err)
	assert.Equal(t, []string{field}, changed)
	assert.Equal(t, newValue, server.HGet(key, field))
}

func TestResultTableDetailJSONEqualTraceSources(t *testing.T) {
	const baseValue = `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":3},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`

	tests := []struct {
		name      string
		oldValue  string
		newValue  string
		wantEqual bool
	}{
		{
			name:      "outer trace_sources order swapped is equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]},{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":3},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]}]}`,
			wantEqual: true,
		},
		{
			name:      "history_link_info order changed is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14},{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":3}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`,
			wantEqual: false,
		},
		{
			name:      "top-level is_shared changed is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":false,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":3},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`,
			wantEqual: false,
		},
		{
			name:      "history_link_info is_shared changed is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":false,"switched_at":1700000000,"retention":3},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`,
			wantEqual: false,
		},
		{
			name:      "is_active changed is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":false,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":3},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`,
			wantEqual: false,
		},
		{
			name:      "trace_source retention changed is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":15,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":3},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`,
			wantEqual: false,
		},
		{
			name:      "history_link_info retention changed is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":9},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`,
			wantEqual: false,
		},
		{
			name:      "updated_at changed is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000999,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":3},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`,
			wantEqual: false,
		},
		{
			name:      "route_tenant changed is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_1","route_tenant":"tenant_x","is_shared":true,"switched_at":1700000000,"retention":3},{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14}]},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]}]}`,
			wantEqual: false,
		},
		{
			name:      "missing trace_sources vs empty trace_sources is not equal",
			oldValue:  `{"storage_id":1,"is_shared":true}`,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[]}`,
			wantEqual: false,
		},
		{
			name:      "null trace_sources vs empty trace_sources is not equal",
			oldValue:  `{"storage_id":1,"trace_sources":null}`,
			newValue:  `{"storage_id":1,"trace_sources":[]}`,
			wantEqual: false,
		},
		{
			name:      "duplicate keys reordered is equal",
			oldValue:  `{"storage_id":1,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"dup","updated_at":1},{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"dup","updated_at":2}]}`,
			newValue:  `{"storage_id":1,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"dup","updated_at":2},{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"dup","updated_at":1}]}`,
			wantEqual: true,
		},
		{
			name:      "duplicate keys mismatch is not equal",
			oldValue:  `{"storage_id":1,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"dup","updated_at":1},{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"dup","updated_at":2}]}`,
			newValue:  `{"storage_id":1,"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"dup","updated_at":2},{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"dup","updated_at":2}]}`,
			wantEqual: false,
		},
		{
			name:      "outer order swapped with history_link_info swapped is not equal",
			oldValue:  baseValue,
			newValue:  `{"storage_id":1,"is_shared":true,"trace_sources":[{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false,"retention":30,"updated_at":1710000200,"history_link_info":[{"table_id":"3_bkapm.old_1","route_tenant":"tenant_c","is_shared":false,"switched_at":1708000000,"retention":15}]},{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true,"retention":7,"updated_at":1710000100,"history_link_info":[{"table_id":"2_bkapm.old_2","route_tenant":"tenant_b","is_shared":false,"switched_at":1705000000,"retention":14},{"table_id":"2_bkapm.old_1","route_tenant":"tenant_a","is_shared":true,"switched_at":1700000000,"retention":3}]}]}`,
			wantEqual: false,
		},
		{
			name:      "trace_sources reordered with same storage_cluster_records order is equal",
			oldValue:  `{"storage_cluster_records":[{"storage_id":1},{"storage_id":2}],"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false}]}`,
			newValue:  `{"storage_cluster_records":[{"storage_id":1},{"storage_id":2}],"trace_sources":[{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false},{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true}]}`,
			wantEqual: true,
		},
		{
			name:      "trace_sources reordered with storage_cluster_records order changed is not equal",
			oldValue:  `{"storage_cluster_records":[{"storage_id":1},{"storage_id":2}],"trace_sources":[{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true},{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false}]}`,
			newValue:  `{"storage_cluster_records":[{"storage_id":2},{"storage_id":1}],"trace_sources":[{"bk_tenant_id":"tenant_c","bk_biz_id":3,"app_name":"app_b","is_active":false},{"bk_tenant_id":"system","bk_biz_id":2,"app_name":"app_a","is_active":true}]}`,
			wantEqual: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotEqual, err := resultTableDetailJSONEqual(tc.oldValue, tc.newValue)
			assert.NoError(t, err)
			assert.Equal(t, tc.wantEqual, gotEqual)
		})
	}
}

func TestHScanFieldsReadsLargeHashWithoutReturningValues(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	const key = "result_table_detail:scan"
	for index := 0; index < 501; index++ {
		server.HSet(key, "field-"+strconv.Itoa(index), `{"payload":"must-not-be-returned-as-field"}`)
	}

	seen := make(map[string]struct{}, 501)
	var cursor uint64
	for {
		fields, nextCursor, err := instance.HScanFields(key, cursor, 50)
		assert.NoError(t, err)
		for _, field := range fields {
			assert.NotContains(t, field, "payload")
			seen[field] = struct{}{}
		}
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}
	assert.Len(t, seen, 501)
}

func TestHGetSHA1HexBatchAndMissingFields(t *testing.T) {
	instance, server := newIsolatedRedis(t)
	const key = "space_to_result_table"

	fields := make([]string, 0, 502)
	for i := 0; i < 501; i++ {
		field := "bkcc__" + strconv.Itoa(i)
		server.HSet(key, field, `{"rt":{"filters":[]}}`)
		fields = append(fields, field)
	}
	fields = append(fields, "bkcc__missing")

	assert.Greater(t, len(fields), hgetSHA1HexBatchSize)
	digests, err := instance.HGetSHA1Hex(key, fields...)
	assert.NoError(t, err)
	assert.Len(t, digests, 502)
	assert.Equal(t, sha1Hex(`{"rt":{"filters":[]}}`), digests["bkcc__0"])
	assert.Equal(t, sha1Hex(`{"rt":{"filters":[]}}`), digests["bkcc__49"])
	assert.Equal(t, sha1Hex(`{"rt":{"filters":[]}}`), digests["bkcc__50"])
	assert.Equal(t, sha1Hex(`{"rt":{"filters":[]}}`), digests["bkcc__500"])
	assert.Equal(t, "", digests["bkcc__missing"])
}

func TestHSetWithCASAndPublish(t *testing.T) {
	const (
		key     = "space_to_result_table"
		field   = "bkcc__100925"
		channel = "space_to_result_table:channel"
	)

	tests := []struct {
		name           string
		initialValue   string
		hasInitial     bool
		mutateBefore   func(server *miniredis.Miniredis)
		newValue       string
		wantUpdated    bool
		wantErr        error
		wantFinalValue string
	}{
		{
			name:           "insert_when_field_initially_absent",
			hasInitial:     false,
			newValue:       `{"a":{"filters":[]}}`,
			wantUpdated:    true,
			wantFinalValue: `{"a":{"filters":[]}}`,
		},
		{
			name:           "update_when_digest_matches",
			hasInitial:     true,
			initialValue:   `{"a":{"filters":[]}}`,
			newValue:       `{"a":{"filters":[]},"b":{"filters":[]}}`,
			wantUpdated:    true,
			wantFinalValue: `{"a":{"filters":[]},"b":{"filters":[]}}`,
		},
		{
			name:           "skip_when_byte_identical_and_unmodified",
			hasInitial:     true,
			initialValue:   `{"a":{"filters":[]}}`,
			newValue:       `{"a":{"filters":[]}}`,
			wantUpdated:    false,
			wantFinalValue: `{"a":{"filters":[]}}`,
		},
		{
			name:           "skip_when_json_equivalent_with_different_key_order",
			hasInitial:     true,
			initialValue:   `{"b": {"filters": []}, "a": {"filters": []}}`,
			newValue:       `{"a":{"filters":[]},"b":{"filters":[]}}`,
			wantUpdated:    false,
			wantFinalValue: `{"b": {"filters": []}, "a": {"filters": []}}`,
		},
		{
			name:         "conflict_on_fast_path_when_concurrent_writer_updated_field",
			hasInitial:   true,
			initialValue: `{"a":{"filters":[]}}`,
			mutateBefore: func(server *miniredis.Miniredis) {
				server.HSet(key, field, `{"a":{"filters":[]},"new_rt":{"filters":[]}}`)
			},
			newValue:       `{"a":{"filters":[]}}`,
			wantUpdated:    false,
			wantErr:        ErrHashFieldVersionConflict,
			wantFinalValue: `{"a":{"filters":[]},"new_rt":{"filters":[]}}`,
		},
		{
			name:         "conflict_on_update_path_when_concurrent_writer_updated_field",
			hasInitial:   true,
			initialValue: `{"a":{"filters":[]}}`,
			mutateBefore: func(server *miniredis.Miniredis) {
				server.HSet(key, field, `{"a":{"filters":[]},"new_rt":{"filters":[]}}`)
			},
			newValue:       `{"a":{"filters":[]},"other_rt":{"filters":[]}}`,
			wantUpdated:    false,
			wantErr:        ErrHashFieldVersionConflict,
			wantFinalValue: `{"a":{"filters":[]},"new_rt":{"filters":[]}}`,
		},
		{
			name:       "conflict_when_initially_absent_field_created_concurrently",
			hasInitial: false,
			mutateBefore: func(server *miniredis.Miniredis) {
				server.HSet(key, field, `{"new_rt":{"filters":[]}}`)
			},
			newValue:       `{"old_rt":{"filters":[]}}`,
			wantUpdated:    false,
			wantErr:        ErrHashFieldVersionConflict,
			wantFinalValue: `{"new_rt":{"filters":[]}}`,
		},
		{
			name:         "conflict_when_field_deleted_concurrently",
			hasInitial:   true,
			initialValue: `{"a":{"filters":[]}}`,
			mutateBefore: func(server *miniredis.Miniredis) {
				server.HDel(key, field)
			},
			newValue:       `{"a":{"filters":[]},"b":{"filters":[]}}`,
			wantUpdated:    false,
			wantErr:        ErrHashFieldVersionConflict,
			wantFinalValue: "",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			instance, server := newIsolatedRedis(t)
			if tc.hasInitial {
				server.HSet(key, field, tc.initialValue)
			}

			digests, err := instance.HGetSHA1Hex(key, field)
			assert.NoError(t, err)
			expectedDigest := digests[field]

			if tc.mutateBefore != nil {
				tc.mutateBefore(server)
			}

			sub := instance.Client.Subscribe(context.Background(), channel)
			t.Cleanup(func() { _ = sub.Close() })
			_, err = sub.Receive(context.Background())
			assert.NoError(t, err)

			updated, err := instance.HSetWithCASAndPublish(key, field, expectedDigest, tc.newValue, channel, field)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.wantUpdated, updated)
			assert.Equal(t, tc.wantFinalValue, server.HGet(key, field))

			if tc.wantUpdated {
				select {
				case msg := <-sub.Channel():
					assert.Equal(t, field, msg.Payload)
				case <-time.After(time.Second):
					t.Fatal("expected publish notification after CAS write")
				}
			} else {
				select {
				case msg := <-sub.Channel():
					t.Fatalf("unexpected publish notification: %s", msg.Payload)
				case <-time.After(30 * time.Millisecond):
				}
			}
		})
	}
}
