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
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The records a piece of a Plan split into pieces keeps of the no-data groups spanning them (016 B9 section 6.2):
// one value a period, and two hashes. Their kinds are their own, so no reader of a Plan's no-data memory, nor a glob
// anchored on its kind, ever meets them.
const (
	crossPieceRecordKind     = "nodata-cross-record"
	crossPieceCandidatesKind = "nodata-cross-candidates"
	crossPieceReturnedKind   = "nodata-cross-returned"
	// crossPieceConfirmedKind is piece 0's confirmed watermark of its split, one key a split, named by its piece 0: a
	// split cut again names a new piece 0, and its watermark starts unknown.
	crossPieceConfirmedKind = "nodata-cross-confirmed"
	// crossPieceJudgedKind is piece 0's record of the groups it took over, one hash a Plan's generation.
	crossPieceJudgedKind = "nodata-cross-judged"
	// crossPieceRosterKind is a piece's account of a period against a target roster, one value a period.
	crossPieceRosterKind = "nodata-cross-roster"

	crossPieceRecordSchema    = "alarmd-cross-piece-record"
	crossPieceConfirmedSchema = "alarmd-cross-piece-confirmed"
	crossPieceGroupsSchema    = "alarmd-cross-piece-groups"
	crossPieceReturnedSchema  = "alarmd-cross-piece-returned"
	crossPieceJudgedSchema    = "alarmd-cross-piece-judged"
	crossPieceRosterSchema    = "alarmd-cross-piece-roster"
	crossPieceSchemaVersion   = 1
	// crossPieceHeaderField is the hash field the groups' header lives in: a group key is a projection of a series'
	// labels and never begins with an underscore and a space.
	crossPieceHeaderField = "_ header"
	// crossPieceGroupsChunk bounds the groups one write's script carries: a piece whose every remembered group went
	// absent at once puts its whole memory, up to the no-data group bound of 100,000, and one script holding Redis for
	// all of it would stall every other caller - the same reason a departing memory is written in segments.
	crossPieceGroupsChunk = 5000
)

// CrossPieceRecordKeyV1 names a piece's record of the period starting at period.
func CrossPieceRecordKeyV1(prefix string, piece execution.CrossPieceIdentity, period execution.EvaluationTime) (string, error) {
	if err := crossPieceValid(prefix, piece); err != nil {
		return "", err
	}
	return executionKey(prefix, crossPieceRecordKind, piece.Plan, piece.StateGeneration, piece.Shard.MatcherDigest) + ":" +
		strconv.FormatInt(int64(period), 10), nil
}

// CrossPieceGroupsKeyV1 names one of a piece's hashes of groups spanning pieces.
func CrossPieceGroupsKeyV1(prefix string, piece execution.CrossPieceIdentity, set execution.CrossPieceGroupSet) (string, error) {
	if err := crossPieceValid(prefix, piece); err != nil {
		return "", err
	}
	var kind string
	switch set {
	case execution.CrossPieceCandidates:
		kind = crossPieceCandidatesKind
	case execution.CrossPieceReturned:
		kind = crossPieceReturnedKind
	default:
		return "", identityError("unknown cross-piece group set")
	}
	return executionKey(prefix, kind, piece.Plan, piece.StateGeneration, piece.Shard.MatcherDigest), nil
}

func crossPieceValid(prefix string, piece execution.CrossPieceIdentity) error {
	if err := validatePlanIdentity(prefix, piece.Plan, piece.StateGeneration); err != nil {
		return err
	}
	if err := piece.Validate(); err != nil {
		return &IdentityError{Err: err}
	}
	return nil
}

var _ execution.CrossPieceStore = (*ExecutionStore)(nil)

// crossPieceRecordValue is a piece's record of a period as stored.
type crossPieceRecordValue struct {
	Schema  string `json:"schema"`
	Version int    `json:"version"`
	execution.CrossPieceRecord
}

// crossPieceGroupsHeader is a piece's hash's header: what it is, and how many writes it has taken, which a write
// proves it read before it changes the hash.
type crossPieceGroupsHeader struct {
	Schema   string `json:"schema"`
	Version  int    `json:"version"`
	Revision uint64 `json:"revision"`
}

