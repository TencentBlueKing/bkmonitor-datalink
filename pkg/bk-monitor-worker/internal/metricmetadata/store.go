// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package metricmetadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const (
	sqlBatchSize         = 1000
	maxCommitScopesPerTx = 200
)

var (
	errConflict     = errors.New("metadata state changed during transaction")
	errValueMissing = errors.New("referenced report value missing during commit")
)

// MetricRoute holds the minimal metadata_timeseriesgroup routing fields for one DataID.
type MetricRoute struct {
	GroupID  uint
	TenantID string
	BizID    int
	Enabled  bool
}

// ApplyStats summarizes one group Apply() outcome for metrics and logging.
type ApplyStats struct {
	Applied int
	Cached  int
	Dropped map[string]int
}

type scopeState struct {
	id       int64
	version  int
	ids      []uint32 // sorted ascending, unique
	lastSeen time.Time
}

// groupCache holds the single in-memory cache per business group.
type groupCache struct {
	mu               sync.Mutex
	scopes           map[string]*scopeState       // scope_hash -> scope
	valueIDs         map[string]map[string]uint32 // field_name -> fingerprint -> valueID
	idToField        map[uint32]string            // valueID -> field_name
	loadedFields     map[string]struct{}          // field_names already loaded from DB
	allFieldsLoaded  bool                         // true when all report values for this group are loaded
	scopesLoaded     bool
	scopeTotal       int
	valueCountLoaded bool
	valueTotal       int

	// Managed under MetricMetaSvc.mu for TTL and LRU eviction.
	expiresAt time.Time
	lastUsed  time.Time
}

func newGroupCache() *groupCache {
	return &groupCache{
		scopes:       make(map[string]*scopeState),
		valueIDs:     make(map[string]map[string]uint32),
		idToField:    make(map[uint32]string),
		loadedFields: make(map[string]struct{}),
	}
}

func (c *groupCache) putValue(field, fp string, id uint32) {
	if c.valueIDs[field] == nil {
		c.valueIDs[field] = make(map[string]uint32)
	}
	c.valueIDs[field][fp] = id
	c.idToField[id] = field
}

func (c *groupCache) deleteValue(id uint32) {
	field, ok := c.idToField[id]
	if !ok {
		return
	}
	delete(c.idToField, id)
	if fps := c.valueIDs[field]; fps != nil {
		for fp, vid := range fps {
			if vid == id {
				delete(fps, fp)
				break
			}
		}
		if len(fps) == 0 {
			delete(c.valueIDs, field)
		}
	}
	if c.valueCountLoaded && c.valueTotal > 0 {
		c.valueTotal--
	}
}

func (st *scopeState) hasID(vid uint32) bool {
	_, found := slices.BinarySearch(st.ids, vid)
	return found
}

// idOf finds the current valueID for fieldName in st.ids using O(candidates * log N) binary search.
func idOfInSorted(ids []uint32, c *groupCache, fieldName string) uint32 {
	for _, cand := range c.valueIDs[fieldName] {
		if _, found := slices.BinarySearch(ids, cand); found {
			return cand
		}
	}
	return 0
}

type valueKey struct {
	field string
	fp    string
}

type scopePlan struct {
	scopeHash   string
	scopeInfo   ReportRecord
	baseID      int64
	baseVersion int
	baseLast    time.Time
	baseIDs     []uint32
	updates     map[string]uint32 // field_name -> target valueID
	changed     bool
	touch       bool
}

// MetricMetaSvc implements PLAN.md's Apply, ExpireGroup and Purge against MySQL
// with a single per-group in-memory cache.
type MetricMetaSvc struct {
	db              *sql.DB
	timeout         time.Duration
	maxReportScopes int
	maxReportValues int
	maxCachedGroups int
	cacheTTL        time.Duration
	touchInterval   time.Duration
	now             func() time.Time

	mu     sync.Mutex
	caches map[uint]*groupCache
}

// NewMetricMetaSvc constructs a MetricMetaSvc backed by a caller-owned MySQL pool.
func NewMetricMetaSvc(db *sql.DB, opts Options) *MetricMetaSvc {
	return &MetricMetaSvc{
		db:              db,
		timeout:         opts.DBTimeout,
		maxReportScopes: opts.MaxReportScopesPerGroup,
		maxReportValues: opts.MaxReportValuesPerGroup,
		maxCachedGroups: opts.MaxCachedGroups,
		cacheTTL:        opts.CacheTTL,
		touchInterval:   opts.TouchInterval,
		now:             time.Now,
		caches:          make(map[uint]*groupCache),
	}
}

// ResetCache clears all cached group snapshots (e.g. on consumer group rebalance).
func (s *MetricMetaSvc) ResetCache() {
	s.mu.Lock()
	s.caches = make(map[uint]*groupCache)
	s.mu.Unlock()
}

