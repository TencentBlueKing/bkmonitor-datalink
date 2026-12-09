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
	"context"
	"sync"
	"time"

	"github.com/jinzhu/gorm"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/store/mysql"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/ingester/logging"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const refreshInterval = 30 * time.Second

type Operator struct{}

func (Operator) GetTaskDimension([]byte) string { return "alert-source-pull" }

func (Operator) Start(ctx context.Context, errors chan<- error, _ []byte) {
	session, err := mysql.OpenDBSession()
	if err != nil {
		select {
		case errors <- err:
		case <-ctx.Done():
		}
		return
	}
	run(ctx, session.DB, config.AlertSourcePullInstanceIDs)
}

// run discovers enabled HTTP pull instances and owns their polling loops until shutdown.
func run(ctx context.Context, db *gorm.DB, selected []int) {
	logging.GetLogger() // Initialize the shared HTTP poller logger before starting goroutines.
	active := map[int]context.CancelFunc{}
	producers := &producerPool{entries: make(map[kafkaEndpoint]*pooledProducer)}
	var workers sync.WaitGroup
	defer workers.Wait()
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		query := sources(db)
		if len(selected) > 0 {
			query = query.Where("i.id IN (?)", selected)
		}
		var ids []int
		if err := query.Pluck("i.id", &ids).Error; err != nil {
			logger.Errorf("discover alert sources: %v", err)
		} else {
			seen := make(map[int]bool, len(ids))
			for _, id := range ids {
				seen[id] = true
				if _, ok := active[id]; ok {
					continue
				}
				child, cancel := context.WithCancel(ctx)
				active[id] = cancel
				workers.Add(1)
				go func() {
					defer workers.Done()
					runInstance(child, db, id, producers)
				}()
			}
			for id, stop := range active {
				if !seen[id] {
					stop()
					delete(active, id)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runInstance(ctx context.Context, db *gorm.DB, id int, producers *producerPool) {
	cursor := pullCursor{out: clusterWriter{pool: producers}}
	defer cursor.out.release()
	for ctx.Err() == nil {
		start := time.Now()
		delay, err := cursor.once(ctx, db, id, start)
		if err != nil && ctx.Err() == nil {
			logger.Errorf("pull alert source instance %d: %v", id, err)
		}
		timer := time.NewTimer(time.Until(start.Add(delay)))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type pullCursor struct {
	out    clusterWriter
	dataID int
	last   time.Time
}

func (c *pullCursor) once(ctx context.Context, db *gorm.DB, id int, start time.Time) (time.Duration, error) {
	var i instance
	result := sources(db).Select("i.plugin_id, i.data_id, i.ingest_config, i.config_params").
		Where("i.id = ?", id).Scan(&i)
	if gorm.IsRecordNotFoundError(result.Error) {
		return refreshInterval, nil
	}
	if result.Error != nil || result.RowsAffected == 0 {
		return refreshInterval, result.Error
	}
	cfg, err := i.plugin()
	if err != nil {
		return refreshInterval, err
	}
	delay := time.Duration(cfg.Interval) * time.Second
	end := start.Truncate(delay)
	if c.dataID != i.DataID {
		c.last = end.Add(-delay)
		c.dataID = i.DataID
	}
	payload, err := pull(ctx, i, cfg, c.last, end)
	if err != nil {
		return delay, err
	}
	if err := c.out.publish(ctx, db, &payload); err != nil {
		return delay, err
	}
	c.last = end
	return delay, nil
}
