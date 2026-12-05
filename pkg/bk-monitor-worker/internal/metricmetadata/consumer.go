// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT

package metricmetadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Shopify/sarama"
	mysqlDriver "github.com/go-sql-driver/mysql"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	utilsKafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

const maxFlushConcurrency = 4

var errFatalConfig = errors.New("fatal metric metadata configuration")

// activeServices tracks live MetricMetaSvc instances so PurgeDeletedMetrics can
// invalidate their in-memory group cache after committing to MySQL.
var activeServices = struct {
	sync.Mutex
	items map[*MetricMetaSvc]struct{}
}{items: make(map[*MetricMetaSvc]struct{})}

func registerService(svc *MetricMetaSvc) {
	activeServices.Lock()
	activeServices.items[svc] = struct{}{}
	activeServices.Unlock()
}

func unregisterService(svc *MetricMetaSvc) {
	activeServices.Lock()
	delete(activeServices.items, svc)
	activeServices.Unlock()
}

func invalidateActiveGroup(groupID uint) {
	activeServices.Lock()
	for svc := range activeServices.items {
		svc.InvalidateGroup(groupID)
	}
	activeServices.Unlock()
}

// applyBackend is the minimal interface used by the consumer loop (implemented by MetricMetaSvc).
type applyBackend interface {
	ResetCache()
	LoadMetricRoutes(context.Context) (map[uint]MetricRoute, error)
	Apply(context.Context, uint, []ReportRecord, time.Time) (ApplyStats, error)
}

// routeCache caches enabled DataID -> MetricRoute mappings and refreshes every interval.
type routeCache struct {
	mu       sync.RWMutex
	routes   map[uint]MetricRoute
	loadedAt time.Time
	loaded   bool
}

func (c *routeCache) ensureFresh(ctx context.Context, loader applyBackend, interval time.Duration, now time.Time) error {
	c.mu.RLock()
	fresh := c.loaded && now.Sub(c.loadedAt) < interval
	c.mu.RUnlock()
	if fresh {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded && now.Sub(c.loadedAt) < interval {
		return nil
	}
	routes, err := loader.LoadMetricRoutes(ctx)
	if err != nil {
		if c.loaded {
			metrics.MetricMetaDBErrorsTotal.WithLabelValues("routes", mysqlErrorCode(err)).Inc()
			logger.Warnf("metric metadata route refresh failed; keeping stale routes err=%v", err)
			retryDelay := min(interval, 30*time.Second)
			c.loadedAt = now.Add(-interval + retryDelay)
			return nil
		}
		return err
	}
	c.routes = routes
	c.loadedAt = now
	c.loaded = true
	return nil
}

func (c *routeCache) lookup(dataID uint) (MetricRoute, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	r, ok := c.routes[dataID]
	return r, ok
}

// RunStandalone consumes the DataID configured at the fixed Consul key until ctx is canceled.
func RunStandalone(ctx context.Context) error {
	return Run(ctx, 0)
}

// GetTaskDimension identifies the singleton daemon task backed by the configured Consul key.
func GetTaskDimension(_ []byte) string {
	return resolvedConsulKey()
}

// Run consumes one metadata DataID from Kafka and persists reports to MySQL.
// Runtime failures (DB/Kafka/Consul transient errors or missing tables) back off with jitter and reconnect.
func Run(ctx context.Context, dataID uint) error {
	if ctx == nil {
		return errors.New("metric metadata context is required")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	baseRetry := optionsFromConfig().RetryInterval
	if baseRetry <= 0 {
		baseRetry = DefaultOptions().RetryInterval
	}
	maxRetry := max(baseRetry, time.Minute)
	backoff := baseRetry

	waitRetry := func(d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := time.Now()
		err := runOnce(ctx, &dataID)
		if err == nil || ctx.Err() != nil || errors.Is(err, errFatalConfig) {
			return err
		}
		if time.Since(started) >= time.Minute {
			backoff = baseRetry
		}
		delay := jitterDuration(backoff)
		logger.Warnf("metric metadata runtime failure; retrying dataid=%d retry_in=%s err=%v", dataID, delay, err)
		if err := waitRetry(delay); err != nil {
			return err
		}
		backoff = min(backoff*2, maxRetry)
	}
}

func jitterDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	// +/-20% jitter to avoid thundering-herd reconnects.
	spread := int64(d) / 5
	if spread <= 0 {
		return d
	}
	return time.Duration(int64(d) - spread + rand.Int64N(2*spread+1))
}

func runOnce(ctx context.Context, dataID *uint) error {
	opts := optionsFromConfig()
	if err := opts.Validate(); err != nil {
		return fmt.Errorf("%w: %v", errFatalConfig, err)
	}
	db, err := openMySQL(ctx, opts.DBTimeout)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			logger.Warnf("metric metadata MySQL close failed err=%v", closeErr)
		}
	}()

	svc := NewMetricMetaSvc(db, opts)
	if err := svc.CheckSchema(ctx); err != nil {
		if !isTableMissing(err) {
			return err
		}
		logger.Warnf("metric metadata tables are missing (MySQL 1146); continuing in degraded mode: %v", err)
	}

	kafkaCtx, cancelKafka := context.WithTimeout(ctx, opts.DBTimeout)
	kafkaCfg, err := LoadConsulConfig(kafkaCtx)
	cancelKafka()
	if err != nil {
		return err
	}
	if *dataID != 0 && kafkaCfg.DataID != *dataID {
		return fmt.Errorf("%w: metric metadata Consul DataID %d does not match task DataID %d", errFatalConfig, kafkaCfg.DataID, *dataID)
	}
	*dataID = kafkaCfg.DataID

	registerService(svc)
	defer unregisterService(svc)

	logger.Infof("metric metadata consumer initialized dataid=%d topic=%s", *dataID, kafkaCfg.Topic)
	return consumeKafka(ctx, *dataID, kafkaCfg, opts, svc)
}

