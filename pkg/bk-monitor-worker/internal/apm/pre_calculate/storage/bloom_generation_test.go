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
	"encoding/binary"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	boom "github.com/tylertreat/BoomFilters"

	monitorLogger "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

func TestAPMBloomClassicLayerSelection(t *testing.T) {
	capacities := []uint{10_000_000, 5_000_000, 2_500_000, 1_250_000, 625_000}
	for _, tt := range []struct {
		name string
		rate float64
		want []uint
	}{
		{"default", 0.01, []uint{10_000_000, 625_000}},
		{"alternate geometry", 0.02, []uint{10_000_000, 2_500_000, 1_250_000, 625_000}},
		{"different redundant layers", 0.005, []uint{10_000_000, 5_000_000}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, classicBloomCapacities(capacities, tt.rate))
		})
	}
	noDivisors := []uint{17, 13, 11}
	require.Equal(t, noDivisors, classicBloomCapacities(noDivisors, 0.01))

	large := []uint{10_000_000, 5_000_000, 1_000_000_000}
	if uint64(boom.OptimalM(large[2], 0.01)) > 1<<32 {
		require.Equal(t, large, classicBloomCapacities(large, 0.01))
	}
}

func TestAPMBloomClassicLayerSelectionMatchesAllLayers(t *testing.T) {
	const rate = 0.01
	// A small configuration with the production divisibility pattern.
	capacities := []uint{2064, 1032, 516, 258, 129}
	layers := func(caps []uint) []boom.Filter {
		generation := make([]boom.Filter, 0, len(caps))
		for _, capacity := range caps {
			generation = append(generation, boom.NewBloomFilter(capacity, rate))
		}
		return generation
	}
	original := &LayersCapDecreaseOverlapBloom{front: &bloomGeneration{filters: layers(capacities)}}
	candidate := &LayersCapDecreaseOverlapBloom{front: &bloomGeneration{filters: layers(classicBloomCapacities(capacities, rate))}}

	for i := uint64(0); i < 825; i++ {
		item := BloomStorageData{Key: bloomProbeKey(i)}
		require.NoError(t, original.Add(item))
		require.NoError(t, candidate.Add(item))
	}
	for i := uint64(0); i < 825; i++ {
		key := bloomProbeKey(i)
		requireBloomMembership(t, original, key, true)
		requireBloomMembership(t, candidate, key, true)
	}
	falsePositives := 0
	rejectedByLastLayer := 0
	for i := uint64(1 << 48); i < (1<<48)+200_000; i++ {
		key := bloomProbeKey(i)
		want, _ := original.Exist(key)
		got, _ := candidate.Exist(key)
		if want != got {
			t.Fatalf("query %d differs, full=%v and reduced=%v", i, want, got)
		}
		if want {
			falsePositives++
		} else if original.front.filters[0].Test([]byte(key)) {
			rejectedByLastLayer++
		}
	}
	require.Positive(t, falsePositives)
	require.Positive(t, rejectedByLastLayer)
}

// The mixed first half distributes the deterministic synthetic trace IDs.
func bloomProbeKey(i uint64) string {
	mixed := i + 0x9e3779b97f4a7c15
	mixed = (mixed ^ (mixed >> 30)) * 0xbf58476d1ce4e5b9
	mixed = (mixed ^ (mixed >> 27)) * 0x94d049bb133111eb
	var key [16]byte
	binary.BigEndian.PutUint64(key[:8], mixed^(mixed>>31))
	binary.BigEndian.PutUint64(key[8:], i)
	return string(key[:])
}

func TestAPMBloomBootstrapKeepsStableLayers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	operator, err := newLayersCapDecreaseBloomClient("test", ctx, BloomOptions{
		fpRate:                    0.01,
		normalOverlapBloomOptions: OverlapBloomOptions{resetDuration: 2 * time.Hour},
		layersCapDecreaseBloomOptions: LayersCapDecreaseBloomOptions{
			cap: 2064, layers: 5, divisor: 2,
		},
	})
	require.NoError(t, err)
	bloom := operator.(*LayersCapDecreaseOverlapBloom)
	require.Len(t, bloom.front.filters, 5)
	for _, filter := range bloom.front.filters {
		require.IsType(t, &boom.StableBloomFilter{}, filter)
	}
	classicLayers := bloom.newClassic()
	require.Len(t, classicLayers, 2)
	for _, filter := range classicLayers {
		require.IsType(t, &boom.BloomFilter{}, filter)
	}
}

