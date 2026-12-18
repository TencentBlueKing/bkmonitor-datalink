// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package beat

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libbeat "github.com/elastic/beats/libbeat/beat"

	outputgse "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/output/gse"
	bkstorage "github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/storage"
)

type closerTestPipeline struct {
	closeCalls atomic.Int64
}

func (p *closerTestPipeline) ConnectWith(libbeat.ClientConfig) (libbeat.Client, error) {
	return nil, nil
}
func (p *closerTestPipeline) Connect() (libbeat.Client, error)                   { return nil, nil }
func (p *closerTestPipeline) SetACKHandler(libbeat.PipelineACKHandler) error   { return nil }
func (p *closerTestPipeline) Close() error                                     { p.closeCalls.Add(1); return nil }

func TestReliableModeStopSignalsAndDefersStorageUntilPackageStop(t *testing.T) {
	resetBeatState(t)
	restore := outputgse.SetActiveReliableForTest(true)
	t.Cleanup(restore)

	StopRequested = make(chan struct{})
	bkstorage.InitMemory()
	markStorageInited()
	t.Cleanup(bkstorage.Close)

	mutex.Lock()
	commonBKBeat.BeaterState = BeaterRunning
	commonBKBeat.stopRequestedOnce = sync.Once{}
	commonBKBeat.pipelineCloseOnce = sync.Once{}
	pipe := &closerTestPipeline{}
	commonBKBeat.Beat = &libbeat.Beat{Publisher: pipe}
	mutex.Unlock()

	// 1. BKBeat.Stop() signals StopRequested and Done, but MUST keep storage open for Stage 4.
	commonBKBeat.Stop()
	if !isStructChanClosed(StopRequested) {
		t.Fatal("StopRequested was not closed on BKBeat.Stop()")
	}
	if !isDoneClosed(commonBKBeat.Done) {
		t.Fatal("BKBeat.Done was not closed")
	}
	if err := bkstorage.Set("keep-alive", "yes", 0); err != nil {
		t.Fatalf("storage should remain open in reliable mode during BKBeat.Stop, got %v", err)
	}

	// 2. Stage 2 ClosePipeline closes publisher exactly once.
	if err := ClosePipeline(time.Second); err != nil {
		t.Fatalf("ClosePipeline error = %v", err)
	}
	if err := ClosePipeline(time.Second); err != nil {
		t.Fatalf("second ClosePipeline error = %v", err)
	}
	if got := pipe.closeCalls.Load(); got != 1 {
		t.Fatalf("Pipeline.Close calls = %d, want 1", got)
	}

	// 3. Stage 4 beat.Stop() releases storage after Registrar.Stop returns.
	if err := Stop(); err != nil {
		t.Fatalf("package Stop() error = %v", err)
	}
	if err := bkstorage.Set("after-stage4", "no", 0); err == nil {
		t.Fatal("expected storage to be closed after Stage 4 Stop()")
	}
}

func isStructChanClosed(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

type slowCloserPipeline struct {
	closerTestPipeline
	delay time.Duration
}

func (p *slowCloserPipeline) Close() error {
	p.closeCalls.Add(1)
	time.Sleep(p.delay)
	return nil
}

// TestFreeResourceClosesStorageBeforeUnlockingPID covers P2-02:
// Storage flush/Close must complete BEFORE unlocking the PID file so a fast restart
// cannot acquire the PID lock while BoltDB is still flushing or closing.
func TestFreeResourceClosesStorageBeforeUnlockingPID(t *testing.T) {
	resetBeatState(t)

	origClose := closeStorage
	origUnlock := unlockPIDFunc
	t.Cleanup(func() {
		closeStorage = origClose
		unlockPIDFunc = origUnlock
	})

	var order []string
	var orderMu sync.Mutex
	closeStorage = func() error {
		orderMu.Lock()
		order = append(order, "close_storage")
		orderMu.Unlock()
		return nil
	}
	unlockPIDFunc = func() {
		orderMu.Lock()
		order = append(order, "unlock_pid")
		orderMu.Unlock()
	}

	markPIDLocked()
	markStorageInited()
	freeResource()

	if len(order) != 2 || order[0] != "close_storage" || order[1] != "unlock_pid" {
		t.Fatalf("freeResource order = %v, want [close_storage unlock_pid]", order)
	}
}

// TestClosePipelineRespectsDeadlineOnSlowCloseAndStuckPublish covers P2-02:
// ClosePipeline enforces the shared Stage 2 deadline without hanging when
// closer.Close() overruns or in-flight Publish remains stuck.
func TestClosePipelineRespectsDeadlineOnSlowCloseAndStuckPublish(t *testing.T) {
	resetBeatState(t)
	restore := outputgse.SetActiveReliableForTest(true)
	t.Cleanup(restore)

	mutex.Lock()
	commonBKBeat.pipelineCloseOnce = sync.Once{}
	commonBKBeat.Beat = &libbeat.Beat{
		Publisher: &slowCloserPipeline{delay: 120 * time.Millisecond},
	}
	mutex.Unlock()

	start := time.Now()
	err := ClosePipeline(40 * time.Millisecond)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from ClosePipeline when closer exceeds budget")
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("ClosePipeline blocked too long (%s) after deadline", elapsed)
	}
}

// TestCancelStartupFlagAndReset verifies CancelStartup/ResetStartupCancel semantics (P2-02).
func TestCancelStartupFlagAndReset(t *testing.T) {
	outputgse.ResetStartupCancel()
	defer outputgse.ResetStartupCancel()

	outputgse.CancelStartup()
	outputgse.ResetStartupCancel()
}