// WriteCrossPieceRecord writes a piece's record of a period, kept CrossPieceRecordPeriods of the realtime period.
func (store *ExecutionStore) WriteCrossPieceRecord(ctx context.Context, piece execution.CrossPieceIdentity,
	period execution.EvaluationTime, record execution.CrossPieceRecord,
) error {
	key, err := CrossPieceRecordKeyV1(store.options.Prefix, piece, period)
	if err != nil {
		return err
	}
	target, err := store.options.Router.Route(piece.Plan.TenantID, piece.Plan.StrategyID)
	if err != nil {
		return err
	}
	value, err := json.Marshal(crossPieceRecordValue{Schema: crossPieceRecordSchema, Version: crossPieceSchemaVersion, CrossPieceRecord: record})
	if err != nil {
		return err
	}
	return target.Backend.SetMany(ctx, []BackendWrite{{Key: key, Value: value,
		TTL: time.Duration(execution.CrossPieceRecordPeriods*execution.RealtimePeriodSeconds) * time.Second}})
}

// ReadCrossPieceRecords reads each piece's record of a period, in the order asked: missing where a piece wrote none or
// it expired, unreadable where its schema or version is not this build's.
func (store *ExecutionStore) ReadCrossPieceRecords(ctx context.Context, pieces []execution.CrossPieceIdentity,
	period execution.EvaluationTime,
) ([]execution.CrossPieceRecordRead, error) {
	if len(pieces) == 0 {
		return nil, nil
	}
	keys := make([]string, len(pieces))
	for index, piece := range pieces {
		key, err := CrossPieceRecordKeyV1(store.options.Prefix, piece, period)
		if err != nil {
			return nil, err
		}
		if piece.Plan != pieces[0].Plan {
			return nil, errors.New("state: cross-piece records are read for one Plan's pieces")
		}
		keys[index] = key
	}
	target, err := store.options.Router.Route(pieces[0].Plan.TenantID, pieces[0].Plan.StrategyID)
	if err != nil {
		return nil, err
	}
	values, err := store.mget(ctx, target.Backend, StateReadCrossPieceRecords, keys)
	if err != nil {
		return nil, err
	}
	if len(values) != len(keys) {
		return nil, fmt.Errorf("state: %d cross-piece records read for %d keys", len(values), len(keys))
	}
	reads := make([]execution.CrossPieceRecordRead, len(values))
	for index, value := range values {
		if value == nil {
			reads[index] = execution.CrossPieceRecordRead{Status: execution.CrossPieceRecordMissing}
			continue
		}
		var stored crossPieceRecordValue
		if json.Unmarshal(value, &stored) != nil || stored.Schema != crossPieceRecordSchema || stored.Version != crossPieceSchemaVersion {
			reads[index] = execution.CrossPieceRecordRead{Status: execution.CrossPieceRecordUnreadable}
			continue
		}
		reads[index] = execution.CrossPieceRecordRead{Status: execution.CrossPieceRecordFound, Record: stored.CrossPieceRecord}
	}
	return reads, nil
}

// ApplyCrossPieceGroups puts groups into one of a piece's hashes and drops others, proving the header it read is the
// one the hash holds, so two writes of one piece never interleave: the second is refused, and its attempt retried.
// More than crossPieceGroupsChunk groups go in chunks, each proving the header the one before it wrote; a write that
// stops between two is its attempt's failure, and the attempt writes again what it put and dropped, which lands the
// same. The hash lives GenerationScopedFloor from its last write.
func (store *ExecutionStore) ApplyCrossPieceGroups(ctx context.Context, piece execution.CrossPieceIdentity,
	set execution.CrossPieceGroupSet, put map[string]execution.EvaluationTime, drop []string,
) error {
	if set == execution.CrossPieceReturned {
		return errors.New("state: a piece's returned hash is written by ApplyCrossPieceReturned")
	}
	if len(put) == 0 && len(drop) == 0 {
		return nil
	}
	if _, named := put[crossPieceHeaderField]; named || slices.Contains(drop, crossPieceHeaderField) {
		return fmt.Errorf("state: cross-piece group %q is the %s hash's header", crossPieceHeaderField, set)
	}
	for _, group := range drop {
		if _, both := put[group]; both {
			return fmt.Errorf("state: cross-piece group %q both put and dropped", group)
		}
	}
	key, backend, err := store.crossPieceGroupsBackend(piece, set)
	if err != nil {
		return err
	}
	fields := make([]HashField, 0, len(put))
	for group, period := range put {
		fields = append(fields, HashField{Name: group, Value: []byte(strconv.FormatInt(int64(period), 10))})
	}
	return applyCrossPieceHash(ctx, backend, key, crossPieceGroupsSchema, fields, drop, GenerationScopedFloor)
}