func TestAPMBloomIdleGenerationsAdvanceWithoutAllocation(t *testing.T) {
	var allocations atomic.Int32
	bloom, clock, cancel, done := startBloomTest(t, func() []boom.Filter {
		allocations.Add(1)
		return newBloomTestLayers()
	})
	require.NoError(t, bloom.Add(BloomStorageData{Key: "bootstrap"}))

	clock.step(t)
	clock.step(t)
	clock.step(t)
	clock.step(t)
	clock.step(t)
	clock.next(t)
	require.Zero(t, allocations.Load())
	requireBloomMembership(t, bloom, "bootstrap", false)

	require.NoError(t, bloom.Add(BloomStorageData{Key: "first write after two rotations"}))
	require.EqualValues(t, 2, allocations.Load())
	requireBloomMembership(t, bloom, "first write after two rotations", true)
	cancel()
	awaitBloomTest(t, done)
	require.Nil(t, bloom.after)
}

func TestAPMBloomOverlapWritesBothGenerations(t *testing.T) {
	var allocations atomic.Int32
	bloom, clock, cancel, done := startBloomTest(t, func() []boom.Filter {
		allocations.Add(1)
		filters := newBloomTestLayers()
		filters[0].Add([]byte("after only"))
		return filters
	})
	require.NoError(t, bloom.Add(BloomStorageData{Key: "old only"}))
	clock.step(t)
	next := clock.next(t)
	require.Zero(t, allocations.Load())
	require.NoError(t, bloom.Add(BloomStorageData{Key: "both"}))
	require.NoError(t, bloom.Add(BloomStorageData{Key: "second overlapping write"}))
	require.EqualValues(t, 1, allocations.Load())
	requireBloomMembership(t, bloom, "after only", false)
	requireBloomMembership(t, bloom, "old only", true)
	requireBloomMembership(t, bloom, "both", true)

	close(next.fire)
	clock.next(t)
	requireBloomMembership(t, bloom, "old only", false)
	requireBloomMembership(t, bloom, "after only", true)
	requireBloomMembership(t, bloom, "both", true)
	requireBloomMembership(t, bloom, "second overlapping write", true)

	cancel()
	awaitBloomTest(t, done)
}

func TestAPMBloomDelayedFirstWriteCanCrossPromotion(t *testing.T) {
	allocationStarted := make(chan struct{})
	finishAllocation := make(chan struct{})
	var allocations atomic.Int32
	bloom, clock, cancel, done := startBloomTest(t, func() []boom.Filter {
		if allocations.Add(1) == 1 {
			close(allocationStarted)
			<-finishAllocation
		}
		return newBloomTestLayers()
	})
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(finishAllocation) }) }
	t.Cleanup(finish)

	clock.step(t)
	next := clock.next(t)
	added := make(chan error, 1)
	go func() { added <- bloom.Add(BloomStorageData{Key: "first hot trace"}) }()
	awaitBloomTest(t, allocationStarted)
	close(next.fire)
	clock.next(t)

	// The lookup and promotion complete even while the promoted Classic
	// generation's first-write allocation is in progress.
	requireBloomMembership(t, bloom, "first hot trace", false)
	finish()
	select {
	case err := <-added:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("first write did not finish after allocation")
	}
	require.EqualValues(t, 1, allocations.Load())
	requireBloomMembership(t, bloom, "first hot trace", true)
	cancel()
	awaitBloomTest(t, done)
}

