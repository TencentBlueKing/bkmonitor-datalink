// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package activecopy

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisscript"
)

const (
	// ownRecordLife is a strategy's hash's life, set again on every write to
	// it and every read: only the record of a strategy nobody has evaluated
	// for a week goes.
	ownRecordLife = 7 * 24 * time.Hour
	// ownRecordChunk is the fields one command carries: a strategy's 100,000
	// alerts opening at once are 100 commands of 3.5 ms at most each (019
	// section 7), and nothing else waits on the Redis longer than one.
	ownRecordChunk = 1000
	// ownRecordTimeout bounds one round trip: the events of a Slot wait on it.
	ownRecordTimeout = time.Second
	// ownSinceField is the hash's start: the unix second it was created at.
	// No fingerprint spells it (fingerprints are hex).
	ownSinceField = "_since"
)

// OwnStore keeps the record of Own in the runtime Redis: one hash per
// (tenant, strategy), field the fingerprint, value the alert's standing
// level, when its ABNORMAL was last sent and when its grace began.
type OwnStore struct {
	client redis.Cmdable
	prefix string
}

// NewOwnStore builds a store under the deployment's state prefix.
func NewOwnStore(client redis.Cmdable, prefix string) (*OwnStore, error) {
	if client == nil || strings.TrimSpace(prefix) == "" || strings.ContainsAny(prefix, "{} \t\r\n") {
		return nil, errors.New("alarmd activecopy: the open alert record's client and prefix are required")
	}
	return &OwnStore{client: client, prefix: prefix}, nil
}

func (store *OwnStore) key(key StrategyKey) string {
	return store.prefix + ":ownalerts:v1:" + url.PathEscape(key.TenantID) + ":" + url.PathEscape(key.StrategyID)
}

// read is a strategy's record and its start, zero where it has none: a
// record that is not there says nothing of the strategy's alerts. The start
// is set there and then, and the hash's life set again.
func (store *OwnStore) read(ctx context.Context, key StrategyKey, now time.Time) (map[string]ownRecord, time.Time, error) {
	records := map[string]ownRecord{}
	var since time.Time
	for cursor := uint64(0); ; {
		var fields []string
		if err := within(ctx, func(ctx context.Context) (err error) {
			fields, cursor, err = store.client.HScan(ctx, store.key(key), cursor, "*", ownRecordChunk).Result()
			return err
		}); err != nil {
			return nil, time.Time{}, err
		}
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i] == ownSinceField {
				if at, err := strconv.ParseInt(fields[i+1], 10, 64); err == nil {
					since = time.Unix(at, 0)
				}
				continue
			}
			records[fields[i]] = decodeOwnRecord(fields[i+1], now)
		}
		if cursor == 0 {
			break
		}
	}
	if err := within(ctx, func(ctx context.Context) error {
		pipe := store.client.Pipeline()
		if since.IsZero() {
			pipe.HSet(ctx, store.key(key), ownSinceField, now.Unix())
		}
		pipe.Expire(ctx, store.key(key), ownRecordLife)
		_, err := pipe.Exec(ctx)
		return err
	}); err != nil {
		return nil, time.Time{}, err
	}
	return records, since, nil
}

// ownRemoveScript removes the entries that are still what the caller names.
var ownRemoveScript = redisscript.New("open_alert_record_remove", `
for i = 1, #ARGV, 2 do
	if redis.call('HGET', KEYS[1], ARGV[i]) == ARGV[i + 1] then
		redis.call('HDEL', KEYS[1], ARGV[i])
	end
end
return 1`)

// write puts alerts of a strategy, and removes the ones whose entry is still
// the one given: another process may have opened the alert again since. One
// that fails part of the way may have written the chunks before: writing them
// again changes nothing.
func (store *OwnStore) write(ctx context.Context, key StrategyKey, put map[string]ownRecord, remove map[string]string) error {
	puts := make([]any, 0, 2*len(put))
	for fingerprint, record := range put {
		puts = append(puts, fingerprint, encodeOwnRecord(record))
	}
	for chunk := range slices.Chunk(puts, 2*ownRecordChunk) {
		if err := within(ctx, func(ctx context.Context) error {
			pipe := store.client.Pipeline()
			pipe.HSet(ctx, store.key(key), chunk...)
			pipe.Expire(ctx, store.key(key), ownRecordLife)
			_, err := pipe.Exec(ctx)
			return err
		}); err != nil {
			return err
		}
	}
	removes := make([]any, 0, 2*len(remove))
	for fingerprint, was := range remove {
		removes = append(removes, fingerprint, was)
	}
	for chunk := range slices.Chunk(removes, 2*ownRecordChunk) {
		if err := within(ctx, func(ctx context.Context) error {
			return ownRemoveScript.Run(ctx, store.client, []string{store.key(key)}, chunk...).Err()
		}); err != nil {
			return err
		}
	}
	return nil
}

// within gives a round trip ownRecordTimeout.
func within(ctx context.Context, trip func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, ownRecordTimeout)
	defer cancel()
	return trip(ctx)
}

// encodeOwnRecord is an alert's value: its standing level's id and priority,
// and the unix seconds of its last ABNORMAL and of its grace's end, 0 for
// none.
func encodeOwnRecord(record ownRecord) string {
	graceEnds := int64(0)
	if !record.graceEnds.IsZero() {
		graceEnds = record.graceEnds.Unix()
	}
	return strconv.FormatUint(uint64(record.standing.id), 10) + "," + strconv.FormatUint(uint64(record.standing.priority), 10) + "," +
		strconv.FormatInt(record.lastSent.Unix(), 10) + "," + strconv.FormatInt(graceEnds, 10)
}

// decodeOwnRecord reads a value. One that does not read is an open alert at
// no known level: the first RECOVERY at every level ends it, one that leaves
// a level out starts its grace. It has no kept.
func decodeOwnRecord(value string, now time.Time) ownRecord {
	unread := ownRecord{lastSent: now}
	parts := strings.Split(value, ",")
	if len(parts) != 4 {
		return unread
	}
	var numbers [4]int64
	for i, part := range parts {
		number, err := strconv.ParseInt(part, 10, 64)
		if err != nil || number < 0 {
			return unread
		}
		numbers[i] = number
	}
	record := ownRecord{standing: standingLevel{id: uint32(numbers[0]), priority: uint32(numbers[1])},
		lastSent: time.Unix(numbers[2], 0), kept: time.Unix(numbers[2], 0)}
	if numbers[3] != 0 {
		record.graceEnds = time.Unix(numbers[3], 0)
	}
	return record
}
