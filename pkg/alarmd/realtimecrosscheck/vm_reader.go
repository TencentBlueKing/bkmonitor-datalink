// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimecrosscheck

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"time"
	"unsafe"

	accessuq "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/access/uq"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeperiod"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// PeriodReads reads a table's metric over a realtime period from the query service (accessuq.Client.ReadPeriod),
// handing each series to sink as it is decoded.
type PeriodReads interface {
	ReadPeriod(ctx context.Context, read accessuq.PeriodRead, sink func(context.Context, accessuq.PeriodSeries) error) accessuq.PeriodAnswer
}

// Switchovers is the salt switchovers held, by <tenant>|<table> (saltswitch.Reader.Windows).
type Switchovers interface {
	Windows(ctx context.Context) map[string][]saltswitch.Window
}

// VMReader reads a realtime Query Group's period from the aggregation link (016 B13 section 5): one read a metric of
// the period's items, each asked with the condition groups of every item of it - a series any of them takes - and,
// for a piece of a group split by salt, its salts; every series under the labels its storage holds it under, its salt
// apart (projected). A period that reaches into a salt switchover of the group's table is not read (section 7).
//
// A metric a read, not the period's metrics in one: PromQL's or matches series by their labels without the metric
// name. If two metrics have the same labels, the union keeps only the first series. A group's period is read
// at most twice per metric.
type VMReader struct {
	reads       PeriodReads
	switchovers Switchovers
}

var _ realtimeperiod.PeriodVMReader = (*VMReader)(nil)

// NewVMReader is a period reader over the query service's reads, skipping a period within the switchovers held; nil
// switchovers skip none.
func NewVMReader(reads PeriodReads, switchovers Switchovers) *VMReader {
	return &VMReader{reads: reads, switchovers: switchovers}
}

// ReadPeriod reads the period of group starting at periodStart for items, each series reserved through reserver as it
// is kept - its labels, and what the points' slice grows by to take its points - a series at a time. A read that did not answer whole is the error, the
// VMRead naming why (realtimeperiod.VMReadFailures), every byte it reserved given back.
func (reader *VMReader) ReadPeriod(ctx context.Context, group realtimeperiod.RealtimeGroupRef, items []contract.RealtimeItemV2,
	periodStart int64, reserver execution.RetainedBytesReserver) (realtimeperiod.VMRead, error) {
	if reader == nil || reader.reads == nil {
		return realtimeperiod.VMRead{Failure: realtimeperiod.VMReadFailureInvalid},
			errors.New("alarmd realtimecrosscheck: no query service to read the period from")
	}
	if reader.switchovers != nil {
		// The read's grid reads (start - 1, start + 59].
		first, last := periodStart-1, periodStart+int64(execution.RealtimePeriodSeconds)-1
		for _, window := range reader.switchovers.Windows(ctx)[group.TenantID+"|"+group.ResultTableID] {
			if window.Covers(first, last) {
				return realtimeperiod.VMRead{Switchover: true}, nil
			}
		}
	}
	metrics := make([]string, 0, len(items))
	groups := make(map[string][][]contract.RealtimeConditionV2, len(items))
	every := make(map[string]bool, len(items))
	for _, item := range items {
		if _, seen := groups[item.Metric]; !seen && !every[item.Metric] {
			metrics = append(metrics, item.Metric)
		}
		if len(item.Conditions) == 0 {
			every[item.Metric] = true
			groups[item.Metric] = nil
			continue
		}
		if !every[item.Metric] {
			groups[item.Metric] = append(groups[item.Metric], item.Conditions...)
		}
	}
	salts := pieceSalts(group.Shard)
	var points []realtimeinput.Point
	var reserved uint64
	for _, metric := range metrics {
		answer := reader.reads.ReadPeriod(ctx, accessuq.PeriodRead{TenantID: group.TenantID, SpaceScope: group.SpaceScope,
			GlobalBusiness: group.GlobalBusiness, Timezone: group.Timezone, TableID: group.ResultTableID, Metric: metric,
			Conditions: groups[metric], Salts: salts, Start: periodStart},
			func(ctx context.Context, series accessuq.PeriodSeries) error {
				labels, salt, salted := projected(series.Labels)
				if !group.KeepsSeries(realtimeinput.Point{Metric: metric, Labels: labels, Salt: salt, Salted: salted}) {
					return nil
				}
				// The points' slice grown to take the series first, so what it holds is reserved as it is held: by its
				// capacity, not its length.
				grown := slices.Grow(points, len(series.Points))
				kept := labelBytes(metric, labels) + uint64(cap(grown)-cap(points))*pointSize
				if reserver != nil {
					if err := reserver.ReserveRetainedBytes(ctx, kept); err != nil {
						return err
					}
				}
				reserved += kept
				points = grown
				for _, point := range series.Points {
					points = append(points, realtimeinput.Point{Metric: metric, Value: point.Value, EventTimeMs: point.TimeMs,
						Labels: labels, Salt: salt, Salted: salted})
				}
				return nil
			})
		if !answer.Complete {
			if reserver != nil && reserved > 0 {
				reserver.ReleaseRetainedBytes(reserved)
			}
			failure := vmReadFailure(answer.Failure)
			err := answer.Err
			if err == nil {
				err = errors.New("alarmd realtimecrosscheck: the period read did not answer whole")
			}
			return realtimeperiod.VMRead{Failure: failure}, err
		}
	}
	if reserver == nil {
		reserved = 0
	}
	return realtimeperiod.VMRead{Points: points, Complete: true, Reserved: reserved}, nil
}

