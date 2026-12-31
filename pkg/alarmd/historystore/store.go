// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package historystore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

const (
	keyFamily = ":hist:"
	dayLayout = "20060102"
	// rosterField precedes the name of a roster's part in a day's hash. A point's field
	// is its source time, all digits.
	rosterField = "r:"
	// expiryMargin is how much longer than the oldest point read a day is
	// kept: the day itself, whose first point is a day older than its last,
	// and a day for a reader that is late.
	expiryMargin = 48 * time.Hour
)

// Query is whose points a store holds: a Query Group's query at one
// revision. Another revision asks for something else, and reads none of them.
type Query struct {
	QueryGroup execution.QueryGroupIdentity
	Revision   execution.QueryRevision
}

// Store keeps settled points in the runtime Redis: a hash a query and UTC day
// of the points' own source time, a field a point (encodePoint), and in the
// same hash the parts of the rosters its points name, which go with it.
//
// Every write is one two writers may both make: a part is written under the
// name of its bytes, and a settled point read twice is the same point.
type Store struct {
	client redis.Cmdable
	prefix string
}

// NewStore keeps the points under prefix, the deployment's state prefix.
func NewStore(client redis.Cmdable, prefix string) (*Store, error) {
	if client == nil || prefix == "" {
		return nil, errors.New("alarmd historystore: a client and the deployment's state prefix are required")
	}
	return &Store{client: client, prefix: prefix}, nil
}

func (store *Store) dayKey(query Query, sourceTime int64) string {
	return store.prefix + keyFamily + string(query.QueryGroup) + ":" + string(query.Revision) + ":" +
		time.Unix(sourceTime, 0).UTC().Format(dayLayout)
}

// About is what is known of a query beside its points.
type About struct {
	// Since is when its first point was kept, zero before one is.
	Since time.Time
	// Arrival is the latest measure of how late its data comes, whichever
	// worker made it; zero before one has.
	Arrival Arrival
}

// Arrival is how long past its window's end a query's data was last seen
// arriving, when that was seen, and whether a later look found no more:
// without one Past is only the least it takes.
type Arrival struct {
	Past      time.Duration `json:"past"`
	At        time.Time     `json:"at"`
	Confirmed bool          `json:"confirmed"`
}

const (
	sinceField   = "since"
	arrivalField = "arrival"
)

func (store *Store) aboutKey(query Query) string {
	return store.prefix + keyFamily + string(query.QueryGroup) + ":" + string(query.Revision) + ":about"
}

// About is what is kept of query beside its points.
func (store *Store) About(ctx context.Context, query Query) (About, error) {
	values, err := store.client.HMGet(ctx, store.aboutKey(query), sinceField, arrivalField).Result()
	if err != nil {
		return About{}, fmt.Errorf("alarmd historystore: read what is known of a query: %w", err)
	}
	var about About
	if text, held := values[0].(string); held {
		seconds, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return About{}, fmt.Errorf("alarmd historystore: read when a query was first settled: %w", err)
		}
		about.Since = time.Unix(seconds, 0)
	}
	if text, held := values[1].(string); held {
		if err := json.Unmarshal([]byte(text), &about.Arrival); err != nil {
			return About{}, fmt.Errorf("alarmd historystore: read how late a query's data comes: %w", err)
		}
	}
	return about, nil
}

// KeepArrival keeps arrival, for the worker that takes query over: it has
// yet to measure its own, and the points settled until then would be missing.
func (store *Store) KeepArrival(ctx context.Context, query Query, arrival Arrival, furthest time.Duration) error {
	text, err := json.Marshal(arrival)
	if err != nil {
		return err
	}
	key := store.aboutKey(query)
	pipe := store.client.Pipeline()
	pipe.HSet(ctx, key, arrivalField, text)
	pipe.Expire(ctx, key, furthest+expiryMargin)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("alarmd historystore: keep how late a query's data comes: %w", err)
	}
	return nil
}

// Since is when query's first point was kept, at when it is the one kept
// now; it is known as long as the points are read.
func (store *Store) Since(ctx context.Context, query Query, at time.Time, furthest time.Duration) (time.Time, error) {
	key := store.aboutKey(query)
	pipe := store.client.Pipeline()
	pipe.HSetNX(ctx, key, sinceField, at.Unix())
	first := pipe.HGet(ctx, key, sinceField)
	pipe.Expire(ctx, key, furthest+expiryMargin)
	if _, err := pipe.Exec(ctx); err != nil {
		return time.Time{}, fmt.Errorf("alarmd historystore: read when a query was first settled: %w", err)
	}
	seconds, err := first.Int64()
	if err != nil {
		return time.Time{}, fmt.Errorf("alarmd historystore: read when a query was first settled: %w", err)
	}
	return time.Unix(seconds, 0), nil
}