// applyCrossPieceHash sets fields of one of the cross-piece hashes and deletes drop, proving the header it read is the
// one the hash holds, so two writes never interleave: the second is refused, and its attempt retried. More than
// crossPieceGroupsChunk changes go in chunks, each proving the header the one before it wrote; a write that stops
// between two is its attempt's failure, and the attempt writes again what it put and dropped, which lands the same.
// The hash lives ttl from its last write.
func applyCrossPieceHash(ctx context.Context, backend NoDataHashBackend, key, schema string, fields []HashField, drop []string,
	ttl time.Duration,
) error {
	current, err := backend.ReadHashField(ctx, key, crossPieceHeaderField)
	if err != nil {
		return err
	}
	header := crossPieceGroupsHeader{Schema: schema, Version: crossPieceSchemaVersion}
	if current != nil {
		var read crossPieceGroupsHeader
		if json.Unmarshal(current, &read) != nil || read.Schema != schema || read.Version != crossPieceSchemaVersion {
			return fmt.Errorf("state: cross-piece hash %s is not one this build writes", key)
		}
		header.Revision = read.Revision
	}
	sort.Slice(fields, func(left, right int) bool { return fields[left].Name < fields[right].Name })
	dropped := append([]string(nil), drop...)
	sort.Strings(dropped)
	expected := current
	for len(fields) > 0 || len(dropped) > 0 {
		chunk := HashDeltaWrite{Key: key, HeaderField: crossPieceHeaderField, ExpectedMissing: expected == nil, TTL: ttl}
		if expected != nil {
			chunk.ExpectedDigest = HeaderDigest(expected)
		}
		take := min(len(fields), crossPieceGroupsChunk)
		chunk.Set, fields = fields[:take], fields[take:]
		take = min(len(dropped), crossPieceGroupsChunk-len(chunk.Set))
		chunk.Del, dropped = dropped[:take], dropped[take:]
		header.Revision++
		if chunk.Header, err = json.Marshal(header); err != nil {
			return err
		}
		outcome, err := backend.ApplyHashDelta(ctx, chunk)
		if err != nil {
			return err
		}
		if outcome.Status != HashDeltaApplied {
			return fmt.Errorf("state: cross-piece hash %s changed under the write (%s)", key, outcome.Status)
		}
		expected = chunk.Header
	}
	return nil
}

// crossPieceScanCount is how many fields a read of a split's hash asks for a command (HSCAN COUNT): a candidates or
// taken-over hash may hold every group of a piece's memory, a hundred thousand, and one HGETALL of that holds Redis for
// tens of milliseconds (016 B9 section 6.1, item 3, point 12).
const crossPieceScanCount = 1000

// scanCrossPieceHash reads a split's hash whole, a page a command. A field met twice - HSCAN may return one again while
// the hash rehashes - is the same field. A field written between pages is read or not, as a read before or after that
// write would be: one added is a candidate more to judge, one removed a group present, judged or past its horizon.
func scanCrossPieceHash(ctx context.Context, backend NoDataHashBackend, key string) (map[string][]byte, error) {
	fields := map[string][]byte{}
	for cursor := uint64(0); ; {
		page, next, err := backend.ScanHashPage(ctx, key, cursor, crossPieceScanCount)
		if err != nil {
			return nil, err
		}
		for _, field := range page {
			fields[field.Name] = field.Value
		}
		if next == 0 {
			return fields, nil
		}
		cursor = next
	}
}

// ReadCrossPieceGroups reads one of a piece's hashes whole, a page a command: each group with its period.
func (store *ExecutionStore) ReadCrossPieceGroups(ctx context.Context, piece execution.CrossPieceIdentity,
	set execution.CrossPieceGroupSet,
) (map[string]execution.EvaluationTime, error) {
	if set == execution.CrossPieceReturned {
		return nil, errors.New("state: a piece's returned hash is read by ReadCrossPieceReturned")
	}
	key, backend, err := store.crossPieceGroupsBackend(piece, set)
	if err != nil {
		return nil, err
	}
	fields, err := scanCrossPieceHash(ctx, backend, key)
	if err != nil {
		return nil, err
	}
	groups := make(map[string]execution.EvaluationTime, len(fields))
	for name, value := range fields {
		if name == crossPieceHeaderField {
			var header crossPieceGroupsHeader
			if json.Unmarshal(value, &header) != nil || header.Schema != crossPieceGroupsSchema || header.Version != crossPieceSchemaVersion {
				return nil, fmt.Errorf("%w: %s hash %s's header %q", execution.ErrCrossPieceGroupsUnreadable, set, key, value)
			}
			continue
		}
		period, err := strconv.ParseInt(string(value), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: %s hash %s holds %q for a group's period", execution.ErrCrossPieceGroupsUnreadable, set, key,
				value)
		}
		groups[name] = execution.EvaluationTime(period)
	}
	return groups, nil
}

