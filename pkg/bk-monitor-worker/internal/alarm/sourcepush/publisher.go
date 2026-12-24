// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sourcepush

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync"

	"github.com/Shopify/sarama"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/alarm/alertsource"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/models/storage"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/service"
)

// Receivers on a tenant's Kafka cluster share one producer.
type publisher struct {
	mu       sync.RWMutex
	producer sarama.AsyncProducer
	send     func(context.Context, []*sarama.ProducerMessage, bool) error
}

func openPublisher(cluster *storage.ClusterInfo) (*publisher, error) {
	meta, err := service.NewClusterInfoSvc(cluster).ConsulConfig()
	if err != nil {
		return nil, err
	}
	cfg, err := service.KafkaProducerConfig(meta.ClusterConfig, meta.AuthInfo)
	if err != nil {
		return nil, err
	}
	cfg.Metadata.Full = false
	addr := net.JoinHostPort(cluster.DomainName, strconv.Itoa(int(cluster.Port)))
	p, err := sarama.NewAsyncProducer([]string{addr}, cfg)
	if err != nil {
		return nil, err
	}
	return &publisher{producer: p, send: alertsource.KafkaSender(p)}, nil
}

func (p *publisher) publish(ctx context.Context, messages []*sarama.ProducerMessage, ignore bool) error {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.send == nil {
		return errors.New("receiver no longer active")
	}
	return p.send(ctx, messages, ignore)
}

func (p *publisher) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.send = nil
	p.producer.AsyncClose()
}
