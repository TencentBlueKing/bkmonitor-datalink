// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"errors"
	"fmt"
)

// MaxShardSourceLevels is how many activations back an activation's sources
// reach: one a split at most, and a Query Group splits no further than 64
// pieces, 2 to the 6th (016 B9 section 6.1).
const MaxShardSourceLevels = 6

// ShardSource is a piece of an earlier activation a Plan's series were judged
// under: its Query Group and its piece, nil for the Plan unsplit. The Query
// Group is named beside the piece because the Worker reads the group's
// Progress, and a piece alone does not name its group - a group's identity is
// the digest of all of its query's facts.
type ShardSource struct {
	QueryGroup QueryGroupIdentity
	Shard      *ShardRef `json:",omitempty"`
}

// ShardSourceLevels is an activation's sources by level
// (ActivatedPlan.ShardSources): level 0 the pieces of the activation before
// the one that named them, each next level the sources the level before named
// on their own activations. Since is the StateApplyEpoch of the activation
// that named them: the activations after it carry the same sources while the
// Plan's piece and generation stay, and the Worker reads from them only while
// its own piece holds nothing written since. From is that activation's
// cutover boundary: a Plan of the piece whose Progress records these sources
// consumed at or after it (SourcesConsumed) has written state of its own
// since, and reads from them no more, whatever it holds - a record of its own
// may be gone again after it wrote, an empty no-data memory not stored, a
// cleared gap marker's tombstone expired. That its Query Group completed a
// Slot says nothing of the Plan: the Plan may have ended it PLAN_NOT_ACTIVE,
// or the Slot ended by name before it wrote state.
type ShardSourceLevels struct {
	Levels [][]ShardSource
	Since  StateApplyEpoch
	From   EvaluationTime `json:",omitempty"`
}

// ValidateShardSources holds an activation's sources to their shape: named
// at an epoch no later than the activation's, one level at least and
// MaxShardSourceLevels at most, none of them empty, each
// source naming its Query Group, and its piece valid, a piece that is none
// given as none. An activation without sources carries none.
func ValidateShardSources(plan ActivatedPlan) error {
	if plan.ShardSources == nil {
		return nil
	}
	if since := plan.ShardSources.Since; since == 0 || since > plan.StateApplyEpoch {
		return fmt.Errorf("alarmd execution: activation at epoch %d names sources since epoch %d", plan.StateApplyEpoch, since)
	}
	if plan.ShardSources.From <= 0 {
		return errors.New("alarmd execution: activation names sources at no cutover boundary")
	}
	levels := plan.ShardSources.Levels
	if len(levels) == 0 {
		return errors.New("alarmd execution: an activation's sources of no level are carried as none")
	}
	if len(levels) > MaxShardSourceLevels {
		return fmt.Errorf("alarmd execution: activation names %d levels of sources, more than %d", len(levels), MaxShardSourceLevels)
	}
	for level, sources := range levels {
		if len(sources) == 0 {
			return fmt.Errorf("alarmd execution: activation names an empty level %d of sources", level)
		}
		for _, source := range sources {
			if source.QueryGroup == "" {
				return errors.New("alarmd execution: activation names a source of no Query Group")
			}
			if source.Shard == nil {
				continue
			}
			if source.Shard.IsZero() {
				return errors.New("alarmd execution: a source's zero piece is carried as no piece")
			}
			if err := source.Shard.Validate(); err != nil {
				return fmt.Errorf("alarmd execution: activation source: %w", err)
			}
		}
	}
	return nil
}

// shardSourcesEqual compares two activations' sources by what they name,
// their pieces by ShardsEqual.
func shardSourcesEqual(left, right *ShardSourceLevels) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if left.Since != right.Since || left.From != right.From || len(left.Levels) != len(right.Levels) {
		return false
	}
	for level := range left.Levels {
		if len(left.Levels[level]) != len(right.Levels[level]) {
			return false
		}
		for index := range left.Levels[level] {
			one, other := left.Levels[level][index], right.Levels[level][index]
			if one.QueryGroup != other.QueryGroup || !ShardsEqual(one.Shard, other.Shard) {
				return false
			}
		}
	}
	return true
}