// ApplyCrossPieceReturned puts groups into a piece's returned hash and drops others, each entry its return and the
// last sighting before it, "<return>:<last sighting before>", under a header of the returned hash's own schema.
func (store *ExecutionStore) ApplyCrossPieceReturned(ctx context.Context, piece execution.CrossPieceIdentity,
	put map[string]execution.CrossPieceReturn, drop []string,
) error {
	if len(put) == 0 && len(drop) == 0 {
		return nil
	}
	if _, named := put[crossPieceHeaderField]; named || slices.Contains(drop, crossPieceHeaderField) {
		return fmt.Errorf("state: cross-piece group %q is the returned hash's header", crossPieceHeaderField)
	}
	fields := make([]HashField, 0, len(put))
	for group, back := range put {
		if slices.Contains(drop, group) {
			return fmt.Errorf("state: cross-piece group %q both put and dropped", group)
		}
		if back.At <= 0 || back.Since < 0 || back.Since >= back.At {
			return fmt.Errorf("state: cross-piece group %q returned at %d after %d", group, back.At, back.Since)
		}
		fields = append(fields, HashField{Name: group, Value: []byte(formatCrossPieceReturn(back))})
	}
	key, backend, err := store.crossPieceGroupsBackend(piece, execution.CrossPieceReturned)
	if err != nil {
		return err
	}
	return applyCrossPieceHash(ctx, backend, key, crossPieceReturnedSchema, fields, drop, GenerationScopedFloor)
}

// ReadCrossPieceReturned reads a piece's returned hash whole, a page a command. A header of another schema, or an entry
// that is not a return and the last sighting before it, is execution.ErrCrossPieceGroupsUnreadable: refused by name,
// not read some other way.
func (store *ExecutionStore) ReadCrossPieceReturned(ctx context.Context, piece execution.CrossPieceIdentity,
) (map[string]execution.CrossPieceReturn, error) {
	key, backend, err := store.crossPieceGroupsBackend(piece, execution.CrossPieceReturned)
	if err != nil {
		return nil, err
	}
	fields, err := scanCrossPieceHash(ctx, backend, key)
	if err != nil {
		return nil, err
	}
	returned := make(map[string]execution.CrossPieceReturn, len(fields))
	for name, value := range fields {
		if name == crossPieceHeaderField {
			var header crossPieceGroupsHeader
			if json.Unmarshal(value, &header) != nil || header.Schema != crossPieceReturnedSchema ||
				header.Version != crossPieceSchemaVersion {
				return nil, fmt.Errorf("%w: returned hash %s's header %q", execution.ErrCrossPieceGroupsUnreadable, key, value)
			}
			continue
		}
		back, read := parseCrossPieceReturn(value)
		if !read {
			return nil, fmt.Errorf("%w: returned hash %s holds %q for a group, not <return>:<last sighting before>",
				execution.ErrCrossPieceGroupsUnreadable, key, value)
		}
		returned[name] = back
	}
	return returned, nil
}

func formatCrossPieceReturn(back execution.CrossPieceReturn) string {
	return strconv.FormatInt(int64(back.At), 10) + ":" + strconv.FormatInt(int64(back.Since), 10)
}

// parseCrossPieceReturn reads an entry of the returned hash: a return and the last sighting before it, the one after
// the other and positive, the sighting zero for a group new to the piece.
func parseCrossPieceReturn(value []byte) (execution.CrossPieceReturn, bool) {
	at, since, found := strings.Cut(string(value), ":")
	if !found {
		return execution.CrossPieceReturn{}, false
	}
	atValue, atErr := strconv.ParseInt(at, 10, 64)
	sinceValue, sinceErr := strconv.ParseInt(since, 10, 64)
	if atErr != nil || sinceErr != nil || atValue <= 0 || sinceValue < 0 || sinceValue >= atValue {
		return execution.CrossPieceReturn{}, false
	}
	return execution.CrossPieceReturn{At: execution.EvaluationTime(atValue), Since: execution.EvaluationTime(sinceValue)}, true
}

func (store *ExecutionStore) crossPieceGroupsBackend(piece execution.CrossPieceIdentity, set execution.CrossPieceGroupSet,
) (string, NoDataHashBackend, error) {
	key, err := CrossPieceGroupsKeyV1(store.options.Prefix, piece, set)
	if err != nil {
		return "", nil, err
	}
	target, err := store.options.Router.Route(piece.Plan.TenantID, piece.Plan.StrategyID)
	if err != nil {
		return "", nil, err
	}
	backend, ok := target.Backend.(NoDataHashBackend)
	if !ok {
		return "", nil, fmt.Errorf("state: backend %s holds no hashes", target.Name)
	}
	return key, backend, nil
}

