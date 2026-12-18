// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package bkpipe_multi

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastic/beats/libbeat/beat"
	"github.com/elastic/beats/libbeat/common"
	"github.com/elastic/beats/libbeat/outputs"
	"github.com/elastic/beats/libbeat/publisher"
)

type slowConnectClient struct {
	entered chan struct{}
	release chan struct{}
	closed  atomic.Int64
}

func (c *slowConnectClient) Connect() error {
	close(c.entered)
	<-c.release
	return nil
}

func (c *slowConnectClient) Close() error {
	c.closed.Add(1)
	return nil
}

func (c *slowConnectClient) Publish(publisher.Batch) error { return nil }
func (c *slowConnectClient) String() string                { return "slow-connect" }

func resetClientsRegistryForTest() {
	mutex.Lock()
	taskRegistry = map[string]string{}
	outputRegistry = map[string]*output{}
	clientsClosing = false
	clientsCloseCh = make(chan struct{})
	mutex.Unlock()
}

func TestCloseOutputClientsUnblocksSlowConnectOutsideLock(t *testing.T) {
	resetClientsRegistryForTest()
	t.Cleanup(resetClientsRegistryForTest)

	const outName = "test_slow_custom_out"
	entered := make(chan struct{})
	release := make(chan struct{})
	outputs.RegisterType(outName, func(im outputs.IndexManager, info beat.Info, stats outputs.Observer, cfg *common.Config) (outputs.Group, error) {
		return outputs.Success(1, 0, &slowConnectClient{entered: entered, release: release})
	})

	rawCfg, err := common.NewConfigFrom(map[string]interface{}{
		outName: map[string]interface{}{"foo": "bar"},
	})
	if err != nil {
		t.Fatalf("NewConfigFrom failed: %v", err)
	}
	var nsCfg common.ConfigNamespace
	if err := rawCfg.Unpack(&nsCfg); err != nil {
		t.Fatalf("Unpack ConfigNamespace failed: %v", err)
	}
	if err := RegisterTaskOutput("task-1", nsCfg); err != nil {
		t.Fatalf("RegisterTaskOutput failed: %v", err)
	}
	hash, err := HashRawConfig(nsCfg)
	if err != nil {
		t.Fatalf("HashRawConfig failed: %v", err)
	}

	loadErrCh := make(chan error, 1)
	go func() {
		_, lErr := LoadOutputClient(hash, nil, beat.Info{}, nil)
		loadErrCh <- lErr
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("LoadOutputClient did not enter Connect")
	}

	// CloseOutputClients must complete quickly without being blocked by the 30s Connect lock.
	start := time.Now()
	CloseOutputClients()
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("CloseOutputClients blocked for %s", elapsed)
	}

	select {
	case lErr := <-loadErrCh:
		if lErr == nil {
			t.Fatal("expected canceled LoadOutputClient error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LoadOutputClient did not unblock on CloseOutputClients")
	}

	close(release)
}
