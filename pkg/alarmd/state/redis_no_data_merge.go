// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisscript"
)

func init() {
	_ = redisscript.Register("state_remove_staged_fields", removeStagedFieldsScript)
	_ = redisscript.Register("state_seal_staged_in_place", sealStagedInPlaceScript)
}

// removeStagedFieldsScript removes fields from a staged record while its marker stands.
//
// KEYS[1] the staged key. ARGV[1] the marker field; ARGV[2] the marker; then the fields.
//
// Replies: {'APPLIED'} or {'STAGE_LOST'}.
const removeStagedFieldsScript = `
if redis.call('HGET', KEYS[1], ARGV[1]) ~= ARGV[2] then return {'STAGE_LOST'} end
local chunk = 256
local index = 3
while index <= #ARGV do
  local stop = index + chunk - 1
  if stop > #ARGV then stop = #ARGV end
  redis.call('HDEL', KEYS[1], unpack(ARGV, index, stop))
  index = stop + 1
end
return {'APPLIED'}
`

// sealStagedInPlaceScript seals a staged record in place while its marker stands: the marker goes, the header is
// written, the key takes its lifetime. A reader finds the record only once it has a header.
//
// KEYS[1] the staged key. ARGV[1] the marker field; ARGV[2] the marker; ARGV[3] the header field; ARGV[4] the header;
// ARGV[5] the TTL in milliseconds.
//
// Replies: {'APPLIED'} or {'STAGE_LOST'}.
const sealStagedInPlaceScript = `
if redis.call('HGET', KEYS[1], ARGV[1]) ~= ARGV[2] then return {'STAGE_LOST'} end
redis.call('HDEL', KEYS[1], ARGV[1])
redis.call('HSET', KEYS[1], ARGV[3], ARGV[4])
redis.call('PEXPIRE', KEYS[1], ARGV[5])
return {'APPLIED'}
`

var removeStagedFieldsSHA = func() string {
	sum := sha1.Sum([]byte(removeStagedFieldsScript))
	return hex.EncodeToString(sum[:])
}()

var sealStagedInPlaceSHA = func() string {
	sum := sha1.Sum([]byte(sealStagedInPlaceScript))
	return hex.EncodeToString(sum[:])
}()

func (backend *RedisBackend) RemoveStagedFields(ctx context.Context, key, markerField string, marker []byte, fields []string,
) (HashDeltaOutcome, error) {
	args := make([]interface{}, 0, 2+len(fields))
	args = append(args, markerField, marker)
	for _, field := range fields {
		args = append(args, field)
	}
	if backend == nil || backend.client == nil {
		return HashDeltaOutcome{}, fmt.Errorf("state: redis backend is not configured")
	}
	keys := []string{key}
	reply, err := backend.client.EvalSha(ctx, removeStagedFieldsSHA, keys, args...).Result()
	if noScriptReply(err) {
		reply, err = backend.client.Eval(ctx, removeStagedFieldsScript, keys, args...).Result()
	}
	if err != nil {
		return HashDeltaOutcome{}, err
	}
	return decodeHashDeltaReply(reply)
}

func (backend *RedisBackend) SealStagedInPlace(ctx context.Context, seal HashStageSeal) (HashDeltaOutcome, error) {
	if seal.TTL <= 0 {
		return HashDeltaOutcome{}, fmt.Errorf("state: a sealed record needs a lifetime")
	}
	if backend == nil || backend.client == nil {
		return HashDeltaOutcome{}, fmt.Errorf("state: redis backend is not configured")
	}
	keys := []string{seal.Key}
	args := []interface{}{seal.MarkerField, seal.Marker, seal.HeaderField, seal.Header, seal.TTL.Milliseconds()}
	reply, err := backend.client.EvalSha(ctx, sealStagedInPlaceSHA, keys, args...).Result()
	if noScriptReply(err) {
		reply, err = backend.client.Eval(ctx, sealStagedInPlaceScript, keys, args...).Result()
	}
	if err != nil {
		return HashDeltaOutcome{}, err
	}
	return decodeHashDeltaReply(reply)
}

// pipelined runs commands in one round trip: the client this backend holds names only the commands its other paths
// use, and a pipeline carries any.
func (backend *RedisBackend) pipelined(ctx context.Context, commands func(redis.Pipeliner)) error {
	if backend == nil || backend.client == nil {
		return fmt.Errorf("state: redis backend is not configured")
	}
	_, err := backend.client.Pipelined(ctx, func(pipeline redis.Pipeliner) error {
		commands(pipeline)
		return nil
	})
	return err
}

func (backend *RedisBackend) RemoveHashFields(ctx context.Context, key string, fields []string) error {
	return backend.pipelined(ctx, func(pipeline redis.Pipeliner) { pipeline.HDel(ctx, key, fields...) })
}

func (backend *RedisBackend) HashLength(ctx context.Context, key string) (int64, error) {
	var length *redis.IntCmd
	if err := backend.pipelined(ctx, func(pipeline redis.Pipeliner) { length = pipeline.HLen(ctx, key) }); err != nil {
		return 0, err
	}
	return length.Val(), nil
}

func (backend *RedisBackend) RankAdd(ctx context.Context, key string, members []RankedMember, ttl time.Duration) error {
	if len(members) == 0 {
		return nil
	}
	ranked := make([]*redis.Z, len(members))
	for index, member := range members {
		ranked[index] = &redis.Z{Score: member.Score, Member: member.Member}
	}
	return backend.pipelined(ctx, func(pipeline redis.Pipeliner) {
		pipeline.ZAdd(ctx, key, ranked...)
		pipeline.PExpire(ctx, key, ttl)
	})
}

func (backend *RedisBackend) RankRange(ctx context.Context, key string, start, stop int64) ([]string, error) {
	var members *redis.StringSliceCmd
	if err := backend.pipelined(ctx, func(pipeline redis.Pipeliner) { members = pipeline.ZRange(ctx, key, start, stop) }); err != nil {
		return nil, err
	}
	return members.Val(), nil
}

func (backend *RedisBackend) RemoveKeys(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	return backend.pipelined(ctx, func(pipeline redis.Pipeliner) { pipeline.Del(ctx, keys...) })
}

func (backend *RedisBackend) RankTrim(ctx context.Context, key string, count int64) (int64, error) {
	var removed *redis.IntCmd
	if err := backend.pipelined(ctx, func(pipeline redis.Pipeliner) { removed = pipeline.ZRemRangeByRank(ctx, key, 0, count-1) }); err != nil {
		return 0, err
	}
	return removed.Val(), nil
}