func openMySQL(ctx context.Context, timeout time.Duration) (*sql.DB, error) {
	dsn := mysqlDriver.NewConfig()
	dsn.User = config.StorageMysqlUser
	dsn.Passwd = config.StorageMysqlPassword
	dsn.Net = "tcp"
	dsn.Addr = net.JoinHostPort(config.StorageMysqlHost, strconv.Itoa(config.StorageMysqlPort))
	dsn.DBName = config.StorageMysqlDbName
	dsn.ParseTime = true
	dsn.ClientFoundRows = true
	dsn.Loc = time.Local
	dsn.Timeout = timeout
	dsn.ReadTimeout = timeout
	dsn.WriteTimeout = timeout
	dsn.Params = map[string]string{"charset": config.StorageMysqlCharset}

	db, err := sql.Open("mysql", dsn.FormatDSN())
	if err != nil {
		return nil, err
	}
	db.SetMaxIdleConns(config.StorageMysqlMaxIdleConnections)
	db.SetMaxOpenConns(config.StorageMysqlMaxOpenConnections)
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(2 * time.Minute)
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	err = db.PingContext(pingCtx)
	cancel()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect metric metadata MySQL: %w", err)
	}
	return db, nil
}

func consumeKafka(ctx context.Context, dataID uint, kafkaCfg ConsulConfig, opts Options, backend applyBackend) error {
	saramaCfg := sarama.NewConfig()
	saramaCfg.Version = sarama.V0_10_2_0
	saramaCfg.ChannelBufferSize = 1
	if opts.KafkaOffsetReset == kafkaOffsetOldest {
		saramaCfg.Consumer.Offsets.Initial = sarama.OffsetOldest
	} else {
		saramaCfg.Consumer.Offsets.Initial = sarama.OffsetNewest
	}
	saramaCfg.Consumer.Return.Errors = true
	saramaCfg.Net.DialTimeout = opts.DBTimeout
	saramaCfg.Net.ReadTimeout = opts.DBTimeout
	saramaCfg.Net.WriteTimeout = opts.DBTimeout
	saramaCfg.Consumer.Group.Rebalance.Timeout = opts.DrainTimeout + 2*opts.DBTimeout
	if kafkaCfg.Username != "" {
		saramaCfg.Net.SASL.Enable = true
		saramaCfg.Net.SASL.User = kafkaCfg.Username
		saramaCfg.Net.SASL.Password = kafkaCfg.Password
		saramaCfg.Net.SASL.Mechanism = sarama.SASLTypeSCRAMSHA512
		saramaCfg.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient {
			return &utilsKafka.XDGSCRAMClient{HashGeneratorFcn: utilsKafka.SHA512}
		}
	}

	group, err := sarama.NewConsumerGroup(kafkaCfg.Brokers, opts.ConsumerGroup, saramaCfg)
	if err != nil {
		return fmt.Errorf("create metric metadata Kafka group: %w", err)
	}
	consumeCtx, cancel := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	failures := make(chan error, 1)
	go func() {
		defer close(watchDone)
		for err := range group.Errors() {
			if err != nil {
				select {
				case failures <- err:
				default:
				}
				cancel()
			}
		}
	}()
	defer func() {
		cancel()
		if closeErr := group.Close(); closeErr != nil {
			logger.Warnf("metric metadata Kafka consumer group close failed dataid=%d err=%v", dataID, closeErr)
		}
		<-watchDone
	}()

	groupFailure := func() error {
		select {
		case groupErr := <-failures:
			return fmt.Errorf("consume metric metadata Kafka group: %w", groupErr)
		default:
			return nil
		}
	}

	h := &consumerHandler{
		dataID:  strconv.FormatUint(uint64(dataID), 10),
		opts:    opts,
		backend: backend,
		routes:  &routeCache{},
		now:     time.Now,
	}
	for consumeCtx.Err() == nil {
		err := group.Consume(consumeCtx, []string{kafkaCfg.Topic}, h)
		if h.err != nil {
			return fmt.Errorf("process metric metadata: %w", h.err)
		}
		if err != nil {
			if groupErr := groupFailure(); groupErr != nil {
				return groupErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("consume metric metadata: %w", err)
		}
	}
	if groupErr := groupFailure(); groupErr != nil {
		return groupErr
	}
	return ctx.Err()
}

type consumerHandler struct {
	dataID  string
	opts    Options
	backend applyBackend
	routes  *routeCache
	now     func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	msgCh  chan *sarama.ConsumerMessage
	done   chan struct{}
	err    error
}

func (h *consumerHandler) Setup(session sarama.ConsumerGroupSession) error {
	h.backend.ResetCache()
	h.ctx, h.cancel = context.WithCancel(session.Context())
	h.msgCh = make(chan *sarama.ConsumerMessage, h.opts.QueueSize)
	h.done = make(chan struct{})
	h.err = nil
	go func() {
		defer close(h.done)
		h.err = h.loop(session)
		if h.err != nil {
			h.cancel()
		}
	}()
	return nil
}

func (h *consumerHandler) ConsumeClaim(_ sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	for {
		select {
		case msg, ok := <-claim.Messages():
			if !ok {
				return nil
			}
			select {
			case h.msgCh <- msg:
			case <-h.ctx.Done():
				return nil
			}
		case <-h.ctx.Done():
			return nil
		}
	}
}

func (h *consumerHandler) Cleanup(sarama.ConsumerGroupSession) error {
	h.cancel()
	<-h.done
	return h.err
}

// loop owns all batching, routing, DB Apply calls and offset marking in a single goroutine.
func (h *consumerHandler) loop(session sarama.ConsumerGroupSession) error {
	var pendingMsgs []*sarama.ConsumerMessage
	byGroup := make(map[uint][]ReportRecord)
	recordCount := 0
	batchBytes := 0

	var timer *time.Timer
	var timerC <-chan time.Time
	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer = nil
		timerC = nil
	}
	defer stopTimer()

	flush := func(ctx context.Context) error {
		if len(pendingMsgs) == 0 {
			return nil
		}
		now := h.now()
		groups := make([]uint, 0, len(byGroup))
		for gid := range byGroup {
			groups = append(groups, gid)
		}
		sort.Slice(groups, func(i, j int) bool { return groups[i] < groups[j] })

		batchStats := make([]ApplyStats, len(groups))
		if len(groups) == 1 {
			stats, err := h.backend.Apply(ctx, groups[0], byGroup[groups[0]], now)
			if err != nil {
				return err
			}
			batchStats[0] = stats
		} else if len(groups) > 1 {
			flushCtx, cancelFlush := context.WithCancel(ctx)
			defer cancelFlush()
			sem := make(chan struct{}, min(len(groups), maxFlushConcurrency))
			var wg sync.WaitGroup
			var firstErr error
			var errOnce sync.Once
			for i, gid := range groups {
				if err := flushCtx.Err(); err != nil {
					errOnce.Do(func() { firstErr = err })
					break
				}
				recs := byGroup[gid]
				sem <- struct{}{}
				wg.Add(1)
				go func(idx int, groupID uint, groupRecs []ReportRecord) {
					defer wg.Done()
					defer func() { <-sem }()
					if err := flushCtx.Err(); err != nil {
						errOnce.Do(func() { firstErr = err })
						return
					}
					stats, err := h.backend.Apply(flushCtx, groupID, groupRecs, now)
					if err != nil {
						errOnce.Do(func() {
							firstErr = err
							cancelFlush()
						})
						return
					}
					batchStats[idx] = stats
				}(i, gid, recs)
			}
			wg.Wait()
			if firstErr != nil {
				return firstErr
			}
		}
		// Mark offsets and record metrics only after every group in the batch commits.
		for _, msg := range pendingMsgs {
			session.MarkMessage(msg, "")
		}
		for _, stats := range batchStats {
			if stats.Applied > 0 {
				metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "applied").Add(float64(stats.Applied))
			}
			if stats.Cached > 0 {
				metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "cached").Add(float64(stats.Cached))
			}
			for reason, n := range stats.Dropped {
				metrics.MetricMetaDroppedTotal.WithLabelValues(h.dataID, reason).Add(float64(n))
				metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "dropped").Add(float64(n))
			}
		}
		clear(pendingMsgs)
		pendingMsgs = pendingMsgs[:0]
		clear(byGroup)
		recordCount = 0
		batchBytes = 0
		stopTimer()
		return nil
	}

	// decodeMsg decodes msg once and records decode/validation drop metrics so drain retries never double-count.
	decodeMsg := func(msg *sarama.ConsumerMessage) ([]ReportRecord, bool) {
		records, dropped, firstInvalid, err := DecodeMessage(msg.Value)
		if err != nil {
			metrics.MetricMetaDroppedTotal.WithLabelValues(h.dataID, "decode_failed").Inc()
			metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "dropped").Inc()
			logger.Warnf("metric metadata message decode failed dataid=%s bytes=%d err=%v", h.dataID, len(msg.Value), err)
			pendingMsgs = append(pendingMsgs, msg)
			batchBytes += len(msg.Value)
			if timer == nil {
				timer = time.NewTimer(h.opts.BatchWait)
				timerC = timer.C
			}
			return nil, false
		}
		for reason, n := range dropped {
			metrics.MetricMetaDroppedTotal.WithLabelValues(h.dataID, reason).Add(float64(n))
			metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "dropped").Add(float64(n))
		}
		if len(dropped) > 0 {
			logger.Warnf("metric metadata records dropped dataid=%s dropped=%v first_invalid=%q", h.dataID, dropped, firstInvalid)
		}
		return records, true
	}

	enqueueDecoded := func(ctx context.Context, msg *sarama.ConsumerMessage, records []ReportRecord) error {
		routed, err := h.routeRecords(ctx, records)
		if err != nil {
			return err
		}
		if len(pendingMsgs) == 0 && timer == nil {
			timer = time.NewTimer(h.opts.BatchWait)
			timerC = timer.C
		}
		pendingMsgs = append(pendingMsgs, msg)
		batchBytes += len(msg.Value)
		for _, r := range routed {
			byGroup[r.GroupID] = append(byGroup[r.GroupID], r)
			recordCount++
		}
		return nil
	}

	// drain flushes only already-aggregated pendingMsgs so rebalances complete quickly;
	// messages left unread in msgCh are unmarked and will be replayed by the next session.
	drain := func(retryMsg *sarama.ConsumerMessage, retryRecords []ReportRecord) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(session.Context()), h.opts.DrainTimeout)
		defer cancel()
		if retryMsg != nil {
			if err := enqueueDecoded(ctx, retryMsg, retryRecords); err != nil {
				return err
			}
		}
		return flush(ctx)
	}

	for {
		select {
		case msg, ok := <-h.msgCh:
			if !ok {
				return drain(nil, nil)
			}
			records, decoded := decodeMsg(msg)
			if decoded {
				if err := enqueueDecoded(h.ctx, msg, records); err != nil {
					if h.ctx.Err() != nil {
						return drain(msg, records)
					}
					return err
				}
			}
			if recordCount >= h.opts.BatchSize || batchBytes >= h.opts.BatchBytes {
				if err := flush(h.ctx); err != nil {
					if h.ctx.Err() != nil {
						return drain(nil, nil)
					}
					return err
				}
			}
		case <-timerC:
			if err := flush(h.ctx); err != nil {
				if h.ctx.Err() != nil {
					return drain(nil, nil)
				}
				return err
			}
		case <-h.ctx.Done():
			return drain(nil, nil)
		}
	}
}

