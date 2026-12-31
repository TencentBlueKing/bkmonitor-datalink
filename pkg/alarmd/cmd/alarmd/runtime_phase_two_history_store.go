// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-redis/redis/v8"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/historystore"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/lookback"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/scheduler"
)

const (
	// historyStoreTick is how often the windows due to be settled are looked
	// for: a window waits for its permit from one to the next.
	historyStoreTick = 10 * time.Second
	// historyStoreMemoryShare is how full of its maxmemory the runtime Redis
	// may be with a query's points in it: the share a deployment is sized
	// to, past which alarmd's own state is what is refused.
	historyStoreMemoryShare = 0.8
)

// newHistoryKeeper is the process's store of the settled points of queries
// whose storage refuses to read their history back (017). It reads as the
// lookback does, by a permit nobody is waiting for, and settles nothing until
// a history is refused.
func newHistoryKeeper(client redis.Cmdable, statePrefix string, read lookback.Recheck,
	leastForLater func(execution.QueryPlanFacts) time.Duration, flights *scheduler.FlightCoordinator,
	engine *lookback.Engine, now func() time.Time, recorder *metric.Recorder) (*historystore.Keeper, error) {
	store, err := historystore.NewStore(client, statePrefix)
	if err != nil {
		return nil, err
	}
	keeper, err := historystore.NewKeeper(historystore.Options{Store: store, Now: now, Read: read, LeastForLater: leastForLater, Permit: lookbackPermit(flights),
		ArrivedBy: arrivalOf(engine), Room: runtimeRedisRoom(client)})
	if err != nil {
		return nil, err
	}
	recorder.SetHistoryStoreSource(func() metric.HistoryStoreReading {
		settled, points := keeper.Stats()
		rechecked, doubted := keeper.Rechecks()
		return metric.HistoryStoreReading{Settled: settled, Points: points, Rechecked: rechecked, Doubted: doubted, Queries: keeper.Queries()}
	})
	return keeper, nil
}

// arrivalOf is how late a group's data comes, as the lookback measures it.
func arrivalOf(engine *lookback.Engine) func(execution.QueryGroupIdentity) (historystore.Arrival, bool) {
	return func(queryGroup execution.QueryGroupIdentity) (historystore.Arrival, bool) {
		arrival, measured := engine.Arrival(queryGroup)
		return historystore.Arrival(arrival), measured
	}
}

// historyStoreFacts is where the store is for each query group it settles, as
// the fleet's rows carry it: the query furthest from answering of a group's.
func historyStoreFacts(keeper *historystore.Keeper) func() map[string]fleet.HistoryStoreFacts {
	return func() map[string]fleet.HistoryStoreFacts {
		facts := map[string]fleet.HistoryStoreFacts{}
		for query, reading := range keeper.Readings() {
			if held, has := facts[string(query.QueryGroup)]; has &&
				(held.ServesFrom == nil || !reading.Since.IsZero() && !reading.ServesFrom.After(*held.ServesFrom)) {
				continue
			}
			of := fleet.HistoryStoreFacts{LastOutcome: reading.LastOutcome}
			if !reading.Since.IsZero() {
				of.Since, of.ServesFrom = &reading.Since, &reading.ServesFrom
			}
			if reading.LastSettled != 0 {
				settled := time.Unix(reading.LastSettled, 0).UTC()
				of.LastSettled = &settled
			}
			facts[string(query.QueryGroup)] = of
		}
		return facts
	}
}

// queryPartsFacts is how each query group's query read in parts is, as the
// fleet's rows carry it.
func queryPartsFacts(readings func() map[execution.QueryGroupIdentity]accessuq.PartsReading) func() map[string]fleet.QueryPartsFacts {
	return func() map[string]fleet.QueryPartsFacts {
		facts := map[string]fleet.QueryPartsFacts{}
		for queryGroup, reading := range readings() {
			of := fleet.QueryPartsFacts{Of: reading.Of, TookSeconds: reading.Took.Seconds(), NotRead: reading.NotRead, AtMost: reading.AtMost}
			if !reading.ReadAt.IsZero() {
				at := reading.ReadAt.UTC()
				of.ReadAt = &at
			}
			facts[string(queryGroup)] = of
		}
		return facts
	}
}

// runtimeRedisRoom is whether the runtime Redis takes some bytes more within
// historyStoreMemoryShare of its maxmemory. One that sets no maxmemory has no
// share to stay within; one that does not say is not taken to have room.
func runtimeRedisRoom(client redis.Cmdable) func(context.Context, uint64) (bool, error) {
	return func(ctx context.Context, bytes uint64) (bool, error) {
		raw, err := client.Info(ctx, "memory").Result()
		if err != nil {
			return false, fmt.Errorf("alarmd history store: read the runtime Redis' memory: %w", err)
		}
		used, limit, err := redisMemoryOf(raw)
		if err != nil {
			return false, err
		}
		return limit == 0 || float64(used)+float64(bytes) <= historyStoreMemoryShare*float64(limit), nil
	}
}

func redisMemoryOf(raw string) (used, limit uint64, err error) {
	read := map[string]*uint64{"used_memory": &used, "maxmemory": &limit}
	lines := bufio.NewScanner(strings.NewReader(raw))
	for lines.Scan() {
		name, text, _ := strings.Cut(strings.TrimSpace(lines.Text()), ":")
		into, wanted := read[name]
		if !wanted {
			continue
		}
		if *into, err = strconv.ParseUint(text, 10, 64); err != nil {
			return 0, 0, fmt.Errorf("alarmd history store: the runtime Redis' %s: %w", name, err)
		}
		delete(read, name)
	}
	if len(read) != 0 {
		return 0, 0, errors.New("alarmd history store: the runtime Redis does not say its used_memory and maxmemory")
	}
	return used, limit, nil
}