// CrossPieceConfirmationKeyV1 names the confirmed watermark of piece's split: its piece 0's key.
func CrossPieceConfirmationKeyV1(prefix string, piece execution.CrossPieceIdentity) (string, error) {
	if err := crossPieceValid(prefix, piece); err != nil {
		return "", err
	}
	first := piece.Pieces()[0]
	return executionKey(prefix, crossPieceConfirmedKind, first.Plan, first.StateGeneration, first.Shard.MatcherDigest), nil
}

// crossPieceConfirmationValue is a split's watermark as stored.
type crossPieceConfirmationValue struct {
	Schema  string `json:"schema"`
	Version int    `json:"version"`
	execution.CrossPieceConfirmation
}

// WriteCrossPieceConfirmation writes the watermark of piece's split, which only its piece 0 writes; it lives
// GenerationScopedFloor from the write, as the pieces' hashes do.
func (store *ExecutionStore) WriteCrossPieceConfirmation(ctx context.Context, piece execution.CrossPieceIdentity,
	confirmation execution.CrossPieceConfirmation,
) error {
	key, err := CrossPieceConfirmationKeyV1(store.options.Prefix, piece)
	if err != nil {
		return err
	}
	if piece.Shard.Index != 0 {
		return fmt.Errorf("state: piece %d of %d writes no confirmed watermark: piece 0 does", piece.Shard.Index, piece.Shard.Count)
	}
	target, err := store.options.Router.Route(piece.Plan.TenantID, piece.Plan.StrategyID)
	if err != nil {
		return err
	}
	value, err := json.Marshal(crossPieceConfirmationValue{Schema: crossPieceConfirmedSchema, Version: crossPieceSchemaVersion,
		CrossPieceConfirmation: confirmation})
	if err != nil {
		return err
	}
	return target.Backend.SetMany(ctx, []BackendWrite{{Key: key, Value: value, TTL: GenerationScopedFloor}})
}

// ReadCrossPieceConfirmations reads the watermark of each piece's split, in the order asked, one MGET a storage
// target: missing where piece 0 wrote none for the split or it expired, unreadable where its schema or version is not
// this build's.
func (store *ExecutionStore) ReadCrossPieceConfirmations(ctx context.Context, pieces []execution.CrossPieceIdentity,
) ([]execution.CrossPieceConfirmationRead, error) {
	type routed struct {
		backend Backend
		keys    []string
		at      []int
	}
	var order []string
	targets := map[string]*routed{}
	for index, piece := range pieces {
		key, err := CrossPieceConfirmationKeyV1(store.options.Prefix, piece)
		if err != nil {
			return nil, err
		}
		target, err := store.options.Router.Route(piece.Plan.TenantID, piece.Plan.StrategyID)
		if err != nil {
			return nil, err
		}
		batch, seen := targets[target.Name]
		if !seen {
			batch = &routed{backend: target.Backend}
			targets[target.Name] = batch
			order = append(order, target.Name)
		}
		batch.keys, batch.at = append(batch.keys, key), append(batch.at, index)
	}
	reads := make([]execution.CrossPieceConfirmationRead, len(pieces))
	for _, name := range order {
		batch := targets[name]
		values, err := store.mget(ctx, batch.backend, StateReadCrossPieceConfirmations, batch.keys)
		if err != nil {
			return nil, err
		}
		if len(values) != len(batch.keys) {
			return nil, fmt.Errorf("state: %d confirmed watermarks read for %d keys", len(values), len(batch.keys))
		}
		for position, value := range values {
			read := execution.CrossPieceConfirmationRead{Status: execution.CrossPieceRecordMissing}
			if value != nil {
				var stored crossPieceConfirmationValue
				if json.Unmarshal(value, &stored) != nil || stored.Schema != crossPieceConfirmedSchema ||
					stored.Version != crossPieceSchemaVersion {
					read.Status = execution.CrossPieceRecordUnreadable
				} else {
					read = execution.CrossPieceConfirmationRead{Status: execution.CrossPieceRecordFound,
						Confirmation: stored.CrossPieceConfirmation}
				}
			}
			reads[batch.at[position]] = read
		}
	}
	return reads, nil
}

// CrossPieceJudgedKeyV1 names piece 0's record of the groups it took over in a split Plan's generation.
func CrossPieceJudgedKeyV1(prefix string, identity execution.CrossPieceJudgedIdentity) (string, error) {
	if err := validatePlanIdentity(prefix, identity.Plan, identity.StateGeneration); err != nil {
		return "", err
	}
	return executionKey(prefix, crossPieceJudgedKind, identity.Plan, identity.StateGeneration, ""), nil
}

