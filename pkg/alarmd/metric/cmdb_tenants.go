// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package metric

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// CMDBIndexUsable is the state of an index that can be decided on.
	CMDBIndexUsable = "usable"
	// MaxCMDBTenantSeries bounds the tenants with series of their own.
	MaxCMDBTenantSeries = 100
)

// CMDBTenantReading is whether one tenant's CMDB index cannot be decided on.
type CMDBTenantReading struct {
	Tenant   string
	Degraded bool
}

// cmdbTenantCollector reads every tenant's index at scrape time, so a
// tenant's state changes whole and one let go of leaves no series behind.
type cmdbTenantCollector struct {
	mu       sync.Mutex
	source   func() []CMDBTenantReading
	degraded *prometheus.Desc
}

func newCMDBTenantCollector() *cmdbTenantCollector {
	name := func(suffix string) string { return prometheus.BuildFQName("", metricSubsystem, suffix) }
	return &cmdbTenantCollector{
		degraded: prometheus.NewDesc(name("cmdb_tenant_index_degraded"),
			"1 while a tenant's CMDB host index cannot be decided on, 0 while it can, by tenant: the default tenant's "+
				"is also cmdb_host_index_degraded, by reason. At most 100 tenants, the default first, then those that "+
				"cannot be decided on.", []string{"bk_tenant_id"}, nil),
	}
}

// SetCMDBTenantSource binds the collector to the tenants' indexes, the
// default tenant's first.
func (r *Recorder) SetCMDBTenantSource(source func() []CMDBTenantReading) {
	if r == nil || r.phaseTwo.cmdbTenants == nil {
		return
	}
	r.phaseTwo.cmdbTenants.mu.Lock()
	r.phaseTwo.cmdbTenants.source = source
	r.phaseTwo.cmdbTenants.mu.Unlock()
}

func (c *cmdbTenantCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.degraded
}

func (c *cmdbTenantCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	source := c.source
	c.mu.Unlock()
	var readings []CMDBTenantReading
	if source != nil {
		readings = source()
	}
	written := 0
	for _, usable := range []bool{false, true} {
		for index, reading := range readings {
			// The default tenant's in the first pass whatever its state.
			if first := index == 0 || reading.Degraded; first == usable || written == MaxCMDBTenantSeries {
				continue
			}
			written++
			degraded := 0.0
			if reading.Degraded {
				degraded = 1
			}
			ch <- prometheus.MustNewConstMetric(c.degraded, prometheus.GaugeValue, degraded, reading.Tenant)
		}
	}
}
