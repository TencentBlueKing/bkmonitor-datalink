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
	"sort"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// ProbeSchema checks whether the metric metadata tables exist.
// Returns (false, nil) on MySQL 1146 so callers can skip cleanly before migrations run.
func ProbeSchema(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil {
		return false, nil
	}
	svc := NewMetricMetaSvc(db, optionsFromConfig())
	if err := svc.CheckSchema(ctx); err != nil {
		if isTableMissing(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// FindExpiredGroups returns the set of group IDs that currently have at least one expired scope.
// Uses covering index (group_id, last_seen) and returns (nil, nil) on MySQL 1146.
func FindExpiredGroups(ctx context.Context, db *sql.DB, now time.Time) (map[uint]struct{}, error) {
	if db == nil {
		return nil, nil
	}
	opts := optionsFromConfig()
	queryCtx, cancel := context.WithTimeout(ctx, opts.DBTimeout)
	defer cancel()

	rows, err := db.QueryContext(queryCtx, `SELECT DISTINCT group_id FROM metadata_timeseriesreportscope WHERE last_seen<?`, now.Add(-opts.ExpireAfter))
	if err != nil {
		if isTableMissing(err) {
			return nil, nil
		}
		metrics.MetricMetaDBErrorsTotal.WithLabelValues("expire", mysqlErrorCode(err)).Inc()
		return nil, err
	}
	groups := make(map[uint]struct{})
	for rows.Next() {
		var gid uint
		if err = rows.Scan(&gid); err != nil {
			break
		}
		groups[gid] = struct{}{}
	}
	if err == nil {
		err = rows.Err()
	}
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		metrics.MetricMetaDBErrorsTotal.WithLabelValues("expire", mysqlErrorCode(err)).Inc()
		return nil, err
	}
	return groups, nil
}

// ExpireGroup removes expired report scopes and unreferenced report values for one group.
// Called from RefreshTimeSeriesMetric(); skips cleanly on MySQL 1146.
func ExpireGroup(ctx context.Context, db *sql.DB, groupID uint, now time.Time) (int, error) {
	if db == nil {
		return 0, nil
	}
	opts := optionsFromConfig()
	svc := NewMetricMetaSvc(db, opts)
	removed, err := svc.ExpireGroup(ctx, groupID, now.Add(-opts.ExpireAfter), 500)
	if err != nil {
		if isTableMissing(err) {
			return 0, nil
		}
		metrics.MetricMetaDBErrorsTotal.WithLabelValues("expire", mysqlErrorCode(err)).Inc()
		return removed, err
	}
	if removed > 0 {
		metrics.MetricMetaRowsTotal.WithLabelValues("report_scope", "delete").Add(float64(removed))
		invalidateActiveGroup(groupID)
	}
	return removed, nil
}

// PurgeDeletedMetrics removes deleted metric references and invalidates in-process group caches.
// Skips cleanly on MySQL 1146 when the new tables have not been migrated yet.
func PurgeDeletedMetrics(ctx context.Context, db *sql.DB, groupID uint, fields []string) error {
	if db == nil || len(fields) == 0 {
		return nil
	}
	svc := NewMetricMetaSvc(db, optionsFromConfig())
	if err := svc.Purge(ctx, groupID, fields); err != nil {
		if isTableMissing(err) {
			return nil
		}
		metrics.MetricMetaDBErrorsTotal.WithLabelValues("purge", mysqlErrorCode(err)).Inc()
		return err
	}
	invalidateActiveGroup(groupID)
	return nil
}

// ExpireGroup removes stale scopes for one group (one transaction per scope, locking scope -> value)
// and deletes unreferenced report values with scope_count=0.
func (s *MetricMetaSvc) ExpireGroup(ctx context.Context, groupID uint, cutoff time.Time, limit int) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM metadata_timeseriesreportscope WHERE group_id=? AND last_seen<? ORDER BY id LIMIT ?`, groupID, cutoff, limit)
	if err != nil {
		return 0, err
	}
	var candidateIDs []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			break
		}
		candidateIDs = append(candidateIDs, id)
	}
	if err == nil {
		err = rows.Err()
	}
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, err
	}

	removedScopes := 0
	removedValues := 0
	defer func() {
		if removedValues > 0 {
			metrics.MetricMetaRowsTotal.WithLabelValues("report_value", "delete").Add(float64(removedValues))
		}
		if removedScopes > 0 || removedValues > 0 {
			s.InvalidateGroup(groupID)
		}
	}()
	for _, scopeID := range candidateIDs {
		delVals, deleted, err := s.expireOneScope(ctx, groupID, scopeID, cutoff)
		if err != nil {
			return removedScopes, err
		}
		if deleted {
			removedScopes++
			removedValues += delVals
		}
	}
	return removedScopes, nil
}

func (s *MetricMetaSvc) expireOneScope(ctx context.Context, groupID uint, scopeID int64, cutoff time.Time) (int, bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, false, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			logger.Warnf("metric metadata expiry rollback failed group_id=%d scope_id=%d err=%v", groupID, scopeID, rollbackErr)
		}
	}()

	var blob []byte
	var count int
	err = tx.QueryRowContext(ctx, `SELECT report_value_ids,value_count FROM metadata_timeseriesreportscope WHERE id=? AND last_seen<? FOR UPDATE`,
		scopeID, cutoff).Scan(&blob, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	ids, err := decodeIDs(blob, count)
	if err != nil {
		return 0, false, err
	}
	deletedValues := 0
	for start := 0; start < len(ids); start += sqlBatchSize {
		chunk := ids[start:min(start+sqlBatchSize, len(ids))]
		args := make([]any, 0, len(chunk))
		for _, id := range chunk {
			args = append(args, id)
		}
		placeholders := sqlPlaceholders(len(chunk))
		if _, err := tx.ExecContext(ctx, `UPDATE metadata_timeseriesreportvalue SET scope_count=scope_count-1 WHERE id IN (`+placeholders+`)`, args...); err != nil {
			return 0, false, err
		}
		// Delete values whose ref count just reached 0 in the same tx (rows already X-locked in ascending ID order).
		res, err := tx.ExecContext(ctx, `DELETE FROM metadata_timeseriesreportvalue WHERE id IN (`+placeholders+`) AND scope_count=0`, args...)
		if err != nil {
			return 0, false, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			deletedValues += int(n)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_timeseriesreportscope WHERE id=?`, scopeID); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return deletedValues, true, nil
}

