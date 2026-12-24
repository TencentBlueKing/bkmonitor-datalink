// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sourcepull

import (
	"sync"

	"github.com/Shopify/sarama"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/service"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// Topics on the same cluster share a producer. Changed connection settings open a new one.
type kafkaEndpoint struct {
	tenant, address string
	clusterID       uint
	auth            service.AuthInfo
	tls, insecure   bool
	ca, cert, key   string
}

type pooledProducer struct {
	open  func() (sarama.SyncProducer, error)
	users int
}

type producerPool struct {
	mu      sync.Mutex
	entries map[kafkaEndpoint]*pooledProducer
}

// Each instance keeps one reference while it uses an endpoint.
type clusterWriter struct {
	pool     *producerPool
	endpoint kafkaEndpoint
	entry    *pooledProducer
}

func (w *clusterWriter) producer(endpoint kafkaEndpoint, meta service.ClusterInfoConsulConfig) (sarama.SyncProducer, error) {
	if w.entry == nil || w.endpoint != endpoint {
		w.release()
		w.pool.mu.Lock()
		entry := w.pool.entries[endpoint]
		if entry == nil {
			entry = &pooledProducer{open: sync.OnceValues(func() (sarama.SyncProducer, error) {
				cfg, err := service.KafkaProducerConfig(meta.ClusterConfig, meta.AuthInfo)
				if err != nil {
					return nil, err
				}
				return sarama.NewSyncProducer([]string{endpoint.address}, cfg)
			})}
			w.pool.entries[endpoint] = entry
		}
		entry.users++
		w.pool.mu.Unlock()
		w.entry, w.endpoint = entry, endpoint
	}
	producer, err := w.entry.open()
	if err != nil {
		w.release()
	}
	return producer, err
}

func (w *clusterWriter) release() {
	entry := w.entry
	if entry == nil {
		return
	}
	w.pool.mu.Lock()
	entry.users--
	last := entry.users == 0
	if last {
		delete(w.pool.entries, w.endpoint)
	}
	w.pool.mu.Unlock()
	w.entry = nil
	if last {
		producer, err := entry.open()
		if err != nil {
			return
		}
		if err := producer.Close(); err != nil {
			logger.Warnf("close alert source producer for cluster %d: %v", w.endpoint.clusterID, err)
		}
	}
}
