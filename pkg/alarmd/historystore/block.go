// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package historystore keeps the settled points of a query whose history its
// storage refuses to read back, for the comparisons that read them (017).
package historystore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A point is kept as two values: the series it has, and one number a series.
//
// The series are a roster: their identity digests, sorted, whole, in parts by
// the digests' first bits. A part is kept under the digest of its own bytes
// and never changed, so any two writers of one part write the same bytes
// under the same name, and a block that names one cannot be read against
// another's. A point shares with the point before every part whose series
// are the same: it costs eight bytes a series and a quarter for the names,
// and thirty-two a series once - and again only for the part, some
// seriesPerPart, a series came to or left. Kept whole, a roster would be
// written again at every point of a query whose series come and go.
const (
	seriesBytes  = sha256.Size
	valueBytes   = 8
	rosterName   = 16
	blockVersion = 1
	// blockHeader is the version, how many first bits of a digest name its
	// part, and how many series the point has.
	blockHeader   = 1 + 1 + 4
	seriesPerPart = 64
	maxPartBits   = 16
	// pointBytes is what a point costs a series, whatever its series do: the
	// value, and its share of the null marks and the names.
	pointBytes = valueBytes + 1
)

// ErrCorrupt is a block or roster whose bytes are not one this package
// wrote. Its point is missing, never read in part.
var ErrCorrupt = errors.New("alarmd historystore: a stored point is corrupt")

// ErrNoRoom is a read that would hold more than the process has room for.
var ErrNoRoom = errors.New("alarmd historystore: no room to hold the points read")

// Value is a series' value at a point: a number, or null - a series there
// with nothing to say, which is neither a zero nor a series not there.
type Value struct {
	Number float64
	Null   bool
}

// Point is one settled point of a query: every series it had.
type Point map[execution.SeriesIdentityDigest]Value

// rosterPart is one part of a roster and the name it is kept under.
type rosterPart struct {
	name   string
	series []byte
}

// partBitsOf is how many first bits of a digest name its part, for a roster
// of count: the fewest that leave a part seriesPerPart series.
func partBitsOf(count int) int {
	bits := 0
	for bits < maxPartBits && count>>bits > seriesPerPart {
		bits++
	}
	return bits
}

func partOf(digest []byte, bits int) int {
	return int(binary.BigEndian.Uint16(digest)) >> (maxPartBits - bits)
}

// encodePoint is point's roster, in parts, and its block.
func encodePoint(point Point) (parts []rosterPart, block []byte, err error) {
	series := make([]string, 0, len(point))
	for digest := range point {
		series = append(series, string(digest))
	}
	sort.Strings(series)
	bits := partBitsOf(len(series))
	parts = make([]rosterPart, 1<<bits)
	for _, digest := range series {
		raw, decodeErr := hex.DecodeString(digest)
		if decodeErr != nil || len(raw) != seriesBytes || hex.EncodeToString(raw) != digest {
			return nil, nil, fmt.Errorf("alarmd historystore: a series identity of %d characters is not a digest", len(digest))
		}
		part := &parts[partOf(raw, bits)]
		part.series = append(part.series, raw...)
	}
	block = make([]byte, 0, blockBytes(len(parts), len(series)))
	block = append(block, blockVersion, byte(bits))
	block = binary.BigEndian.AppendUint32(block, uint32(len(series)))
	for index := range parts {
		sum := sha256.Sum256(parts[index].series)
		parts[index].name = hex.EncodeToString(sum[:rosterName])
		block = append(block, sum[:rosterName]...)
	}
	nulls := make([]byte, (len(series)+7)/8)
	for index, digest := range series {
		value := point[execution.SeriesIdentityDigest(digest)]
		if value.Null {
			nulls[index/8] |= 1 << (index % 8)
			value.Number = 0
		} else if math.IsNaN(value.Number) || math.IsInf(value.Number, 0) {
			return nil, nil, errors.New("alarmd historystore: a value is not finite")
		}
		block = binary.BigEndian.AppendUint64(block, math.Float64bits(value.Number))
	}
	return parts, append(block, nulls...), nil
}

func blockBytes(parts, series int) int {
	return blockHeader + parts*rosterName + series*valueBytes + (series+7)/8
}

// partsOf is the names of the parts of the roster block's point has, in
// their order, and how many series they are together.
func partsOf(block string) (names []string, series int, err error) {
	if len(block) < blockHeader || block[0] != blockVersion || block[1] > maxPartBits {
		return nil, 0, ErrCorrupt
	}
	count := int(binary.BigEndian.Uint32([]byte(block[2:blockHeader])))
	names = make([]string, 1<<block[1])
	if len(block) != blockBytes(len(names), count) {
		return nil, 0, ErrCorrupt
	}
	for index := range names {
		names[index] = hex.EncodeToString([]byte(block[blockHeader+index*rosterName:][:rosterName]))
	}
	return names, count, nil
}

// heldPoint is a point as it is kept: its block, and the parts of its roster,
// which are the same bytes as those of every point of the same series.
type heldPoint struct {
	at     int64
	parts  []string
	values string
	nulls  string
}