// ApplyCrossPieceJudged puts groups into piece 0's record of the groups it took over and drops others, each group's
// three periods as text, in chunks as the pieces' hashes are written. It lives what the Plan's no-data memory a write
// gives lives (retention), so the two expire together when the generation changes: nobody reads the old one any more,
// and nothing renews it.
func (store *ExecutionStore) ApplyCrossPieceJudged(ctx context.Context, identity execution.CrossPieceJudgedIdentity,
	retention execution.GenerationRetention, put map[string]execution.CrossPieceJudgedGroup, drop []string,
) error {
	if len(put) == 0 && len(drop) == 0 {
		return nil
	}
	if _, named := put[crossPieceHeaderField]; named || slices.Contains(drop, crossPieceHeaderField) {
		return fmt.Errorf("state: judged group %q is the hash's header", crossPieceHeaderField)
	}
	for _, group := range drop {
		if _, both := put[group]; both {
			return fmt.Errorf("state: judged group %q both put and dropped", group)
		}
	}
	key, err := CrossPieceJudgedKeyV1(store.options.Prefix, identity)
	if err != nil {
		return err
	}
	backend, target, err := store.crossPieceHashBackend(identity.Plan)
	if err != nil {
		return err
	}
	ttl, err := generationWriteTTL(retention, identity.Plan, store.options.RestartMargin, store.options.MinTTL,
		store.options.MaxTTL, store.options.ReadHoldBound)
	if err != nil {
		return fmt.Errorf("state: judged groups of %s on %s: %w", identity.Plan.StrategyID, target, err)
	}
	fields := make([]HashField, 0, len(put))
	for group, judged := range put {
		fields = append(fields, HashField{Name: group, Value: []byte(strconv.FormatInt(judged.FirstAbsent, 10) + "," +
			strconv.FormatInt(judged.LastSeen, 10) + "," + strconv.FormatInt(judged.SuppressedAt, 10))})
	}
	return applyCrossPieceHash(ctx, backend, key, crossPieceJudgedSchema, fields, drop, ttl)
}

// ReadCrossPieceJudged reads piece 0's record of the groups it took over whole, and renews it for retention through
// the renewal gate as a read no-data memory is: a record whose groups stay absent writes nothing for as long as they do.
// A renewal that fails leaves the read standing, as the memory's does.
func (store *ExecutionStore) ReadCrossPieceJudged(ctx context.Context, identity execution.CrossPieceJudgedIdentity,
	retention []execution.StateRetentionRequirement,
) (map[string]execution.CrossPieceJudgedGroup, error) {
	key, err := CrossPieceJudgedKeyV1(store.options.Prefix, identity)
	if err != nil {
		return nil, err
	}
	backend, _, err := store.crossPieceHashBackend(identity.Plan)
	if err != nil {
		return nil, err
	}
	fields, err := scanCrossPieceHash(ctx, backend, key)
	if err != nil {
		return nil, err
	}
	groups := make(map[string]execution.CrossPieceJudgedGroup, len(fields))
	for name, value := range fields {
		if name == crossPieceHeaderField {
			var header crossPieceGroupsHeader
			if json.Unmarshal(value, &header) != nil || header.Schema != crossPieceJudgedSchema || header.Version != crossPieceSchemaVersion {
				return nil, fmt.Errorf("state: judged hash %s is not one this build reads", key)
			}
			continue
		}
		periods := strings.Split(string(value), ",")
		var parsed [3]int64
		if len(periods) != len(parsed) {
			return nil, fmt.Errorf("state: judged hash %s holds %q for a group", key, value)
		}
		for index, period := range periods {
			if parsed[index], err = strconv.ParseInt(period, 10, 64); err != nil {
				return nil, fmt.Errorf("state: judged hash %s holds %q for a group", key, value)
			}
		}
		groups[name] = execution.CrossPieceJudgedGroup{FirstAbsent: parsed[0], LastSeen: parsed[1], SuppressedAt: parsed[2]}
	}
	if len(fields) > 0 {
		target, err := store.options.Router.Route(identity.Plan.TenantID, identity.Plan.StrategyID)
		if err == nil {
			_, _ = RenewGenerationKeyReporting(ctx, target, key, retention, store.options.RestartMargin, store.options.MinTTL,
				store.options.MaxTTL, store.renewals, store.options.ReadHoldBound)
		}
	}
	return groups, nil
}

func (store *ExecutionStore) crossPieceHashBackend(plan execution.PlanIdentity) (NoDataHashBackend, string, error) {
	target, err := store.options.Router.Route(plan.TenantID, plan.StrategyID)
	if err != nil {
		return nil, "", err
	}
	backend, ok := target.Backend.(NoDataHashBackend)
	if !ok {
		return nil, "", fmt.Errorf("state: backend %s holds no hashes", target.Name)
	}
	return backend, target.Name, nil
}