// InvalidateGroup drops the cached snapshot for one group.
func (s *MetricMetaSvc) InvalidateGroup(groupID uint) {
	s.mu.Lock()
	delete(s.caches, groupID)
	s.mu.Unlock()
}

func jitteredCacheTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return 0
	}
	// Apply [90%, 100%] jitter so groups never exceed configured TTL while avoiding synchronized expiry.
	spread := int64(ttl) / 10
	if spread <= 0 {
		return ttl
	}
	return time.Duration(int64(ttl) - rand.Int64N(spread+1))
}

func (s *MetricMetaSvc) cacheOf(groupID uint) *groupCache {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.caches[groupID]
	if c != nil && s.cacheTTL > 0 && !now.Before(c.expiresAt) {
		delete(s.caches, groupID)
		c = nil
	}
	if c == nil {
		if s.maxCachedGroups > 0 && len(s.caches) >= s.maxCachedGroups {
			var oldestGID uint
			var oldestTime time.Time
			first := true
			for gid, entry := range s.caches {
				if first || entry.lastUsed.Before(oldestTime) {
					oldestGID = gid
					oldestTime = entry.lastUsed
					first = false
				}
			}
			if !first {
				delete(s.caches, oldestGID)
			}
		}
		c = newGroupCache()
		if s.cacheTTL > 0 {
			c.expiresAt = now.Add(jitteredCacheTTL(s.cacheTTL))
		}
		c.lastUsed = now
		s.caches[groupID] = c
		return c
	}
	c.lastUsed = now
	return c
}

func (s *MetricMetaSvc) isCacheCurrent(groupID uint, c *groupCache) bool {
	s.mu.Lock()
	current := s.caches[groupID] == c
	s.mu.Unlock()
	return current
}

