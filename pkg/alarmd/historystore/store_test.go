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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
)

// digest is a series identity as a real one is: its first bits any.
func digest(index int) execution.SeriesIdentityDigest {
	sum := sha256.Sum256([]byte(strconv.Itoa(index)))
	return execution.SeriesIdentityDigest(hex.EncodeToString(sum[:]))
}

// series is a series identity: 64 hexadecimal characters ending in tail.
func series(tail string) execution.SeriesIdentityDigest {
	return execution.SeriesIdentityDigest(strings.Repeat("0", 64-len(tail)) + tail)
}

var testQuery = Query{QueryGroup: "group-1", Revision: "revision-1"}

const week = 7 * 24 * time.Hour

func newTestStore(t *testing.T) (*Store, *redis.Client) {
	t.Helper()
	server := redistest.Start(t)
	if server == nil {
		t.Skip("no redis-server")
	}
	client := server.Client()
	store, err := NewStore(client, "test")
	if err != nil {
		t.Fatal(err)
	}
	return store, client
}

// read is the points kept at those of times that have one, read together.
func read(t *testing.T, store *Store, query Query, times ...int64) (map[int64]Point, int) {
	t.Helper()
	_, kept, _, err := store.Read(context.Background(), query, times, nil)
	if err != nil {
		t.Fatal(err)
	}
	held, _, corrupt, err := store.Read(context.Background(), query, kept, nil)
	if err != nil {
		t.Fatal(err)
	}
	return pointsOf(t, held), corrupt
}