// heldPointOf is the point block and rosters' parts, by name, hold, once it is
// seen to be whole.
func heldPointOf(at int64, rosters map[string]string, block string) (heldPoint, error) {
	names, count, err := partsOf(block)
	if err != nil {
		return heldPoint{}, err
	}
	point := heldPoint{at: at, parts: names}
	series := 0
	for index, name := range names {
		point.parts[index] = rosters[name]
		if sum := sha256.Sum256([]byte(point.parts[index])); hex.EncodeToString(sum[:rosterName]) != name {
			return heldPoint{}, ErrCorrupt
		}
		series += len(point.parts[index])
	}
	if series != count*seriesBytes {
		return heldPoint{}, ErrCorrupt
	}
	values := block[blockHeader+len(names)*rosterName:]
	point.values, point.nulls = values[:count*valueBytes], values[count*valueBytes:]
	return point, nil
}

// blankedBlock is block with the values of series null, and how many it had
// that were not: none for a block that is not whole.
func blankedBlock(at int64, rosters map[string]string, block string, series map[execution.SeriesIdentityDigest]bool) (blanked []byte, values int) {
	point, err := heldPointOf(at, rosters, block)
	if err != nil {
		return nil, 0
	}
	blanked = []byte(block)
	nulls := len(block) - len(point.nulls)
	numbers := nulls - len(point.values)
	for each := (cursor{heldPoint: &point}); ; {
		digest := each.digest()
		if digest == "" {
			return blanked, values
		}
		index := each.index
		if value := each.next(); value.Null || !series[execution.SeriesIdentityDigest(hex.EncodeToString([]byte(digest)))] {
			continue
		}
		blanked[nulls+index/8] |= 1 << (index % 8)
		clear(blanked[numbers+index*valueBytes:][:valueBytes])
		values++
	}
}

// cursor goes through a held point's series, in the order of their digests.
type cursor struct {
	*heldPoint
	part, offset, index int
}

// digest is the series the cursor is at, and empty past the last.
func (at *cursor) digest() string {
	for at.part < len(at.parts) && at.offset == len(at.parts[at.part]) {
		at.part, at.offset = at.part+1, 0
	}
	if at.part == len(at.parts) {
		return ""
	}
	return at.parts[at.part][at.offset : at.offset+seriesBytes]
}

// next is the value of the series the cursor is at, which it leaves.
func (at *cursor) next() Value {
	index := at.index
	at.offset, at.index = at.offset+seriesBytes, at.index+1
	if at.nulls[index/8]&(1<<(index%8)) != 0 {
		return Value{Null: true}
	}
	return Value{Number: math.Float64frombits(binary.BigEndian.Uint64([]byte(at.values[index*valueBytes : (index+1)*valueBytes])))}
}

// Held is the points a read found, as they are kept: a value of eight bytes a
// series and point, and a series' digest once. Built into records they are
// some twenty times that, so they are built a series at a time (Each).
type Held struct {
	points []heldPoint
	room   execution.RetainedBytesReserver
	bytes  uint64
	// count hears, once, what became of the points (PointServed,
	// PointNoRoom, PointUnused); nil when nobody counts them.
	count func(outcome string)
}

// Points is how many points are held.
func (held *Held) Points() int { return len(held.points) }

// Served says every series of the points was handed on.
func (held *Held) Served() { held.became(PointServed) }

// NoRoom says the series were not handed on, for the memory they take built.
func (held *Held) NoRoom() { held.became(PointNoRoom) }

func (held *Held) became(outcome string) {
	if held.count != nil {
		held.count(outcome)
		held.count = nil
	}
}

// SeriesPoint is a series' value at one source time.
type SeriesPoint struct {
	At    int64
	Value Value
}

// Each hands over every series of the points in the order of their digests,
// each with the points that have it in the order they were asked for. What is
// handed over is the next series' once it returns.
func (held *Held) Each(series func(execution.SeriesIdentityDigest, []SeriesPoint) error) error {
	cursors := make([]cursor, len(held.points))
	for index := range held.points {
		cursors[index].heldPoint = &held.points[index]
	}
	points := make([]SeriesPoint, 0, len(cursors))
	for {
		first := ""
		for index := range cursors {
			if digest := cursors[index].digest(); digest != "" && (first == "" || digest < first) {
				first = digest
			}
		}
		if first == "" {
			return nil
		}
		points = points[:0]
		for index := range cursors {
			if at := &cursors[index]; at.digest() == first {
				points = append(points, SeriesPoint{At: at.at, Value: at.next()})
			}
		}
		if err := series(execution.SeriesIdentityDigest(hex.EncodeToString([]byte(first))), points); err != nil {
			return err
		}
	}
}

// take takes bytes of the room the points are held against.
func (held *Held) take(ctx context.Context, bytes uint64) error {
	if held.room == nil {
		return nil
	}
	if err := held.room.ReserveRetainedBytes(ctx, bytes); err != nil {
		return fmt.Errorf("%w: %w", ErrNoRoom, err)
	}
	held.bytes += bytes
	return nil
}

// Release gives back the room the points took; they are read no more, and
// unused unless it was said what became of them.
func (held *Held) Release() {
	if held == nil {
		return
	}
	if held.room != nil && held.bytes != 0 {
		held.room.ReleaseRetainedBytes(held.bytes)
	}
	held.became(PointUnused)
	held.points, held.bytes = nil, 0
}