// Write keeps points by their source time, for readers up to furthest later -
// or later yet, for a day that is kept so already: a worker that has just
// taken a query over may have heard only the nearer of its comparisons.
// rosterBytes is what of their rosters no point of their day had.
func (store *Store) Write(ctx context.Context, query Query, furthest time.Duration, points map[int64]Point) (rosterBytes uint64, err error) {
	if query.QueryGroup == "" || query.Revision == "" || furthest <= 0 {
		return 0, errors.New("alarmd historystore: a query and how far back it is read are required")
	}
	if len(points) == 0 {
		return 0, nil
	}
	lasting := store.client.Pipeline()
	lasts := make(map[string]*redis.DurationCmd)
	for sourceTime := range points {
		if key := store.dayKey(query, sourceTime); lasts[key] == nil {
			lasts[key] = lasting.TTL(ctx, key)
		}
	}
	if _, err := lasting.Exec(ctx); err != nil {
		return 0, fmt.Errorf("alarmd historystore: read how long a day is kept: %w", err)
	}
	pipe := store.client.Pipeline()
	type written struct {
		added *redis.BoolCmd
		bytes int
	}
	var rosters []written
	expiries := make(map[string]time.Time)
	for sourceTime, point := range points {
		if sourceTime <= 0 {
			return 0, fmt.Errorf("alarmd historystore: a point at %d has no source time", sourceTime)
		}
		parts, block, err := encodePoint(point)
		if err != nil {
			return 0, err
		}
		key := store.dayKey(query, sourceTime)
		// The roster first: a reader between the two finds a point it does
		// not have yet, not one whose series it cannot name.
		for _, part := range parts {
			rosters = append(rosters, written{added: pipe.HSetNX(ctx, key, rosterField+part.name, part.series), bytes: len(part.series)})
		}
		pipe.HSet(ctx, key, strconv.FormatInt(sourceTime, 10), block)
		day := time.Unix(sourceTime, 0).UTC().Truncate(24 * time.Hour)
		expiries[key] = day.Add(furthest + expiryMargin)
	}
	for key, at := range expiries {
		// A key not there, or with no expiry, answers less than nothing.
		if time.Until(at) > lasts[key].Val() {
			pipe.ExpireAt(ctx, key, at)
		}
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, fmt.Errorf("alarmd historystore: write points: %w", err)
	}
	for _, part := range rosters {
		if part.added.Val() {
			rosterBytes += uint64(part.bytes)
		}
	}
	return rosterBytes, nil
}

// Read is the points kept at times, held against room, and how many of the
// times have one. They are read only when every time has: a comparison is
// answered by all of its points or by none, and the blocks of the week a
// query's store is still filling would be read each round for nothing. One
// whose bytes are not whole is not among them: corrupt counts those.
//
// What is held is asked of room before it is read, and is the caller's to
// give back (Held.Release).
func (store *Store) Read(ctx context.Context, query Query, times []int64, room execution.RetainedBytesReserver) (held *Held, kept []int64, corrupt int, err error) {
	held = &Held{room: room}
	defer func() {
		if err != nil {
			held.Release()
			held = nil
		}
	}()
	pipe := store.client.Pipeline()
	sizes := make([]*redis.Cmd, len(times))
	for index, at := range times {
		sizes[index] = pipe.Do(ctx, "HSTRLEN", store.dayKey(query, at), strconv.FormatInt(at, 10))
	}
	if len(times) == 0 {
		return held, nil, 0, nil
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return held, nil, 0, fmt.Errorf("alarmd historystore: read which points are kept: %w", err)
	}
	var bytes uint64
	for index, size := range sizes {
		length, err := size.Int64()
		if err != nil {
			return held, nil, 0, fmt.Errorf("alarmd historystore: read which points are kept: %w", err)
		}
		if length > 0 {
			kept, bytes = append(kept, times[index]), bytes+uint64(length)
		}
	}
	if len(kept) != len(times) {
		return held, kept, 0, nil
	}
	if err := held.take(ctx, bytes); err != nil {
		return held, kept, 0, err
	}
	fields := make([]hashField, len(times))
	for index, at := range times {
		fields[index] = hashField{key: store.dayKey(query, at), field: strconv.FormatInt(at, 10)}
	}
	blocks, err := store.fields(ctx, fields)
	if err != nil {
		return held, kept, 0, err
	}
	// A part is named by its bytes, so one of several days is read from the
	// first of them.
	var parts []hashField
	asked := make(map[string]bool)
	bytes = 0
	for _, of := range fields {
		names, count, err := partsOf(blocks[of])
		if err != nil {
			continue // counted below, with those whose roster is not whole
		}
		for _, name := range names {
			if !asked[name] {
				asked[name] = true
				parts = append(parts, hashField{key: of.key, field: rosterField + name})
				// A part has its share of the series, as digests go.
				bytes += uint64(count*seriesBytes/len(names)) + 1
			}
		}
	}
	if err := held.take(ctx, bytes); err != nil {
		return held, kept, 0, err
	}
	values, err := store.fields(ctx, parts)
	if err != nil {
		return held, kept, 0, err
	}
	rosters := make(map[string]string, len(parts))
	for part, series := range values {
		rosters[part.field[len(rosterField):]] = series
	}
	for index, of := range fields {
		point, err := heldPointOf(times[index], rosters, blocks[of])
		if err != nil {
			corrupt++
			continue
		}
		held.points = append(held.points, point)
	}
	return held, kept, corrupt, nil
}

