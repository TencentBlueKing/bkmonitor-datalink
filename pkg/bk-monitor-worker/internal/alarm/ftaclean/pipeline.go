// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package ftaclean

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"time"

	"github.com/Shopify/sarama"
	"github.com/cstockton/go-conv"
	"github.com/jmespath/go-jmespath"
	"golang.org/x/time/rate"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	json "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

type table struct {
	record  func(map[string]any, map[string]any) error
	targets []destination
}

type destination struct {
	cluster uint
	topic   string
}

type pipeline struct {
	recordErrors     *rate.Limiter
	restarts         failureWindow
	dropEmptyMetrics bool
	id               int
	batchKey         string
	items            *jmespath.JMESPath
	tables           []table
	slots            slots
}

func compile(spec *config.FTAInputConfig, capacity slots) (*pipeline, error) {
	key := "data"
	if v, exists := spec.Option["flat_batch_key"]; exists {
		var ok bool
		key, ok = v.(string)
		if !ok {
			return nil, fmt.Errorf("invalid flat batch field for DataID %d", spec.DataID)
		}
	}
	items, err := jmespath.Compile(key)
	if err != nil {
		return nil, err
	}
	p := &pipeline{id: spec.DataID, batchKey: key, items: items, slots: capacity, recordErrors: rate.NewLimiter(rate.Every(time.Minute), 1), dropEmptyMetrics: conv.Bool(spec.Option["drop_empty_metrics"])}
	for _, rt := range spec.ResultTableList {
		record, err := newAlertRecord(rt.ResultTable, spec.Option, rt)
		if err != nil {
			return nil, err
		}
		t := table{record: record}
		for _, ship := range rt.ShipperList {
			if ship.ClusterType != "kafka" {
				return nil, fmt.Errorf("FTA result table %s requires a Kafka destination", rt.ResultTable)
			}
			target, err := readEndpoint(ship)
			if err != nil {
				return nil, err
			}
			t.targets = append(t.targets, destination{target.cluster.ClusterId, target.topic})
		}
		if len(t.targets) > 0 {
			p.tables = append(p.tables, t)
		}
	}
	if len(p.tables) == 0 {
		return nil, fmt.Errorf("no enabled Kafka result table for DataID %d", spec.DataID)
	}
	return p, nil
}

type cleanedEvent struct {
	table int
	value []byte
}

// A batch item overlays the GSE envelope; the item can itself supply the inner data field.
type batchItem struct {
	envelope map[string]any
	item     any
}

func (p *pipeline) decode(raw []byte) ([]batchItem, error) {
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	value, err := p.items.Search(envelope)
	if err != nil {
		return nil, err
	}
	items, _ := value.([]any)
	result := make([]batchItem, len(items))
	for i, item := range items {
		result[i] = batchItem{envelope, item}
	}
	return result, nil
}

func (p *pipeline) clean(ctx context.Context, msgs []*sarama.ConsumerMessage) (map[uint][]*sarama.ProducerMessage, error) {
	id := strconv.Itoa(p.id)
	wait := slotWait.WithLabelValues(id)
	decoded := make([][]batchItem, len(msgs))
	err := p.slots.run(ctx, len(msgs), 4, wait, func(start, end int) {
		for i := start; i < end; i++ {
			events, err := p.decode(msgs[i].Value)
			if err != nil {
				discarded.WithLabelValues(id, "decode").Inc()
				if p.recordErrors.Allow() {
					logger.Warnf("FTA DataID %d decode failed at partition %d offset %d", p.id, msgs[i].Partition, msgs[i].Offset)
				}
				continue
			}
			decoded[i] = events
		}
	})
	if err != nil {
		return nil, err
	}
	var events []batchItem
	for _, items := range decoded {
		events = append(events, items...)
	}
	expanded.WithLabelValues(id).Add(float64(len(events)))
	rows := make([][]cleanedEvent, len(events))
	err = p.slots.run(ctx, len(events), 16, wait, func(start, end int) {
		for i := start; i < end; i++ {
			item, ok := events[i].item.(map[string]any)
			if !ok {
				discarded.WithLabelValues(id, "flatten").Inc()
				continue
			}
			flat := maps.Clone(events[i].envelope)
			flat[p.batchKey] = item
			maps.Copy(flat, item)
			for j, t := range p.tables {
				result := make(map[string]any)
				if err := t.record(flat, result); err != nil {
					discarded.WithLabelValues(id, "transform").Inc()
					continue
				}
				if skipOutput(result, p.dropEmptyMetrics) {
					discarded.WithLabelValues(id, "filtered").Inc()
					continue
				}
				value, err := json.Marshal(result)
				if err != nil {
					discarded.WithLabelValues(id, "encode").Inc()
					continue
				}
				rows[i] = append(rows[i], cleanedEvent{j, value})
			}
		}
	})
	if err != nil {
		return nil, err
	}
	outputs := make(map[uint][]*sarama.ProducerMessage)
	for _, row := range rows {
		for _, event := range row {
			for _, dest := range p.tables[event.table].targets {
				outputs[dest.cluster] = append(outputs[dest.cluster], &sarama.ProducerMessage{Topic: dest.topic, Key: sarama.StringEncoder(""), Value: sarama.ByteEncoder(event.value)})
			}
		}
	}
	return outputs, nil
}

// Kafka's Transfer backend skips records with exclusively nil metrics. FTA
// normally emits flat alerts without a metrics field.
func skipOutput(row map[string]any, dropEmpty bool) bool {
	metrics, ok := row["metrics"].(map[string]any)
	if !ok || len(metrics) == 0 {
		return dropEmpty
	}
	for _, v := range metrics {
		if v != nil {
			return false
		}
	}
	return true
}
