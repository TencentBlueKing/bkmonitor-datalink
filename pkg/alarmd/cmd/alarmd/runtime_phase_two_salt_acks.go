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
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisatomic"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// saltAcksTTL is how long the confirmations hash lives unless written again: longer than metadata waits for a
// confirmation (006 design 7.2 item 3, 30 minutes). Each round writes the whole hash, so a stale confirmation is gone
// the next round whatever the TTL; the TTL decides only what a Leader lost for a while - a failover stuck, the control
// restarting, its connection down - leaves behind: the hash, so metadata waits out its own bound rather than turn salt
// off or change its key under groups still split by it. An alarmd gone altogether costs metadata that bound.
const saltAcksTTL = 35 * time.Minute

// saltAcksSchema is the version of the hash's shape (__schema__).
const saltAcksSchema = "1"

// saltAcksWrite replaces the confirmations hash, KEYS[1], with the fields of ARGV[2..] in pairs and gives it a life of
// ARGV[1] milliseconds: one script rather than a MULTI/EXEC (see redisatomic for why), one key.
var saltAcksWrite = redisatomic.New("salt_mode_acks_write", `
redis.call('DEL', KEYS[1])
for index = 2, #ARGV, 2 do
  redis.call('HSET', KEYS[1], ARGV[index], ARGV[index + 1])
end
redis.call('PEXPIRE', KEYS[1], tonumber(ARGV[1]))
return 1
`)

// saltAcks writes the Leader's confirmations to metadata (006 design 7.2 item 3, 016 section 4 item 9): each round the
// whole hash at key - __schema__ and one field a table, <tenant>|<table>, its value the JSON of a
// controlplane.RealtimeSaltAck - with its TTL, from the switchovers read and the tables the current publication splits
// by salt. Nothing is written without a key.
type saltAcks struct {
	client  redis.Cmdable
	key     string
	windows func(context.Context) map[string][]saltswitch.Window
	// salted is the tables a group of which the current publication splits by salt; an error leaves the round to
	// renew what it confirmed before, and confirm nothing new.
	salted func(context.Context) (map[string]bool, error)
	now    func() time.Time

	mu    sync.Mutex
	given map[string]controlplane.RealtimeSaltAck
}

// write writes the round's confirmations, the whole hash in one script.
func (acks *saltAcks) write(ctx context.Context) error {
	if acks == nil || acks.key == "" {
		return nil
	}
	now := acks.now()
	acks.mu.Lock()
	defer acks.mu.Unlock()
	if salted, err := acks.salted(ctx); err == nil {
		windows := map[string][]controlplane.RealtimeSaltWindow{}
		for table, list := range acks.windows(ctx) {
			for _, window := range list {
				windows[table] = append(windows[table], controlplane.RealtimeSaltWindow{Kind: window.Kind, From: window.From,
					To: window.To, Applied: window.Applied})
			}
		}
		acks.given = controlplane.RealtimeSaltAcks(windows, salted, acks.given, now)
	}
	values := []any{saltAcksTTL.Milliseconds(), "__schema__", saltAcksSchema}
	for table, ack := range acks.given {
		encoded, err := json.Marshal(ack)
		if err != nil {
			return fmt.Errorf("salt mode acks: %w", err)
		}
		values = append(values, table, string(encoded))
	}
	if err := saltAcksWrite.Run(ctx, acks.client, []string{acks.key}, values...); err != nil {
		return fmt.Errorf("salt mode acks: write %s: %w", acks.key, err)
	}
	return nil
}

// publishedSaltTables reads the tables a group of which the current publication splits by salt.
func publishedSaltTables(source contentScopeSource) func(context.Context) (map[string]bool, error) {
	return func(ctx context.Context) (map[string]bool, error) {
		state, err := source.LoadActivationHead(ctx)
		if err != nil {
			return nil, err
		}
		published, err := source.LoadPublishedContent(ctx, state.Current)
		if err != nil {
			return nil, err
		}
		tables := map[string]bool{}
		for _, entry := range published.Groups {
			if entry.SaltTable != "" {
				tables[entry.SaltTable] = true
			}
		}
		return tables, nil
	}
}