// Withdraw takes the points at times out of the store, and is how many it had.
func (store *Store) Withdraw(ctx context.Context, query Query, times []int64) (withdrawn int, err error) {
	pipe := store.client.Pipeline()
	deleted := make([]*redis.IntCmd, len(times))
	for index, at := range times {
		deleted[index] = pipe.HDel(ctx, store.dayKey(query, at), strconv.FormatInt(at, 10))
	}
	if len(times) == 0 {
		return 0, nil
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, fmt.Errorf("alarmd historystore: withdraw points: %w", err)
	}
	for _, count := range deleted {
		withdrawn += int(count.Val())
	}
	return withdrawn, nil
}

// blanksAtOnce is how many points Blank holds at once.
const blanksAtOnce = 16

// Blank has series say nothing at times: each value of theirs there is null,
// which no comparison is made with. It is how many values it took. A point not
// kept, or not whole, stays as it is.
func (store *Store) Blank(ctx context.Context, query Query, times []int64, series map[execution.SeriesIdentityDigest]bool) (blanked int, err error) {
	// The points of some hours mostly have the same roster.
	rosters := make(map[string]string)
	for some := range slices.Chunk(times, blanksAtOnce) {
		fields := make([]hashField, len(some))
		for index, at := range some {
			fields[index] = hashField{key: store.dayKey(query, at), field: strconv.FormatInt(at, 10)}
		}
		blocks, err := store.fields(ctx, fields)
		if err != nil {
			return blanked, err
		}
		var parts []hashField
		for _, of := range fields {
			names, _, err := partsOf(blocks[of])
			if err != nil {
				continue
			}
			for _, name := range names {
				if _, read := rosters[name]; !read {
					rosters[name] = ""
					parts = append(parts, hashField{key: of.key, field: rosterField + name})
				}
			}
		}
		values, err := store.fields(ctx, parts)
		if err != nil {
			return blanked, err
		}
		for part, digests := range values {
			rosters[part.field[len(rosterField):]] = digests
		}
		pipe := store.client.Pipeline()
		count := 0
		for index, of := range fields {
			block, values := blankedBlock(some[index], rosters, blocks[of], series)
			if values != 0 {
				pipe.HSet(ctx, of.key, of.field, block)
				count += values
			}
		}
		if count == 0 {
			continue
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return blanked, fmt.Errorf("alarmd historystore: write points: %w", err)
		}
		blanked += count
	}
	return blanked, nil
}

// hashField is a field of a hash.
type hashField struct{ key, field string }

// fields reads fields of several hashes in one round trip, empty for one that
// is not there.
func (store *Store) fields(ctx context.Context, fields []hashField) (map[hashField]string, error) {
	byKey := make(map[string][]string)
	for _, field := range fields {
		byKey[field.key] = append(byKey[field.key], field.field)
	}
	pipe := store.client.Pipeline()
	commands := make(map[string]*redis.SliceCmd, len(byKey))
	for key, of := range byKey {
		commands[key] = pipe.HMGet(ctx, key, of...)
	}
	values := make(map[hashField]string, len(fields))
	if len(byKey) == 0 {
		return values, nil
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("alarmd historystore: read points: %w", err)
	}
	for key, command := range commands {
		for index, answer := range command.Val() {
			if text, ok := answer.(string); ok {
				values[hashField{key: key, field: byKey[key][index]}] = text
			}
		}
	}
	return values, nil
}