// ClearCrossPieceSplit clears what a split kept of its groups spanning pieces once its Plan is joined back unsplit
// (016 B9 section 6.1, item 3, point 4): left, a later split of the generation would take a group over again from a
// taken-over entry of long ago. Each piece's candidates and returned hashes and the taken-over hash go a page a
// command, as one DEL of a hundred thousand fields frees them at once; the split's watermark, one small key, by DEL.
// The records and roster accounts are a period's each and outlive it by CrossPieceRecordPeriods; no later split reads
// them. A piece not of identity's Plan and generation, or not a series hash piece, is refused.
func (store *ExecutionStore) ClearCrossPieceSplit(ctx context.Context, identity execution.CrossPieceJudgedIdentity,
	pieces []execution.CrossPieceIdentity,
) error {
	judged, err := CrossPieceJudgedKeyV1(store.options.Prefix, identity)
	if err != nil {
		return err
	}
	hashes := []string{judged}
	for _, piece := range pieces {
		if piece.Plan != identity.Plan || piece.StateGeneration != identity.StateGeneration {
			return fmt.Errorf("state: piece %d of %d is not of the split being cleared", piece.Shard.Index, piece.Shard.Count)
		}
		for _, set := range []execution.CrossPieceGroupSet{execution.CrossPieceCandidates, execution.CrossPieceReturned} {
			key, err := CrossPieceGroupsKeyV1(store.options.Prefix, piece, set)
			if err != nil {
				return err
			}
			hashes = append(hashes, key)
		}
	}
	backend, name, err := store.crossPieceHashBackend(identity.Plan)
	if err != nil {
		return err
	}
	clearing, ok := backend.(NoDataMergeBackend)
	if !ok {
		return fmt.Errorf("state: backend %s cannot clear a hash a page at a time", name)
	}
	for _, key := range hashes {
		if err := clearHashInPages(ctx, clearing, key, crossPieceScanCount); err != nil {
			return err
		}
	}
	if len(pieces) == 0 {
		return nil
	}
	confirmed, err := CrossPieceConfirmationKeyV1(store.options.Prefix, pieces[0])
	if err != nil {
		return err
	}
	return clearing.RemoveKeys(ctx, []string{confirmed})
}

// CrossPieceRosterKeyV1 names a piece's roster account of the period starting at period.
func CrossPieceRosterKeyV1(prefix string, piece execution.CrossPieceIdentity, period execution.EvaluationTime) (string, error) {
	if err := crossPieceValid(prefix, piece); err != nil {
		return "", err
	}
	return executionKey(prefix, crossPieceRosterKind, piece.Plan, piece.StateGeneration, piece.Shard.MatcherDigest) + ":" +
		strconv.FormatInt(int64(period), 10), nil
}

// crossPieceRosterValue is a piece's roster account as stored.
type crossPieceRosterValue struct {
	Schema  string `json:"schema"`
	Version int    `json:"version"`
	execution.CrossPieceRoster
}

// WriteCrossPieceRoster writes a piece's account of a period against its target roster, kept as its record of the
// period is: the periods piece 0 may still read it in.
func (store *ExecutionStore) WriteCrossPieceRoster(ctx context.Context, piece execution.CrossPieceIdentity,
	period execution.EvaluationTime, roster execution.CrossPieceRoster,
) error {
	key, err := CrossPieceRosterKeyV1(store.options.Prefix, piece, period)
	if err != nil {
		return err
	}
	target, err := store.options.Router.Route(piece.Plan.TenantID, piece.Plan.StrategyID)
	if err != nil {
		return err
	}
	value, err := json.Marshal(crossPieceRosterValue{Schema: crossPieceRosterSchema, Version: crossPieceSchemaVersion, CrossPieceRoster: roster})
	if err != nil {
		return err
	}
	return target.Backend.SetMany(ctx, []BackendWrite{{Key: key, Value: value,
		TTL: time.Duration(execution.CrossPieceRecordPeriods*execution.RealtimePeriodSeconds) * time.Second}})
}