// vmReadFailure is why a period read did not answer whole, as the period source counts it: the query client's reason
// by the same name; the sink's refusal - this reader's sink refuses a series only for the retained bytes it would hold
// - as retained_refused; one the client does not name as unavailable.
func vmReadFailure(failure string) string {
	switch failure {
	case accessuq.PeriodReadInvalid:
		return realtimeperiod.VMReadFailureInvalid
	case accessuq.PeriodReadTimeout:
		return realtimeperiod.VMReadFailureTimeout
	case accessuq.PeriodReadRejected:
		return realtimeperiod.VMReadFailureRejected
	case accessuq.PeriodReadPartial:
		return realtimeperiod.VMReadFailurePartial
	case accessuq.PeriodReadStatus:
		return realtimeperiod.VMReadFailureStatus
	case accessuq.PeriodReadLimit:
		return realtimeperiod.VMReadFailureLimit
	case accessuq.PeriodReadRefused:
		return realtimeperiod.VMReadFailureRetained
	case accessuq.PeriodReadMalformed:
		return realtimeperiod.VMReadFailureMalformed
	}
	return realtimeperiod.VMReadFailureUnavailable
}

// pointSize is what one point takes in the read's points: a realtimeinput.Point, its labels the series' one slice,
// shared.
const pointSize = uint64(unsafe.Sizeof(realtimeinput.Point{}))

// labelBytes is what one series' labels take, names and values, held once for all its points.
func labelBytes(metric string, labels []realtimeinput.Label) uint64 {
	bytes := uint64(len(metric)) + uint64(len(labels))*uint64(unsafe.Sizeof(realtimeinput.Label{}))
	for _, label := range labels {
		bytes += uint64(len(label.Name) + len(label.Value))
	}
	return bytes
}

// projected is a series' labels as its storage holds them, less any of no value, sorted by name, and its salt, kept
// apart when it carries one. Which of them are of the series' identity is the group's dataset contract's to say
// (execution.DeriveSeriesIdentity, realtimeperiod.PointDimensions), as it says it of the same series queried: one
// list of the labels the storage adds, so a series read here is the series the polled read names (016 B14 section
// 3.1).
func projected(stored map[string]string) ([]realtimeinput.Label, int64, bool) {
	labels := make([]realtimeinput.Label, 0, len(stored))
	var salt int64
	salted := false
	for name, value := range stored {
		if name == execution.SaltLabel {
			if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
				salt, salted = parsed, true
			}
			continue
		}
		if value == "" {
			continue
		}
		labels = append(labels, realtimeinput.Label{Name: name, Value: value})
	}
	sort.Slice(labels, func(i, j int) bool { return labels[i].Name < labels[j].Name })
	return labels, salt, salted
}

// pieceSalts is the salts a piece of a group split by salt holds, none for any other group.
func pieceSalts(shard execution.ShardRef) []int {
	if shard.Dimension != execution.SaltDimension || shard.Count <= 1 {
		return nil
	}
	salts := make([]int, 0, execution.SaltValues/shard.Count+1)
	for salt := 0; salt < execution.SaltValues; salt++ {
		if execution.SaltPiece(salt, shard.Count) == shard.Index {
			salts = append(salts, salt)
		}
	}
	return salts
}

// Unhealthy is whether group's channel is not healthy as a period closes, without asking the aggregation link
// (realtimeperiod.ChannelHealth): its channel record's phase not Ok, else its topic silent; "" when neither.
func (crosscheck *Crosscheck) Unhealthy(ctx context.Context, group realtimeperiod.RealtimeGroupRef,
	partitions map[int32]realtimeinput.PartitionProgress, known bool, now time.Time) string {
	switch {
	case crosscheck.phaseNotOK(ctx, group):
		return realtimeperiod.VMReadTriggerPhaseNotOK
	case topicSilent(partitions, known, now):
		return realtimeperiod.VMReadTriggerTopicSilent
	}
	return ""
}

var _ realtimeperiod.ChannelHealth = (*Crosscheck)(nil)
