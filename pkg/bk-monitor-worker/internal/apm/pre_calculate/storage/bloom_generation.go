// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is
// distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the
// License for the specific language governing permissions and limitations under the License.

package storage

import (
	"context"
	"fmt"
	"sync"
	"time"

	boom "github.com/tylertreat/BoomFilters"
	"go.uber.org/zap"

	monitorLogger "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// LayersCapDecreaseOverlapBloom rotates all layers for a DataID together.
type LayersCapDecreaseOverlapBloom struct {
	// BoomFilters' Test and Add both mutate each filter's hash state.
	mu         sync.Mutex
	front      *bloomGeneration
	after      *bloomGeneration
	stopped    bool
	newClassic func() []boom.Filter
	logger     monitorLogger.Logger
}

type bloomGeneration struct {
	// A Classic generation is logically empty until its first write.
	filters []boom.Filter
	init    sync.Once
}

func (l *LayersCapDecreaseOverlapBloom) Add(data BloomStorageData) error {
	key := []byte(data.Key)
	for pending := l.addIfReady(key); pending != nil; pending = l.addIfReady(key) {
		pending.init.Do(func() {
			// Allocate outside the lock. The clock can advance and readers can
			// still query the current generation during first-write allocation.
			filters := l.newClassic()
			l.mu.Lock()
			active := !l.stopped && (pending == l.front || pending == l.after)
			if active {
				pending.filters = filters
			}
			l.mu.Unlock()
			if active {
				l.logger.Infof("overlap bloom allocated %d classic layers on first write", len(filters))
			}
		})
	}
	return nil
}

// addIfReady returns the active generation that needs allocation, or adds the
// key while both generations are fixed under the lock.
func (l *LayersCapDecreaseOverlapBloom) addIfReady(key []byte) *bloomGeneration {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.stopped || l.front == nil {
		return nil
	}
	if l.front.filters == nil {
		return l.front
	}
	if l.after != nil && l.after.filters == nil {
		return l.after
	}

	for _, filter := range l.front.filters {
		filter.Add(key)
	}
	if l.after != nil {
		for _, filter := range l.after.filters {
			filter.Add(key)
		}
	}
	return nil
}

func (l *LayersCapDecreaseOverlapBloom) Exist(originKey string) (bool, error) {
	key := []byte(originKey)
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.front == nil {
		return true, nil
	}
	if l.front.filters == nil {
		return false, nil
	}
	for _, filter := range l.front.filters {
		if !filter.Test(key) {
			return false, nil
		}
	}
	return true, nil
}

// classicBloomCapacities removes layers that cannot change the AND result.
// Each classic layer uses the same hash, probe count and keys in this generation.
// If a retained bit count is divisible by a smaller bit count, taking the
// smaller modulus after the larger one gives the same probes as taking it directly.
func classicBloomCapacities(capacities []uint, fpRate float64) []uint {
	retained := make([]uint, 0, len(capacities))
	bitCounts := make([]uint, 0, len(capacities))
	for _, capacity := range capacities {
		bitCount := boom.OptimalM(capacity, fpRate)
		// BoomFilters narrows write positions to uint32. The same-position
		// proof only applies when every position fits in that representation.
		if uint64(bitCount) > 1<<32 {
			return capacities
		}
		redundant := false
		for _, larger := range bitCounts {
			if larger%bitCount == 0 {
				redundant = true
				break
			}
		}
		if !redundant {
			retained = append(retained, capacity)
			bitCounts = append(bitCounts, bitCount)
		}
	}
	return retained
}

func newLayersCapDecreaseBloomClient(dataId string, ctx context.Context, options BloomOptions) (BloomOperator, error) {
	layerOptions := options.layersCapDecreaseBloomOptions
	bloom := &LayersCapDecreaseOverlapBloom{
		logger: monitorLogger.With(zap.String("name", "overlapBloom"), zap.String("dataId", dataId)),
	}
	if layerOptions.layers <= 0 {
		return bloom, nil
	}

	resetDuration := options.normalOverlapBloomOptions.resetDuration
	if resetDuration/2 <= 0 {
		return nil, fmt.Errorf("invalid bloom reset duration %s", resetDuration)
	}
	if layerOptions.divisor <= 0 {
		return nil, fmt.Errorf("invalid bloom capacity divisor %d", layerOptions.divisor)
	}
	fpRate := options.fpRate
	if !(fpRate > 0 && fpRate < 1) {
		return nil, fmt.Errorf("invalid bloom false positive rate %g", fpRate)
	}

	capacities := make([]uint, layerOptions.layers)
	capacity := layerOptions.cap
	for i := range capacities {
		if capacity <= 0 {
			return nil, fmt.Errorf("invalid bloom capacity %d at layer %d", capacity, i+1)
		}
		capacities[i] = uint(capacity)
		capacity /= layerOptions.divisor
	}
	// Stable layers decay independently. Keep every configured layer at startup.
	stable := make([]boom.Filter, 0, len(capacities))
	for _, capacity := range capacities {
		stable = append(stable, boom.NewDefaultStableBloomFilter(capacity, fpRate))
	}
	bloom.front = &bloomGeneration{filters: stable}

	classicCapacities := classicBloomCapacities(capacities, fpRate)
	bloom.newClassic = func() []boom.Filter {
		generation := make([]boom.Filter, 0, len(classicCapacities))
		for _, capacity := range classicCapacities {
			generation = append(generation, boom.NewBloomFilter(capacity, fpRate))
		}
		return generation
	}
	go bloom.rotate(ctx, resetDuration, waitBloomPhase)
	return bloom, nil
}

func (l *LayersCapDecreaseOverlapBloom) rotate(
	ctx context.Context, resetDuration time.Duration, wait func(context.Context, time.Duration) bool,
) {
	idleDuration := resetDuration / 2
	overlapDuration := resetDuration - idleDuration
	defer func() {
		l.mu.Lock()
		l.stopped = true
		l.after = nil
		l.mu.Unlock()
	}()

	for wait(ctx, idleDuration) {
		l.mu.Lock()
		if ctx.Err() != nil {
			l.mu.Unlock()
			return
		}
		l.after = &bloomGeneration{}
		l.mu.Unlock()
		l.logger.Infof("overlap bloom opened after generation")

		// The overlap starts with publication, even for a generation with no writes.
		if !wait(ctx, overlapDuration) {
			return
		}
		l.mu.Lock()
		if ctx.Err() != nil {
			l.mu.Unlock()
			return
		}
		l.front, l.after = l.after, nil
		l.mu.Unlock()
		l.logger.Infof("overlap bloom promoted after generation")
	}
}

func waitBloomPhase(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