// ReadCrossPieceRosters reads each piece's roster account of a period, in the order asked, one MGET: missing where a
// piece wrote none of the period or it expired, unreadable where its schema or version is not this build's.
func (store *ExecutionStore) ReadCrossPieceRosters(ctx context.Context, pieces []execution.CrossPieceIdentity,
	period execution.EvaluationTime,
) ([]execution.CrossPieceRosterRead, error) {
	if len(pieces) == 0 {
		return nil, nil
	}
	keys := make([]string, len(pieces))
	for index, piece := range pieces {
		key, err := CrossPieceRosterKeyV1(store.options.Prefix, piece, period)
		if err != nil {
			return nil, err
		}
		if piece.Plan != pieces[0].Plan {
			return nil, errors.New("state: cross-piece rosters are read for one Plan's pieces")
		}
		keys[index] = key
	}
	target, err := store.options.Router.Route(pieces[0].Plan.TenantID, pieces[0].Plan.StrategyID)
	if err != nil {
		return nil, err
	}
	values, err := store.mget(ctx, target.Backend, StateReadCrossPieceRosters, keys)
	if err != nil {
		return nil, err
	}
	if len(values) != len(keys) {
		return nil, fmt.Errorf("state: %d cross-piece rosters read for %d keys", len(values), len(keys))
	}
	reads := make([]execution.CrossPieceRosterRead, len(values))
	for index, value := range values {
		if value == nil {
			reads[index] = execution.CrossPieceRosterRead{Status: execution.CrossPieceRecordMissing}
			continue
		}
		var stored crossPieceRosterValue
		if json.Unmarshal(value, &stored) != nil || stored.Schema != crossPieceRosterSchema || stored.Version != crossPieceSchemaVersion {
			reads[index] = execution.CrossPieceRosterRead{Status: execution.CrossPieceRecordUnreadable}
			continue
		}
		reads[index] = execution.CrossPieceRosterRead{Status: execution.CrossPieceRecordFound, Roster: stored.CrossPieceRoster}
	}
	return reads, nil
}

// Select the first offered high per fingerprint and window. A response
// lost in transit reselects the same ID. Flags are per piece, not per
// runner. One Redis key on the strategy's own state target.
const selectAlertsScript = `
local k=KEYS[1]
local r={}
if ARGV[1]~='' and redis.call('HSETNX',k,ARGV[1],'1')==1 then
 redis.call('HINCRBY',k,'count',1)
end
for i=4,#ARGV,3 do
 local fp,id,source=ARGV[i],ARGV[i+1],tonumber(ARGV[i+2])
 local field='h'..fp
 if source==0 and id~='' then redis.call('HSETNX',k,field,id) end
 local choice=redis.call('HGET',k,field) or ''
 if source>0 and choice==id and id~='' then redis.call('HSET',k,'a'..fp,ARGV[i+2]) end
 if source<0 then choice=redis.call('HGET',k,'a'..fp) or '' end
 r[#r+1]=choice
end
redis.call('EXPIRE',k,ARGV[2])
local count=tonumber(redis.call('HGET',k,'count')) or 0
for p in string.gmatch(ARGV[3],'%d+') do
 if redis.call('HEXISTS',k,'p'..p)==0 then count=count+1 end
end
r[#r+1]=tostring(count)
return r`

func (store *ExecutionStore) SelectAlerts(ctx context.Context, w execution.AlertWindow, offers []execution.AlertChoice, seal bool) ([]string, bool, error) {
	if err := (execution.CrossPieceIdentity{Plan: w.Plan, StateGeneration: execution.StateGeneration(w.Compatibility), Shard: w.Shard}).Validate(); err != nil {
		return nil, false, err
	}
	target, err := store.options.Router.Route(w.Plan.TenantID, w.Plan.StrategyID)
	if err != nil {
		return nil, false, err
	}
	backend, ok := target.Backend.(*RedisBackend)
	if !ok {
		return nil, false, errors.New("alarmd: no alert window backend")
	}
	key := executionKey(store.options.Prefix, "realtime_alert", w.Plan, execution.StateGeneration(w.Compatibility), "") + fmt.Sprintf(":%s:%d:%d", w.Shard.Dimension, w.Shard.Count, w.At)
	marker := ""
	if seal {
		marker = "p" + strconv.Itoa(w.Shard.Index)
	}
	var out []string
	complete := true
	for {
		n := min(len(offers), 512)
		args := []any{marker, 600, w.Passed}
		for _, offer := range offers[:n] {
			at := offer.AcknowledgeAt
			if offer.ReadACK {
				at = -1
			}
			args = append(args, offer.Fingerprint, offer.HighID, at)
		}
		reply, err := backend.client.Eval(ctx, selectAlertsScript, []string{key}, args...).StringSlice()
		if err != nil {
			return nil, false, err
		}
		if len(reply) != n+1 {
			return nil, false, errors.New("alarmd: invalid alert window answer")
		}
		// A peer may offer its last high and seal between batches. A later
		// seal cannot certify a miss read before that high arrived.
		complete = complete && reply[n] == strconv.Itoa(w.Shard.Count)
		out = append(out, reply[:n]...)
		offers = offers[n:]
		if len(offers) == 0 {
			return out, complete, nil
		}
	}
}