// pointsOf is held as the points it was written from.
func pointsOf(t *testing.T, held *Held) map[int64]Point {
	t.Helper()
	points := map[int64]Point{}
	if held == nil {
		return points
	}
	for _, point := range held.points {
		points[point.at] = Point{}
	}
	last := execution.SeriesIdentityDigest("")
	if err := held.Each(func(series execution.SeriesIdentityDigest, of []SeriesPoint) error {
		if series <= last || len(of) == 0 {
			t.Fatalf("series %s of %d points was handed over after %s, want each once, in order", series, len(of), last)
		}
		last = series
		for _, point := range of {
			points[point.At][series] = point.Value
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return points
}

// A series not there, one with null and one with zero stay three things, and
// a number comes back as it went in.
func TestAPointKeepsAMissingANullAndAZeroSeriesApart(t *testing.T) {
	store, _ := newTestStore(t)
	at := time.Now().Truncate(time.Minute).Unix()
	written := Point{
		series("a1"): {Number: 0}, series("a2"): {Null: true}, series("a3"): {Number: 0.1}, series("a4"): {Number: -1.5e300},
		series("a5"): {Number: math.SmallestNonzeroFloat64}, series("a6"): {Number: 9007199254740993},
		series("a7"): {Number: 1}, series("a8"): {Number: 2}, series("a9"): {Null: true},
	}
	if _, err := store.Write(context.Background(), testQuery, week, map[int64]Point{at: written, at - 60: {}}); err != nil {
		t.Fatal(err)
	}
	points, corrupt := read(t, store, testQuery, at, at-60, at-120)
	if corrupt != 0 || !reflect.DeepEqual(points[at], written) {
		t.Fatalf("Read() = %v, corrupt %d; want %v", points[at], corrupt, written)
	}
	if _, there := points[at][series("aa")]; there {
		t.Fatal("a series the point did not have was read from it")
	}
	// A settled point of no series is kept, and is not one never settled.
	if empty, kept := points[at-60]; !kept || len(empty) != 0 {
		t.Fatalf("the settled empty point = %v, kept %v; want it kept and empty", empty, kept)
	}
	if _, kept := points[at-120]; kept {
		t.Fatal("a point never written was read")
	}
}

// Two owners of a group in a handover write one point each from their own
// read, with different series. Whichever order their writes land in, what is
// read is one of the two, every value on the series it was read for.
func TestTwoWritersOfOnePointNeverMixTheirSeries(t *testing.T) {
	at := time.Now().Truncate(time.Minute).Unix()
	first := Point{series("01"): {Number: 1}, series("03"): {Number: 3}}
	second := Point{series("01"): {Number: 1}, series("02"): {Number: 2}, series("03"): {Number: 3}}
	other := Point{series("04"): {Number: 4}, series("05"): {Number: 5}}
	for _, order := range [][]Point{{first, second}, {second, first}, {first, other}, {other, first}} {
		store, _ := newTestStore(t)
		for _, point := range order {
			if _, err := store.Write(context.Background(), testQuery, week, map[int64]Point{at: point}); err != nil {
				t.Fatal(err)
			}
		}
		if points, corrupt := read(t, store, testQuery, at); corrupt != 0 || !reflect.DeepEqual(points[at], order[len(order)-1]) {
			t.Fatalf("after %v: Read() = %v, corrupt %d; want the last write whole", order, points[at], corrupt)
		}
	}
}

// The points either side of a UTC midnight are kept in two days' hashes and
// read back together, each until the furthest comparison has read it.
func TestPointsEitherSideOfMidnightAreReadTogether(t *testing.T) {
	store, client := newTestStore(t)
	now := time.Now()
	midnight := now.UTC().Truncate(24 * time.Hour).Unix()
	before, after := Point{series("01"): {Number: 23}}, Point{series("01"): {Number: 24}}
	if _, err := store.Write(context.Background(), testQuery, week, map[int64]Point{midnight - 60: before, midnight: after}); err != nil {
		t.Fatal(err)
	}
	points, _ := read(t, store, testQuery, midnight-60, midnight)
	if !reflect.DeepEqual(points, map[int64]Point{midnight - 60: before, midnight: after}) {
		t.Fatalf("Read() = %v, want both sides of midnight", points)
	}
	keys, err := client.Keys(context.Background(), "test:hist:*").Result()
	if err != nil || len(keys) != 2 {
		t.Fatalf("keys = %v, %v; want one a UTC day", keys, err)
	}
	for _, key := range keys {
		day, err := time.Parse("20060102", key[strings.LastIndex(key, ":")+1:])
		if err != nil {
			t.Fatal(err)
		}
		// The day's last point is read last a week after the day ends.
		left, err := client.TTL(context.Background(), key).Result()
		if lastRead := day.Add(24*time.Hour + week); err != nil || now.Add(left).Before(lastRead) || left > 10*24*time.Hour {
			t.Fatalf("%s expires in %s, %v; want past %s and within ten days", key, left, err, lastRead)
		}
	}
}

// A day is kept until the furthest comparison of any has read it: a write for
// a nearer one - a worker just come, which has heard only that yet - leaves
// it as long, and one for a further one makes it longer.
func TestADayIsKeptForTheFurthestComparisonOfIt(t *testing.T) {
	const near = 24 * time.Hour
	now := time.Now()
	day := now.UTC().Truncate(24 * time.Hour)
	for name, order := range map[string][]time.Duration{"the nearer after": {week, near}, "the further after": {near, week}} {
		store, client := newTestStore(t)
		for index, furthest := range order {
			at := day.Unix() + int64(index)*60
			if _, err := store.Write(context.Background(), testQuery, furthest, map[int64]Point{at: {series("01"): {Number: 1}}}); err != nil {
				t.Fatal(err)
			}
		}
		left, err := client.TTL(context.Background(), store.dayKey(testQuery, day.Unix())).Result()
		if want := day.Add(week + expiryMargin).Sub(now); err != nil || left < want-time.Minute || left > want+time.Minute {
			t.Errorf("%s: the day is kept for %v, %v; want %v", name, left, err, want)
		}
	}
}

// Another revision of the query, and another group, read none of its points.
func TestAnotherRevisionReadsNoneOfThePoints(t *testing.T) {
	store, _ := newTestStore(t)
	at := time.Now().Truncate(time.Minute).Unix()
	if _, err := store.Write(context.Background(), testQuery, week, map[int64]Point{at: {series("01"): {Number: 1}}}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []Query{{QueryGroup: "group-1", Revision: "revision-2"}, {QueryGroup: "group-2", Revision: "revision-1"}} {
		if points, corrupt := read(t, store, query, at); len(points) != 0 || corrupt != 0 {
			t.Fatalf("%+v read %v, corrupt %d; want nothing", query, points, corrupt)
		}
	}
}

// A point whose bytes are cut, or whose roster is gone or is not the one it
// names, is missing and counted, and the others are read.
func TestAPointThatIsNotWholeIsMissing(t *testing.T) {
	at := time.Now().Truncate(time.Minute).Unix()
	whole, damaged := Point{series("01"): {Number: 1}}, Point{series("02"): {Number: 2}, series("03"): {Null: true}}
	for name, damage := range map[string]func(ctx context.Context, client *redis.Client, key, field, roster string) error{
		"cut": func(ctx context.Context, client *redis.Client, key, field, _ string) error {
			block, err := client.HGet(ctx, key, field).Result()
			if err != nil {
				return err
			}
			return client.HSet(ctx, key, field, block[:len(block)-1]).Err()
		},
		"empty": func(ctx context.Context, client *redis.Client, key, field, _ string) error {
			return client.HSet(ctx, key, field, "").Err()
		},
		"roster gone": func(ctx context.Context, client *redis.Client, key, _, roster string) error {
			return client.HDel(ctx, key, roster).Err()
		},
		"another roster": func(ctx context.Context, client *redis.Client, key, _, roster string) error {
			return client.HSet(ctx, key, roster, strings.Repeat("x", 64)).Err()
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, client := newTestStore(t)
			ctx := context.Background()
			if _, err := store.Write(ctx, testQuery, week, map[int64]Point{at: damaged, at - 60: whole}); err != nil {
				t.Fatal(err)
			}
			key, field := store.dayKey(testQuery, at), strconv.FormatInt(at, 10)
			block, err := client.HGet(ctx, key, field).Bytes()
			if err != nil {
				t.Fatal(err)
			}
			parts, _, err := partsOf(string(block))
			if err != nil {
				t.Fatal(err)
			}
			if err := damage(ctx, client, key, field, rosterField+parts[0]); err != nil {
				t.Fatal(err)
			}
			points, corrupt := read(t, store, testQuery, at, at-60)
			// One with no bytes at all is one not kept.
			damagedPoints := 1
			if name == "empty" {
				damagedPoints = 0
			}
			if _, kept := points[at]; kept || corrupt != damagedPoints || !reflect.DeepEqual(points[at-60], whole) {
				t.Fatalf("Read() = %v, corrupt %d; want the damaged point missing, %d corrupt, the other whole", points, corrupt, damagedPoints)
			}
		})
	}
}

// A point costs eight bytes a series and a bit, and a series' identity is
// kept once however many points have it - when every point has the series of
// the one before, and when one goes and another comes at every point, which
// costs the parts of the roster those two are in: what the sizing table
// charges a query. Every point reads back as it was.
func TestAPointCostsEightBytesASeries(t *testing.T) {
	const count, minutes = 1000, 30
	for name, changing := range map[string]int{"the same series": 0, "one changes a point": 1} {
		t.Run(name, func(t *testing.T) {
			store, client := newTestStore(t)
			ctx := context.Background()
			at := time.Now().UTC().Truncate(24 * time.Hour).Unix()
			points, rosterBytes := make(map[int64]Point, minutes), uint64(0)
			var times []int64
			for minute := range minutes {
				point := make(Point, count)
				for index := range count {
					point[digest(index+changing*minute)] = Value{Number: float64(index * minute)}
				}
				sourceTime := at + int64(minute)*60
				points[sourceTime], times = point, append(times, sourceTime)
				added, err := store.Write(ctx, testQuery, week, map[int64]Point{sourceTime: point})
				if err != nil {
					t.Fatal(err)
				}
				rosterBytes += added
			}
			fields, err := client.HGetAll(ctx, store.dayKey(testQuery, at)).Result()
			if err != nil {
				t.Fatal(err)
			}
			total, rosters := 0, 0
			for field, value := range fields {
				total += len(value)
				if strings.HasPrefix(field, rosterField) {
					rosters += len(value)
				}
			}
			// Two parts a change, of twice the series a part has at most.
			most := count*32 + minutes*(count*pointBytes+changing*2*2*seriesPerPart*32)
			if total > most || uint64(rosters) != rosterBytes || rosters < count*32 {
				t.Fatalf("%d points of %d series take %d bytes, want at most %d; %d of rosters, of which Write() said %d",
					minutes, count, total, most, rosters, rosterBytes)
			}
			if held, corrupt := read(t, store, testQuery, times...); corrupt != 0 || !reflect.DeepEqual(held, points) {
				t.Fatalf("Read() = %d points, %d corrupt; want the %d written", len(held), corrupt, minutes)
			}
			if again, err := store.Write(ctx, testQuery, week, points); err != nil || again != 0 {
				t.Fatalf("Write() again = %d, %v; want no roster new", again, err)
			}
		})
	}
}

// What cannot be a settled point is refused, and nothing of it is written.
func TestAPointThatCannotBeKeptIsRefused(t *testing.T) {
	store, client := newTestStore(t)
	at := time.Now().Truncate(time.Minute).Unix()
	for name, points := range map[string]map[int64]Point{
		"not a digest":   {at: {"series-1": {Number: 1}}},
		"upper case":     {at: {execution.SeriesIdentityDigest(strings.Repeat("A", 64)): {Number: 1}}},
		"not a number":   {at: {series("01"): {Number: math.NaN()}}},
		"infinite":       {at: {series("01"): {Number: math.Inf(1)}}},
		"no source time": {0: {series("01"): {Number: 1}}},
	} {
		if _, err := store.Write(context.Background(), testQuery, week, points); err == nil {
			t.Errorf("%s: Write() took it", name)
		}
	}
	if keys, err := client.Keys(context.Background(), "*").Result(); err != nil || len(keys) != 0 {
		t.Fatalf("keys = %v, %v; want none written", keys, err)
	}
}

// room is what a Slot has left to hold.
type room struct{ left, most, held uint64 }

func (room *room) ReserveRetainedBytes(_ context.Context, bytes uint64) error {
	if room.held+bytes > room.left {
		return errors.New("over the Slot's share")
	}
	room.held += bytes
	room.most = max(room.most, room.held)
	return nil
}

func (room *room) ReleaseRetainedBytes(bytes uint64) { room.held -= bytes }

// The points of a comparison are held in the Slot's room before they are
// read, for no less than they take - a series' identity once however many
// days' points have it - and given back. A room too small for them is asked,
// and reads nothing.
func TestPointsAreReadIntoTheRoomTheyTake(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	const count, days = 5000, 7
	today := time.Now().UTC().Truncate(time.Hour).Unix()
	var times []int64
	written := map[int64]Point{}
	for day := range int64(days) {
		at, point := today-day*86400, make(Point, count)
		for index := range count {
			point[digest(index)] = Value{Number: float64(day), Null: index%7 == 0}
		}
		times, written[at] = append(times, at), point
	}
	if _, err := store.Write(ctx, testQuery, 2*week, written); err != nil {
		t.Fatal(err)
	}
	// Eight bytes and a bit of each value, thirty-two of each series, and the
	// blocks' own names of the roster's parts.
	least := uint64(count * (days*valueBytes + seriesBytes))
	whole := &room{left: 1 << 40}
	held, kept, corrupt, err := store.Read(ctx, testQuery, times, whole)
	if err != nil || corrupt != 0 || len(kept) != days {
		t.Fatalf("Read() = %d kept, %d corrupt, %v; want the %d written", len(kept), corrupt, err, days)
	}
	if whole.held < least || whole.held > least*5/4 {
		t.Fatalf("%d series over %d points hold %d bytes of the room, want %d and at most a quarter more", count, days, whole.held, least)
	}
	if points := pointsOf(t, held); !reflect.DeepEqual(points, nulled(written)) {
		t.Fatalf("Each() handed over other points than were written")
	}
	held.Release()
	if held.Release(); whole.held != 0 {
		t.Fatalf("%d bytes of the room are still held after the release", whole.held)
	}
	for _, left := range []uint64{1000, whole.most - 1} {
		small := &room{left: left}
		if held, _, _, err := store.Read(ctx, testQuery, times, small); !errors.Is(err, ErrNoRoom) || held != nil || small.held != 0 {
			t.Fatalf("with room for %d: Read() = %v, %v, %d bytes held; want no room and nothing held", left, held, err, small.held)
		}
	}
	// One of them not kept, the others are not read for it.
	idle := &room{left: 1 << 40}
	if held, kept, _, err := store.Read(ctx, testQuery, append([]int64{today - 60}, times...), idle); err != nil || len(kept) != days || len(held.points) != 0 || idle.most != 0 {
		t.Fatalf("with a point missing: %d kept, %v, %d bytes asked for; want the %d told and none read", len(kept), err, idle.most, days)
	}
}

// nulled is points as they are kept: a null has no number.
func nulled(points map[int64]Point) map[int64]Point {
	for _, point := range points {
		for series, value := range point {
			if value.Null {
				point[series] = Value{Null: true}
			}
		}
	}
	return points
}