// CheckSchema verifies that both metadata report tables exist.
func (s *MetricMetaSvc) CheckSchema(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	for _, q := range []string{
		`SELECT id,group_id,field_name,fingerprint,original_name,original_type,metric_type,meta,scope_count FROM metadata_timeseriesreportvalue LIMIT 0`,
		`SELECT id,group_id,scope_hash,scope_type,labels,raw_scope,report_value_ids,value_count,last_seen,version FROM metadata_timeseriesreportscope LIMIT 0`,
	} {
		rows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			return fmt.Errorf("metric metadata schema is unavailable; apply Metadata migrations first: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	return nil
}

// LoadMetricRoutes reads enabled DataID -> group routes and their enable_metric_metadata switch.
func (s *MetricMetaSvc) LoadMetricRoutes(ctx context.Context) (map[uint]MetricRoute, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT g.bk_data_id,g.time_series_group_id,g.bk_tenant_id,g.bk_biz_id,COALESCE(o.value,'')
	FROM metadata_timeseriesgroup g
	LEFT JOIN metadata_resulttableoption o
	  ON o.table_id=g.table_id AND o.bk_tenant_id=g.bk_tenant_id AND o.name=?
	WHERE g.is_enable=1 AND g.is_delete=0`, models.OptionEnableMetricMetadata)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			logger.Warnf("metric metadata route rows close failed err=%v", closeErr)
		}
	}()

	routes := make(map[uint]MetricRoute)
	for rows.Next() {
		var dataID uint
		var route MetricRoute
		var tenantID sql.NullString
		var optVal string
		if err := rows.Scan(&dataID, &route.GroupID, &tenantID, &route.BizID, &optVal); err != nil {
			return nil, err
		}
		route.TenantID = tenantID.String
		optVal = strings.TrimSpace(optVal)
		route.Enabled = strings.EqualFold(optVal, "true") || optVal == "1"
		if old, ok := routes[dataID]; ok && old.GroupID != route.GroupID {
			return nil, fmt.Errorf("ambiguous metadata route for dataid %d", dataID)
		}
		routes[dataID] = route
	}
	return routes, rows.Err()
}

// Apply persists one business group's batch using groupCache so cache hits perform zero DB reads.
func (s *MetricMetaSvc) Apply(ctx context.Context, groupID uint, records []ReportRecord, now time.Time) (ApplyStats, error) {
	started := time.Now()
	defer func() {
		metrics.MetricMetaApplySeconds.Observe(time.Since(started).Seconds())
	}()

	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	deduped, stale := keepLast(records)
	if len(deduped) == 0 {
		return ApplyStats{}, nil
	}

	for attempt := 0; attempt < 3; attempt++ {
		stats, err := s.applyOnce(ctx, groupID, deduped, now)
		if err == nil {
			if stale > 0 {
				if stats.Dropped == nil {
					stats.Dropped = make(map[string]int)
				}
				stats.Dropped["stale_timestamp"] += stale
			}
			return stats, nil
		}
		if ctx.Err() != nil {
			s.InvalidateGroup(groupID)
			metrics.MetricMetaDBErrorsTotal.WithLabelValues("apply", mysqlErrorCode(ctx.Err())).Inc()
			return ApplyStats{}, fmt.Errorf("apply metric metadata group=%d: %w", groupID, ctx.Err())
		}
		retryReason, retryable := classifyRetryError(err)
		if !retryable || attempt == 2 {
			s.InvalidateGroup(groupID)
			metrics.MetricMetaDBErrorsTotal.WithLabelValues("apply", mysqlErrorCode(err)).Inc()
			return ApplyStats{}, fmt.Errorf("apply metric metadata group=%d: %w", groupID, err)
		}
		metrics.MetricMetaRetriesTotal.WithLabelValues(retryReason).Inc()
		logger.Debugf("metric metadata apply retrying group_id=%d attempt=%d reason=%s err=%v", groupID, attempt+1, retryReason, err)
		s.InvalidateGroup(groupID)
	}
	return ApplyStats{}, errConflict
}

func (s *MetricMetaSvc) applyOnce(ctx context.Context, groupID uint, records []ReportRecord, now time.Time) (ApplyStats, error) {
	stats := ApplyStats{Dropped: make(map[string]int)}
	c := s.cacheOf(groupID)
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := s.loadCache(ctx, c, groupID, records); err != nil {
		return stats, err
	}
	if err := s.insertMissingValues(ctx, c, groupID, records, stats.Dropped); err != nil {
		return stats, err
	}

	plans := make(map[string]*scopePlan)
	newScopes := make(map[string]struct{})
	for _, r := range records {
		vid, ok := c.valueIDs[r.FieldName][r.Fingerprint]
		if !ok {
			// Already counted in stats.Dropped by insertMissingValues (value_limit / value_id_overflow).
			continue
		}
		st := c.scopes[r.ScopeHash]
		if st == nil {
			if _, reserved := newScopes[r.ScopeHash]; !reserved && s.maxReportScopes > 0 && c.scopeTotal+len(newScopes) >= s.maxReportScopes {
				stats.Dropped["scope_limit"]++
				continue
			}
			newScopes[r.ScopeHash] = struct{}{}
		}

		p := plans[r.ScopeHash]
		if p == nil {
			p = &scopePlan{
				scopeHash: r.ScopeHash,
				scopeInfo: r,
				updates:   make(map[string]uint32),
			}
			if st != nil {
				p.baseID = st.id
				p.baseVersion = st.version
				p.baseLast = st.lastSeen
				p.baseIDs = st.ids
			}
			plans[r.ScopeHash] = p
		}

		if st != nil && st.hasID(vid) {
			if now.Sub(st.lastSeen) >= s.touchInterval {
				p.touch = true
				stats.Applied++
			} else {
				stats.Cached++
			}
			continue
		}
		p.updates[r.FieldName] = vid
		p.changed = true
		stats.Applied++
	}

	var changed, touch []*scopePlan
	hashes := make([]string, 0, len(plans))
	for h := range plans {
		hashes = append(hashes, h)
	}
	sort.Strings(hashes)
	for _, h := range hashes {
		p := plans[h]
		if p.changed {
			changed = append(changed, p)
		} else if p.touch {
			touch = append(touch, p)
		}
	}

	for start := 0; start < len(changed); start += maxCommitScopesPerTx {
		chunk := changed[start:min(start+maxCommitScopesPerTx, len(changed))]
		if err := s.commitBatch(ctx, c, groupID, chunk, now); err != nil {
			return stats, err
		}
	}
	if err := s.touchLastSeen(ctx, c, groupID, touch, now); err != nil {
		return stats, err
	}
	return stats, nil
}

// loadCache populates scopes on first access for a group and loads any uncached field_names.
func (s *MetricMetaSvc) loadCache(ctx context.Context, c *groupCache, groupID uint, records []ReportRecord) error {
	if !c.scopesLoaded {
		rows, err := s.db.QueryContext(ctx, `SELECT id,scope_hash,report_value_ids,value_count,last_seen,version
		FROM metadata_timeseriesreportscope WHERE group_id=? ORDER BY id`, groupID)
		if err != nil {
			return err
		}
		scopes := make(map[string]*scopeState)
		unknownIDs := make(map[uint32]struct{})
		for rows.Next() {
			var st scopeState
			var hash string
			var blob []byte
			var count int
			if err = rows.Scan(&st.id, &hash, &blob, &count, &st.lastSeen, &st.version); err != nil {
				break
			}
			st.ids, err = decodeIDs(blob, count)
			if err != nil {
				err = fmt.Errorf("scope %d: %w", st.id, err)
				break
			}
			for _, id := range st.ids {
				if _, ok := c.idToField[id]; !ok {
					unknownIDs[id] = struct{}{}
				}
			}
			scopes[hash] = &st
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if len(unknownIDs) > sqlBatchSize {
			if err := loadAllGroupValuesIntoCache(ctx, s.db, groupID, unknownIDs, c); err != nil {
				return err
			}
		} else {
			if err := loadValuesByIDsIntoCache(ctx, s.db, groupID, unknownIDs, c); err != nil {
				return err
			}
		}
		c.scopes = scopes
		c.scopeTotal = len(scopes)
		c.scopesLoaded = true
	}
	if c.allFieldsLoaded {
		return nil
	}

	var missingFields []string
	seen := make(map[string]struct{})
	for _, r := range records {
		if _, ok := c.valueIDs[r.FieldName][r.Fingerprint]; ok {
			continue
		}
		if _, loaded := c.loadedFields[r.FieldName]; loaded {
			continue
		}
		if _, dup := seen[r.FieldName]; dup {
			continue
		}
		seen[r.FieldName] = struct{}{}
		missingFields = append(missingFields, r.FieldName)
	}
	if len(missingFields) == 0 {
		return nil
	}
	sort.Strings(missingFields)
	if err := loadValuesByFieldsIntoCache(ctx, s.db, groupID, missingFields, c); err != nil {
		return err
	}
	for _, f := range missingFields {
		c.loadedFields[f] = struct{}{}
	}
	return nil
}

// insertMissingValues inserts only absent (field_name, fingerprint) rows with scope_count=0
// and reloads their IDs by unique key (safe under MySQL 8.0 autoinc_lock_mode=2).
func (s *MetricMetaSvc) insertMissingValues(ctx context.Context, c *groupCache, groupID uint, records []ReportRecord, dropped map[string]int) error {
	missingMap := make(map[valueKey]ReportRecord)
	for _, r := range records {
		if _, ok := c.valueIDs[r.FieldName][r.Fingerprint]; ok {
			continue
		}
		k := valueKey{field: r.FieldName, fp: r.Fingerprint}
		if _, exists := missingMap[k]; !exists {
			missingMap[k] = r
		}
	}
	if len(missingMap) == 0 {
		return nil
	}

	keys := make([]valueKey, 0, len(missingMap))
	for k := range missingMap {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].field == keys[j].field {
			return keys[i].fp < keys[j].fp
		}
		return keys[i].field < keys[j].field
	})

	if s.maxReportValues > 0 {
		if !c.valueCountLoaded || c.valueTotal+len(keys) > s.maxReportValues {
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM metadata_timeseriesreportvalue WHERE group_id=?`, groupID).Scan(&c.valueTotal); err != nil {
				return err
			}
			c.valueCountLoaded = true
		}
	}

	toInsert := make([]valueKey, 0, len(keys))
	admitted := make(map[valueKey]struct{}, len(keys))
	for _, k := range keys {
		if s.maxReportValues > 0 && c.valueTotal+len(toInsert) >= s.maxReportValues {
			continue
		}
		toInsert = append(toInsert, k)
		admitted[k] = struct{}{}
	}
	// Count dropped records for value_limit (per record, not per unique key).
	if len(toInsert) < len(keys) {
		for _, r := range records {
			if _, ok := c.valueIDs[r.FieldName][r.Fingerprint]; ok {
				continue
			}
			if _, ok := admitted[valueKey{field: r.FieldName, fp: r.Fingerprint}]; !ok {
				dropped["value_limit"]++
			}
		}
	}
	if len(toInsert) == 0 {
		return nil
	}

	for start := 0; start < len(toInsert); start += sqlBatchSize {
		end := min(start+sqlBatchSize, len(toInsert))
		var q strings.Builder
		args := make([]any, 0, (end-start)*8)
		q.WriteString(`INSERT INTO metadata_timeseriesreportvalue (group_id,field_name,fingerprint,original_name,original_type,metric_type,meta,scope_count) VALUES `)
		for i, k := range toInsert[start:end] {
			if i > 0 {
				q.WriteByte(',')
			}
			q.WriteString("(?,?,?,?,?,?,?,0)")
			r := missingMap[k]
			args = append(args, groupID, r.FieldName, r.Fingerprint, r.OriginalName, r.OriginalType, r.MetricType, r.Meta)
		}
		if _, err := s.db.ExecContext(ctx, q.String(), args...); err != nil {
			return err
		}
	}
	metrics.MetricMetaRowsTotal.WithLabelValues("report_value", "insert").Add(float64(len(toInsert)))
	if c.valueCountLoaded {
		c.valueTotal += len(toInsert)
	}

	fieldSet := make(map[string]struct{}, len(toInsert))
	fields := make([]string, 0, len(toInsert))
	for _, k := range toInsert {
		if _, seen := fieldSet[k.field]; !seen {
			fieldSet[k.field] = struct{}{}
			fields = append(fields, k.field)
		}
	}
	sort.Strings(fields)
	if err := loadValuesByFieldsIntoCache(ctx, s.db, groupID, fields, c); err != nil {
		return err
	}

	// Any admitted key still missing from cache overflowed uint32.
	for _, r := range records {
		k := valueKey{field: r.FieldName, fp: r.Fingerprint}
		if _, wasAdmitted := admitted[k]; !wasAdmitted {
			continue
		}
		if _, ok := c.valueIDs[r.FieldName][r.Fingerprint]; !ok {
			dropped["value_id_overflow"]++
		}
	}
	return nil
}