func (s *MetricMetaSvc) hasValuesForFields(ctx context.Context, groupID uint, fields []string) (bool, error) {
	for start := 0; start < len(fields); start += sqlBatchSize {
		chunk := fields[start:min(start+sqlBatchSize, len(fields))]
		args := make([]any, 1, len(chunk)+1)
		args[0] = groupID
		for _, f := range chunk {
			args = append(args, f)
		}
		var one int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM metadata_timeseriesreportvalue WHERE group_id=? AND field_name IN (`+sqlPlaceholders(len(chunk))+`) LIMIT 1`, args...).Scan(&one)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	return false, nil
}

// Purge removes references to deleted metrics for one group under scope -> value lock order.
func (s *MetricMetaSvc) Purge(ctx context.Context, groupID uint, fields []string) error {
	if len(fields) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	// Fast non-locking pre-check to avoid locking all scopes when none of the fields exist.
	hasTarget, err := s.hasValuesForFields(ctx, groupID, fields)
	if err != nil || !hasTarget {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			logger.Warnf("metric metadata purge rollback failed group_id=%d err=%v", groupID, rollbackErr)
		}
	}()

	// Lock scopes in ascending ID order first to match Apply and ExpireGroup.
	scopeRows, err := tx.QueryContext(ctx, `SELECT id,report_value_ids,value_count FROM metadata_timeseriesreportscope WHERE group_id=? ORDER BY id FOR UPDATE`, groupID)
	if err != nil {
		return err
	}
	type scopeEntry struct {
		id  int64
		ids []uint32
	}
	var scopes []scopeEntry
	for scopeRows.Next() {
		var e scopeEntry
		var blob []byte
		var count int
		if err = scopeRows.Scan(&e.id, &blob, &count); err != nil {
			break
		}
		e.ids, err = decodeIDs(blob, count)
		if err != nil {
			break
		}
		scopes = append(scopes, e)
	}
	if err == nil {
		err = scopeRows.Err()
	}
	if closeErr := scopeRows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}

	targetIDs := make(map[uint32]struct{})
	var targetIDList []uint32
	for start := 0; start < len(fields); start += sqlBatchSize {
		chunk := fields[start:min(start+sqlBatchSize, len(fields))]
		args := make([]any, 1, len(chunk)+1)
		args[0] = groupID
		for _, f := range chunk {
			args = append(args, f)
		}
		valRows, err := tx.QueryContext(ctx, `SELECT id FROM metadata_timeseriesreportvalue WHERE group_id=? AND field_name IN (`+sqlPlaceholders(len(chunk))+`) ORDER BY id`, args...)
		if err != nil {
			return err
		}
		for valRows.Next() {
			var id int64
			if err = valRows.Scan(&id); err != nil {
				break
			}
			if id <= 0 || id > math.MaxUint32 {
				err = fmt.Errorf("invalid persisted report value ID")
				break
			}
			uid := uint32(id)
			if _, seen := targetIDs[uid]; !seen {
				targetIDs[uid] = struct{}{}
				targetIDList = append(targetIDList, uid)
			}
		}
		if err == nil {
			err = valRows.Err()
		}
		if closeErr := valRows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	if len(targetIDs) == 0 {
		return tx.Commit()
	}

	delta := make(map[uint32]int)
	for _, sc := range scopes {
		kept := sc.ids[:0]
		changed := false
		for _, id := range sc.ids {
			if _, drop := targetIDs[id]; drop {
				delta[id]--
				changed = true
			} else {
				kept = append(kept, id)
			}
		}
		if !changed {
			continue
		}
		blob, err := encodeIDs(kept)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE metadata_timeseriesreportscope SET report_value_ids=?,value_count=?,version=version+1 WHERE id=?`, blob, len(kept), sc.id); err != nil {
			return err
		}
	}
	if _, err := bumpScopeCount(ctx, tx, delta, false); err != nil {
		return err
	}
	sort.Slice(targetIDList, func(i, j int) bool { return targetIDList[i] < targetIDList[j] })
	for start := 0; start < len(targetIDList); start += sqlBatchSize {
		chunk := targetIDList[start:min(start+sqlBatchSize, len(targetIDList))]
		args := make([]any, 0, len(chunk))
		for _, id := range chunk {
			args = append(args, id)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM metadata_timeseriesreportvalue WHERE id IN (`+sqlPlaceholders(len(chunk))+`) AND scope_count=0`, args...); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.InvalidateGroup(groupID)
	return nil
}