func TestAPMBloomCanceledFirstWriteDoesNotPublish(t *testing.T) {
	allocationStarted := make(chan struct{})
	finishAllocation := make(chan struct{})
	bloom, clock, cancel, done := startBloomTest(t, func() []boom.Filter {
		close(allocationStarted)
		<-finishAllocation
		return newBloomTestLayers()
	})
	var finishOnce sync.Once
	finish := func() { finishOnce.Do(func() { close(finishAllocation) }) }
	t.Cleanup(finish)

	require.NoError(t, bloom.Add(BloomStorageData{Key: "before cancellation"}))
	clock.step(t)
	clock.next(t)
	pending := bloom.after
	added := make(chan error, 1)
	go func() { added <- bloom.Add(BloomStorageData{Key: "during cancellation"}) }()
	awaitBloomTest(t, allocationStarted)

	cancel()
	awaitBloomTest(t, done)
	finish()
	select {
	case err := <-added:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("canceled write did not leave the Bloom filter")
	}

	require.Nil(t, bloom.after)
	require.Nil(t, pending.filters)
	requireBloomMembership(t, bloom, "before cancellation", true)
	requireBloomMembership(t, bloom, "during cancellation", false)
}

func TestAPMBloomConcurrentFirstWritesAllocateOnce(t *testing.T) {
	var allocations atomic.Int32
	allocating := make(chan struct{})
	bloom, clock, cancel, done := startBloomTest(t, func() []boom.Filter {
		if allocations.Add(1) == 1 {
			close(allocating)
		}
		return newBloomTestLayers()
	})
	clock.step(t)
	promote := clock.next(t)

	var writers sync.WaitGroup
	for writer := uint64(0); writer < 8; writer++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := uint64(0); i < 32; i++ {
				key := bloomProbeKey(writer*32 + i)
				_ = bloom.Add(BloomStorageData{Key: key})
				_, _ = bloom.Exist(key)
			}
		}()
	}
	awaitBloomTest(t, allocating)
	close(promote.fire)
	clock.next(t)
	writers.Wait()
	require.EqualValues(t, 1, allocations.Load())
	for i := uint64(0); i < 8*32; i++ {
		requireBloomMembership(t, bloom, bloomProbeKey(i), true)
	}

	cancel()
	awaitBloomTest(t, done)
}

type bloomTestTick struct {
	delay time.Duration
	fire  chan struct{}
}

type bloomTestClock chan bloomTestTick

func (c bloomTestClock) wait(ctx context.Context, delay time.Duration) bool {
	tick := bloomTestTick{delay: delay, fire: make(chan struct{})}
	select {
	case c <- tick:
	case <-ctx.Done():
		return false
	}
	select {
	case <-tick.fire:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func (c bloomTestClock) next(t *testing.T) bloomTestTick {
	t.Helper()
	select {
	case tick := <-c:
		require.Equal(t, time.Hour, tick.delay)
		return tick
	case <-time.After(5 * time.Second):
		t.Fatal("Bloom rotation did not request its next phase")
		return bloomTestTick{}
	}
}

func (c bloomTestClock) step(t *testing.T) {
	t.Helper()
	close(c.next(t).fire)
}

func startBloomTest(t *testing.T, newClassic func() []boom.Filter) (
	*LayersCapDecreaseOverlapBloom, bloomTestClock, context.CancelFunc, <-chan struct{},
) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bloom := &LayersCapDecreaseOverlapBloom{
		front:      &bloomGeneration{filters: newBloomTestLayers()},
		newClassic: newClassic,
		logger:     monitorLogger.With(),
	}
	clock := make(bloomTestClock)
	done := make(chan struct{})
	go func() {
		defer close(done)
		bloom.rotate(ctx, 2*time.Hour, clock.wait)
	}()
	return bloom, clock, cancel, done
}

func newBloomTestLayers() []boom.Filter {
	return []boom.Filter{boom.NewBloomFilter(4096, 0.01)}
}

func awaitBloomTest(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Bloom operation did not finish")
	}
}

func requireBloomMembership(t *testing.T, bloom *LayersCapDecreaseOverlapBloom, key string, want bool) {
	t.Helper()
	got, err := bloom.Exist(key)
	require.NoError(t, err)
	require.Equal(t, want, got)
}
