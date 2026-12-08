// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cmdbcache

import (
	"sort"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/spf13/cast"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/metrics"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// 主机物理位置与负载均衡写成 host_info_relation 的标签，和主机名一样不经扩展字段白名单。
// CMDB 里这些只是主机的字段，层级也由主机字段推出，所以不建独立资源和关系，要节点的读方按标签合成。
const (
	labelRackID      = "rack_id"
	labelRackName    = "rack_name"
	labelIdcUnitID   = "idc_unit_id"
	labelIdcUnitName = "idc_unit_name"
	labelIdcID       = "idc_id"
	labelSubZoneID   = "sub_zone_id"
	labelSubZoneName = "sub_zone_name"
	labelIdcCityID   = "idc_city_id"
	labelIdcCityName = "idc_city_name"
	labelClbVip      = "clb_vip"

	// maxClbVips 一台主机写进标签的 VIP 个数上限，超过的按字典序截掉并计数
	maxClbVips = 64
)

var physicalFactory = promauto.With(metrics.Registry)

var physicalConflicts = physicalFactory.NewCounterVec(prometheus.CounterOpts{
	Name: "bmw_cmdb_host_physical_conflicts_total",
	Help: "Hosts whose physical parent ID differs from the first host seen with the same child ID in one business build, by parent layer.",
}, []string{"layer"})

var clbVipTruncated = physicalFactory.NewCounter(prometheus.CounterOpts{
	Name: "bmw_cmdb_host_clb_vip_truncated_total",
	Help: "Hosts whose clb_vip list exceeded the per-host limit and was truncated.",
})

var physicalValueUnsupported = physicalFactory.NewCounterVec(prometheus.CounterOpts{
	Name: "bmw_cmdb_host_physical_value_unsupported_total",
	Help: "Host physical attribute values from CMDB that are not nil but cannot be read as a string (a list, an object), by CMDB field; such a value is treated as no value.",
}, []string{"field"})

// physicalValue 把 CMDB 自定义属性 field 的值转成字符串，nil、空白都当作没有值。字符串、数字、布尔照常转换；
// 列表、对象这类转不出字符串的形状也当作没有值，但按字段计数（field 是 8 个固定的 CMDB 属性名），
// 某个环境把属性配成列表类型时一读就能定位。
// 已知限制：CMDB 响应经 JSON 解码进 any 时数字是 float64，超过 2^53 的整数会丢精度；机架、机房这类 ID
// 不到这个量级，需要时再在响应解码处改用 json.Number。
func physicalValue(field string, v any) string {
	if v == nil {
		return ""
	}
	s, err := cast.ToStringE(v)
	if err != nil {
		physicalValueUnsupported.WithLabelValues(field).Inc()
		return ""
	}
	return strings.TrimSpace(s)
}

// normalizeClbVips 按逗号拆开，去掉空白和空项，去重、排序后用逗号接回；超过上限时截断
func normalizeClbVips(raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	seen := make(map[string]struct{})
	vips := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		vip := strings.TrimSpace(part)
		if vip == "" {
			continue
		}
		if _, ok := seen[vip]; ok {
			continue
		}
		seen[vip] = struct{}{}
		vips = append(vips, vip)
	}
	sort.Strings(vips)
	truncated := false
	if len(vips) > maxClbVips {
		vips = vips[:maxClbVips]
		truncated = true
	}
	return strings.Join(vips, ","), truncated
}

// hostPhysicalLabels 主机的物理位置与负载均衡标签，空值不写；全空时返回 nil
func hostPhysicalLabels(h *AlarmHostInfo) map[string]string {
	vips, truncated := normalizeClbVips(h.ClbVip)
	if truncated {
		clbVipTruncated.Inc()
	}
	pairs := [...][2]string{
		{labelRackID, strings.TrimSpace(h.RackId)},
		{labelRackName, h.Rack},
		{labelIdcUnitID, h.IdcUnitId},
		{labelIdcUnitName, strings.TrimSpace(h.IdcUnitName)},
		{labelIdcID, h.IdcId},
		{labelSubZoneID, h.SubZoneId},
		{labelSubZoneName, h.SubZone},
		{labelIdcCityID, h.IdcCityId},
		{labelIdcCityName, h.IdcCityName},
		{labelClbVip, vips},
	}
	var labels map[string]string
	for _, pair := range pairs {
		if pair[1] == "" {
			continue
		}
		if labels == nil {
			labels = make(map[string]string, len(pairs)+1)
		}
		labels[pair[0]] = pair[1]
	}
	return labels
}

// physicalChain 机架往上的层级，读方合成实体时从机架起逐层往上，遇到第一个空 ID 截断
var physicalChain = [...]string{labelRackID, labelIdcUnitID, labelIdcID, labelSubZoneID, labelIdcCityID}

// physicalConflictChecker 统计同一业务内上层字段不一致：同一个子层 ID 在不同主机上对应了不同的父层 ID。
// 序列照实写出，数据由 CMDB 负责方修；计数让读方合成出多个父节点时能一读定位。
type physicalConflictChecker struct {
	parents map[string]map[string]string // 父层 -> 子层 ID -> 第一次看到的父层 ID
	counts  map[string]int
}

func newPhysicalConflictChecker() *physicalConflictChecker {
	return &physicalConflictChecker{
		parents: make(map[string]map[string]string),
		counts:  make(map[string]int),
	}
}

func (c *physicalConflictChecker) add(labels map[string]string) {
	for i := 1; i < len(physicalChain); i++ {
		child, parent := labels[physicalChain[i-1]], labels[physicalChain[i]]
		if child == "" || parent == "" {
			return
		}
		layer := physicalChain[i]
		seen, ok := c.parents[layer]
		if !ok {
			seen = make(map[string]string)
			c.parents[layer] = seen
		}
		first, ok := seen[child]
		if !ok {
			seen[child] = parent
			continue
		}
		if first != parent {
			c.counts[layer]++
		}
	}
}

// report 写计数；有冲突时每个业务每次构建只打一行日志
func (c *physicalConflictChecker) report(bizID int) {
	if len(c.counts) == 0 {
		return
	}
	for layer, n := range c.counts {
		physicalConflicts.WithLabelValues(layer).Add(float64(n))
	}
	logger.Warnf("[cmdb_relation] biz %d host physical parent conflicts by layer: %v", bizID, c.counts)
}