// commitBatch locks changed existing scopes in ascending ID order (scope -> value lock order),
// reloads on version mismatch, writes scopes, and updates scope_count deltas in one transaction.
func (s *MetricMetaSvc) commitBatch(ctx context.Context, c *groupCache, groupID uint, plans []*scopePlan, now time.Time) error {
	if len(plans) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			logger.Warnf("metric metadata transaction rollback failed group_id=%d err=%v", groupID, rollbackErr)
		}
	}()

	existingIDs := make([]int64, 0, len(plans))
	for _, p := range plans {
		if p.baseID > 0 {
			existingIDs = append(existingIDs, p.baseID)
		}
	}
	locked, err := lockScopes(ctx, tx, existingIDs)
	if err != nil {
		return err
	}

	type pendingInsert struct {
		plan *scopePlan
		ids  []uint32
		blob []byte
	}

	delta := make(map[uint32]int)
	committed := make(map[string]*scopeState, len(plans))
	var newInserts []pendingInsert
	updatedScopes := 0

	for _, p := range plans {
		var baseID int64
		var baseVersion int
		var baseLast time.Time
		var baseIDs []uint32

		if p.baseID > 0 {
			if st, exists := locked[p.baseID]; exists {
				baseID = st.id
				baseVersion = st.version
				baseLast = st.lastSeen
				if st.version != p.baseVersion {
					if err := loadMissingIDsInTx(ctx, tx, groupID, st.ids, c); err != nil {
						return err
					}
					baseIDs = st.ids
				} else {
					baseIDs = p.baseIDs
				}
			}
			// If !exists, scope was concurrently deleted by Expire; insert as new scope.
		}

		newIDs, scopeDelta := applyPlanToIDs(c, baseIDs, p.updates)
		if baseID > 0 && len(scopeDelta) == 0 && now.Sub(baseLast) < s.touchInterval {
			committed[p.scopeHash] = &scopeState{id: baseID, version: baseVersion, ids: newIDs, lastSeen: baseLast}
			continue
		}

		blob, err := encodeIDs(newIDs)
		if err != nil {
			return err
		}
		if baseID == 0 {
			newInserts = append(newInserts, pendingInsert{plan: p, ids: newIDs, blob: blob})
		} else {
			res, err := tx.ExecContext(ctx, `UPDATE metadata_timeseriesreportscope SET report_value_ids=?,value_count=?,last_seen=?,version=version+1 WHERE id=?`,
				blob, len(newIDs), now, baseID)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errConflict
			}
			committed[p.scopeHash] = &scopeState{id: baseID, version: baseVersion + 1, ids: newIDs, lastSeen: now}
			updatedScopes++
		}
		for id, d := range scopeDelta {
			delta[id] += d
			if delta[id] == 0 {
				delete(delta, id)
			}
		}
	}

	// Bulk-insert new scopes in bounded chunks (max 200 rows or 4 MiB of blobs per statement).
	const (
		maxScopeInsertRows  = 200
		maxScopeInsertBytes = 4 << 20
	)
	if len(newInserts) == 1 {
		ins := newInserts[0]
		r := ins.plan.scopeInfo
		res, err := tx.ExecContext(ctx, `INSERT INTO metadata_timeseriesreportscope
		(group_id,scope_hash,scope_type,labels,raw_scope,report_value_ids,value_count,last_seen,version) VALUES (?,?,?,?,?,?,?,?,0)`,
			groupID, ins.plan.scopeHash, r.ScopeType, r.Labels, r.RawScope, ins.blob, len(ins.ids), now)
		if err != nil {
			return err
		}
		newID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		committed[ins.plan.scopeHash] = &scopeState{id: newID, version: 0, ids: ins.ids, lastSeen: now}
	} else if len(newInserts) > 1 {
		for start := 0; start < len(newInserts); {
			end := start
			blobBytes := 0
			for end < len(newInserts) && end-start < maxScopeInsertRows && (end == start || blobBytes+len(newInserts[end].blob) <= maxScopeInsertBytes) {
				blobBytes += len(newInserts[end].blob)
				end++
			}
			chunk := newInserts[start:end]
			var q strings.Builder
			args := make([]any, 0, len(chunk)*8)
			q.WriteString(`INSERT INTO metadata_timeseriesreportscope (group_id,scope_hash,scope_type,labels,raw_scope,report_value_ids,value_count,last_seen,version) VALUES `)
			for i, ins := range chunk {
				if i > 0 {
					q.WriteByte(',')
				}
				q.WriteString("(?,?,?,?,?,?,?,?,0)")
				r := ins.plan.scopeInfo
				args = append(args, groupID, ins.plan.scopeHash, r.ScopeType, r.Labels, r.RawScope, ins.blob, len(ins.ids), now)
			}
			if _, err := tx.ExecContext(ctx, q.String(), args...); err != nil {
				return err
			}
			start = end
		}
		// Reload newly inserted IDs via the (group_id, scope_hash) unique index.
		wanted := make(map[string]pendingInsert, len(newInserts))
		insertHashes := make([]string, 0, len(newInserts))
		for _, ins := range newInserts {
			wanted[ins.plan.scopeHash] = ins
			insertHashes = append(insertHashes, ins.plan.scopeHash)
		}
		for start := 0; start < len(insertHashes); start += sqlBatchSize {
			chunk := insertHashes[start:min(start+sqlBatchSize, len(insertHashes))]
			args := make([]any, 1, 1+len(chunk))
			args[0] = groupID
			for _, h := range chunk {
				args = append(args, h)
			}
			rows, err := tx.QueryContext(ctx, `SELECT id,scope_hash FROM metadata_timeseriesreportscope WHERE group_id=? AND scope_hash IN (`+sqlPlaceholders(len(chunk))+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var id int64
				var hash string
				if err = rows.Scan(&id, &hash); err != nil {
					break
				}
				if ins, ok := wanted[hash]; ok {
					committed[hash] = &scopeState{id: id, version: 0, ids: ins.ids, lastSeen: now}
					delete(wanted, hash)
				}
			}
			if err == nil {
				err = rows.Err()
			}
			if closeErr := rows.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		}
		if len(wanted) > 0 {
			return errConflict
		}
	}
	insertedScopes := len(newInserts)

	deletedValueIDs, err := bumpScopeCount(ctx, tx, delta, true)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	if insertedScopes > 0 {
		metrics.MetricMetaRowsTotal.WithLabelValues("report_scope", "insert").Add(float64(insertedScopes))
	}
	if updatedScopes > 0 {
		metrics.MetricMetaRowsTotal.WithLabelValues("report_scope", "update").Add(float64(updatedScopes))
	}
	if len(deletedValueIDs) > 0 {
		metrics.MetricMetaRowsTotal.WithLabelValues("report_value", "delete").Add(float64(len(deletedValueIDs)))
	}

	// Publish to cache only after commit succeeds.
	if s.isCacheCurrent(groupID, c) {
		for hash, st := range committed {
			if _, existed := c.scopes[hash]; !existed {
				c.scopeTotal++
			}
			c.scopes[hash] = st
		}
		for _, id := range deletedValueIDs {
			c.deleteValue(id)
		}
	}
	return nil
}