func (h *consumerHandler) routeRecords(ctx context.Context, records []ReportRecord) ([]ReportRecord, error) {
	if len(records) == 0 {
		return nil, nil
	}
	if !h.opts.Enabled {
		n := float64(len(records))
		metrics.MetricMetaDroppedTotal.WithLabelValues(h.dataID, "disabled").Add(n)
		metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "dropped").Add(n)
		return nil, nil
	}
	if err := h.routes.ensureFresh(ctx, h.backend, h.opts.RouteRefreshInterval, h.now()); err != nil {
		metrics.MetricMetaDBErrorsTotal.WithLabelValues("routes", mysqlErrorCode(err)).Inc()
		return nil, fmt.Errorf("refresh metric routes: %w", err)
	}
	accepted := make([]ReportRecord, 0, len(records))
	for _, r := range records {
		route, ok := h.routes.lookup(r.DataID)
		if !ok {
			metrics.MetricMetaDroppedTotal.WithLabelValues(h.dataID, "unknown_dataid").Inc()
			metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "dropped").Inc()
			continue
		}
		if !route.Enabled {
			metrics.MetricMetaDroppedTotal.WithLabelValues(h.dataID, "disabled").Inc()
			metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "dropped").Inc()
			continue
		}
		if (r.TenantID != "" && route.TenantID != r.TenantID) || (r.BizID != 0 && route.BizID != r.BizID) {
			metrics.MetricMetaDroppedTotal.WithLabelValues(h.dataID, "source_mismatch").Inc()
			metrics.MetricMetaRecordsTotal.WithLabelValues(h.dataID, "dropped").Inc()
			continue
		}
		r.GroupID = route.GroupID
		accepted = append(accepted, r)
	}
	return accepted, nil
}