// touchLastSeen refreshes last_seen in a single batched UPDATE outside the reference-count transaction.
func (s *MetricMetaSvc) touchLastSeen(ctx context.Context, c *groupCache, groupID uint, plans []*scopePlan, now time.Time) error {
	if len(plans) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(plans))
	for _, p := range plans {
		ids = append(ids, p.baseID)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for start := 0; start < len(ids); start += sqlBatchSize {
		chunk := ids[start:min(start+sqlBatchSize, len(ids))]
		args := make([]any, 1, 1+len(chunk))
		args[0] = now
		for _, id := range chunk {
			args = append(args, id)
		}
		res, err := s.db.ExecContext(ctx, `UPDATE metadata_timeseriesreportscope SET last_seen=? WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n < int64(len(chunk)) {
			return errConflict
		}
	}
	metrics.MetricMetaRowsTotal.WithLabelValues("report_scope", "update").Add(float64(len(plans)))
	if s.isCacheCurrent(groupID, c) {
		for _, p := range plans {
			if st := c.scopes[p.scopeHash]; st != nil {
				st.lastSeen = now
			}
		}
	}
	return nil
}

// --- SQL & plan helpers ---

type queryRunner interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func sqlPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// applyPlanToIDs computes the updated sorted value ID list and reference count delta
// using O(|updates| * log |baseIDs|) binary searches instead of rebuilding full maps.
func applyPlanToIDs(c *groupCache, baseIDs []uint32, updates map[string]uint32) ([]uint32, map[uint32]int) {
	if len(baseIDs) == 0 {
		newIDs := make([]uint32, 0, len(updates))
		delta := make(map[uint32]int, len(updates))
		for _, id := range updates {
			if delta[id] == 0 {
				newIDs = append(newIDs, id)
			}
			delta[id] = 1
		}
		slices.Sort(newIDs)
		return newIDs, delta
	}

	delta := make(map[uint32]int)
	var toAdd []uint32
	var toRemove map[uint32]struct{}

	for field, newID := range updates {
		oldID := idOfInSorted(baseIDs, c, field)
		if oldID == newID {
			continue
		}
		if oldID != 0 {
			if toRemove == nil {
				toRemove = make(map[uint32]struct{})
			}
			toRemove[oldID] = struct{}{}
			delta[oldID]--
		}
		toAdd = append(toAdd, newID)
		delta[newID]++
	}
	for id, d := range delta {
		if d == 0 {
			delete(delta, id)
		}
	}
	if len(delta) == 0 {
		return baseIDs, delta
	}

	newIDs := make([]uint32, 0, len(baseIDs)-len(toRemove)+len(toAdd))
	for _, id := range baseIDs {
		if _, rm := toRemove[id]; !rm {
			newIDs = append(newIDs, id)
		}
	}
	newIDs = append(newIDs, toAdd...)
	slices.Sort(newIDs)
	return newIDs, delta
}

func lockScopes(ctx context.Context, tx *sql.Tx, ids []int64) (map[int64]*scopeState, error) {
	locked := make(map[int64]*scopeState, len(ids))
	if len(ids) == 0 {
		return locked, nil
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for start := 0; start < len(ids); start += sqlBatchSize {
		chunk := ids[start:min(start+sqlBatchSize, len(ids))]
		args := make([]any, 0, len(chunk))
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := tx.QueryContext(ctx, `SELECT id,report_value_ids,value_count,last_seen,version
		FROM metadata_timeseriesreportscope WHERE id IN (`+sqlPlaceholders(len(chunk))+`) ORDER BY id FOR UPDATE`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var st scopeState
			var blob []byte
			var count int
			if err = rows.Scan(&st.id, &blob, &count, &st.lastSeen, &st.version); err != nil {
				break
			}
			st.ids, err = decodeIDs(blob, count)
			if err != nil {
				break
			}
			locked[st.id] = &st
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
	}
	return locked, nil
}

func loadMissingIDsInTx(ctx context.Context, tx *sql.Tx, groupID uint, ids []uint32, c *groupCache) error {
	unknown := make(map[uint32]struct{})
	for _, id := range ids {
		if _, ok := c.idToField[id]; !ok {
			unknown[id] = struct{}{}
		}
	}
	return loadValuesByIDsIntoCache(ctx, tx, groupID, unknown, c)
}

// loadAllGroupValuesIntoCache scans all values for one group in a single query, avoiding
// tens of batched IN (...) round-trips when cold-loading or refreshing a large group.
func loadAllGroupValuesIntoCache(ctx context.Context, runner queryRunner, groupID uint, requiredIDs map[uint32]struct{}, c *groupCache) error {
	rows, err := runner.QueryContext(ctx, `SELECT id,field_name,fingerprint FROM metadata_timeseriesreportvalue WHERE group_id=?`, groupID)
	if err != nil {
		return err
	}
	matched := 0
	total := 0
	for rows.Next() {
		var id int64
		var field, fp string
		if err = rows.Scan(&id, &field, &fp); err != nil {
			break
		}
		total++
		if id <= 0 || id > math.MaxUint32 {
			continue
		}
		uid := uint32(id)
		c.putValue(field, fp, uid)
		if _, needed := requiredIDs[uid]; needed {
			matched++
		}
	}
	if err == nil {
		err = rows.Err()
	}
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if matched != len(requiredIDs) {
		return errValueMissing
	}
	c.allFieldsLoaded = true
	c.valueTotal = total
	c.valueCountLoaded = true
	return nil
}

func loadValuesByIDsIntoCache(ctx context.Context, runner queryRunner, groupID uint, ids map[uint32]struct{}, c *groupCache) error {
	if len(ids) == 0 {
		return nil
	}
	ordered := make([]uint32, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	loaded := 0
	for start := 0; start < len(ordered); start += sqlBatchSize {
		chunk := ordered[start:min(start+sqlBatchSize, len(ordered))]
		args := make([]any, 0, len(chunk))
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := runner.QueryContext(ctx, `SELECT id,group_id,field_name,fingerprint FROM metadata_timeseriesreportvalue WHERE id IN (`+sqlPlaceholders(len(chunk))+`)`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var rowGroupID uint
			var field, fp string
			if err = rows.Scan(&id, &rowGroupID, &field, &fp); err != nil {
				break
			}
			if id <= 0 || id > math.MaxUint32 {
				err = fmt.Errorf("persisted value ID outside uint32 range")
				break
			}
			if rowGroupID != groupID {
				err = fmt.Errorf("value %d belongs to group %d, expected %d", id, rowGroupID, groupID)
				break
			}
			c.putValue(field, fp, uint32(id))
			loaded++
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	if loaded != len(ordered) {
		return errValueMissing
	}
	return nil
}

func loadValuesByFieldsIntoCache(ctx context.Context, runner queryRunner, groupID uint, fields []string, c *groupCache) error {
	if len(fields) == 0 {
		return nil
	}
	for start := 0; start < len(fields); start += sqlBatchSize {
		chunk := fields[start:min(start+sqlBatchSize, len(fields))]
		args := make([]any, 1, 1+len(chunk))
		args[0] = groupID
		for _, f := range chunk {
			args = append(args, f)
		}
		rows, err := runner.QueryContext(ctx, `SELECT id,field_name,fingerprint FROM metadata_timeseriesreportvalue WHERE group_id=? AND field_name IN (`+sqlPlaceholders(len(chunk))+`)`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var field, fp string
			if err = rows.Scan(&id, &field, &fp); err != nil {
				break
			}
			if id <= 0 || id > math.MaxUint32 {
				continue
			}
			c.putValue(field, fp, uint32(id))
		}
		if err == nil {
			err = rows.Err()
		}
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func bumpScopeCount(ctx context.Context, tx *sql.Tx, delta map[uint32]int, deleteZeroRef bool) ([]uint32, error) {
	if len(delta) == 0 {
		return nil, nil
	}
	ids := make([]uint32, 0, len(delta))
	for id, d := range delta {
		if d != 0 {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	var deletedIDs []uint32
	for start := 0; start < len(ids); start += sqlBatchSize {
		chunk := ids[start:min(start+sqlBatchSize, len(ids))]
		var caseExpr strings.Builder
		caseArgs := make([]any, 0, len(chunk)*2)
		var decArgs []any
		caseExpr.WriteString("CASE id ")
		for _, id := range chunk {
			d := delta[id]
			if d < 0 {
				decArgs = append(decArgs, id)
			}
			caseExpr.WriteString("WHEN ? THEN ? ")
			caseArgs = append(caseArgs, id, d)
		}
		caseExpr.WriteString("END")

		var q strings.Builder
		args := make([]any, 0, len(chunk)*5)
		q.WriteString("UPDATE metadata_timeseriesreportvalue SET scope_count=scope_count+")
		q.WriteString(caseExpr.String())
		q.WriteString(" WHERE id IN (")
		q.WriteString(sqlPlaceholders(len(chunk)))
		q.WriteByte(')')
		args = append(args, caseArgs...)
		for _, id := range chunk {
			args = append(args, id)
		}
		if len(decArgs) > 0 {
			q.WriteString(" AND scope_count+")
			q.WriteString(caseExpr.String())
			q.WriteString(">=0")
			args = append(args, caseArgs...)
		}
		res, err := tx.ExecContext(ctx, q.String(), args...)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n != int64(len(chunk)) {
			return nil, errValueMissing
		}
		if deleteZeroRef && len(decArgs) > 0 {
			rows, err := tx.QueryContext(ctx, `SELECT id FROM metadata_timeseriesreportvalue WHERE id IN (`+sqlPlaceholders(len(decArgs))+`) AND scope_count=0`, decArgs...)
			if err != nil {
				return nil, err
			}
			var zeroArgs []any
			for rows.Next() {
				var id uint32
				if err = rows.Scan(&id); err != nil {
					break
				}
				deletedIDs = append(deletedIDs, id)
				zeroArgs = append(zeroArgs, id)
			}
			if err == nil {
				err = rows.Err()
			}
			if closeErr := rows.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return nil, err
			}
			if len(zeroArgs) > 0 {
				if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_timeseriesreportvalue WHERE id IN (`+sqlPlaceholders(len(zeroArgs))+`) AND scope_count=0`, zeroArgs...); err != nil {
					return nil, err
				}
			}
		}
	}
	return deletedIDs, nil
}

func isTableMissing(err error) bool {
	var me *mysqlDriver.MySQLError
	return errors.As(err, &me) && me.Number == 1146
}

func mysqlErrorCode(err error) string {
	var me *mysqlDriver.MySQLError
	if errors.As(err, &me) {
		return strconv.Itoa(int(me.Number))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "unknown"
}

func classifyRetryError(err error) (string, bool) {
	if errors.Is(err, errValueMissing) {
		return "value_missing", true
	}
	if errors.Is(err, errConflict) {
		return "version_conflict", true
	}
	var me *mysqlDriver.MySQLError
	if errors.As(err, &me) {
		switch me.Number {
		case 1062:
			return "duplicate_key", true
		case 1205:
			return "lock_timeout", true
		case 1213:
			return "deadlock", true
		}
	}
	return "", false
}
