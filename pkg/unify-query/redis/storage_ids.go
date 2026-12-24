// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package redis

import (
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metric"
)

// storageFullScanInterval 是订阅期间整库 SCAN 的兜底周期。写方可能只写 key 不发通知
// （例如先登记单个集群、等下一轮全量刷新再通知），这些 key 最迟在这个周期内被读到。
var storageFullScanInterval = 10 * time.Minute

// storageIDState 记录订阅期间可信的存储 ID 集合，使重载只按 ID 读取，不扫描整个库。
//
// 存储 key 所在的库常与其他业务共用，SCAN 的代价与整库 key 数成正比，与匹配到多少无关。
// 写方每次发布的 storage_ids 是全量集合，所以订阅存活且没有漏消息时，按这些 ID 读取
// 与扫描结果相同；不在集合里的 ID 按已删除处理。拿不准时退回整库扫描。
type storageIDState struct {
	mu       sync.Mutex
	watchers int
	// ids 为 nil 表示未知；空切片表示写方确认没有任何存储。
	ids []string
	// stamp 是已采用的通知里的 timestamp，用于忽略第二个订阅收到的重复通知。
	stamp float64
	// version 在每次采用通知或要求重新扫描时递增，使并发中的扫描结果不覆盖更新的状态。
	version uint64
	// rescan 非空时下一次读取必须整库扫描，值为原因。
	rescan   string
	lastScan time.Time
	now      func() time.Time
}

func (st *storageIDState) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

// storageReadPlan 是一次读取的方式：read 为 metric.StorageReadByIDs 时按 ids 读取，否则整库扫描，
// 扫描成功后调用 scanned，失败后调用 scanFailed。
type storageReadPlan struct {
	ids     []string
	version uint64
	read    string
	claimed time.Time
}

func (st *storageIDState) plan() storageReadPlan {
	st.mu.Lock()
	defer st.mu.Unlock()
	p := storageReadPlan{version: st.version}
	switch {
	case st.watchers == 0:
		p.read = metric.StorageReadScanUnwatched
	case st.ids == nil:
		p.read = metric.StorageReadScanInitial
	case st.rescan != "":
		p.read = st.rescan
	case st.clock().Sub(st.lastScan) >= storageFullScanInterval:
		p.read = metric.StorageReadScanPeriodic
		// 两个消费者的周期调和几乎同时触发：先占住本轮，另一个按 ID 读；扫描失败时放回。
		st.lastScan = st.clock()
		p.claimed = st.lastScan
	default:
		p.ids, p.read = st.ids, metric.StorageReadByIDs
	}
	return p
}

// scanned 采用一次成功的整库扫描结果，期间状态有变化则丢弃。
func (st *storageIDState) scanned(p storageReadPlan, ids []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	// 订阅建立或断开都会递增 version，所以未订阅时扫到的集合不会延续到之后的订阅。
	if st.version != p.version {
		return
	}
	slices.Sort(ids)
	st.ids = ids
	st.rescan = ""
	st.lastScan = st.clock()
}

// scanFailed 让周期兜底在下一次读取时重试；其他原因的 rescan 本来就保留着。
func (st *storageIDState) scanFailed(p storageReadPlan) {
	if p.read != metric.StorageReadScanPeriodic {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastScan.Equal(p.claimed) {
		st.lastScan = time.Time{}
	}
}

func (st *storageIDState) watcherStarted() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.watchers++
	if st.watchers == 1 {
		// 订阅之前的 ID 集合可能已漏掉通知，订阅建立后重新扫描一次。
		st.ids = nil
		st.version++
	}
}

func (st *storageIDState) watcherStopped() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.watchers--
	if st.watchers == 0 {
		st.ids = nil
		st.version++
	}
}

// resubscribed 处理断线重连后的重新订阅：断开期间的通知已丢失。
func (st *storageIDState) resubscribed() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.rescan = metric.StorageReadScanResubscribed
	st.version++
}

// notified 采用一条存储变更通知。payload 必须是 {"storage_ids": [...], "timestamp": <秒>}，
// storage_ids 为全量集合，元素是整数或非空字符串；不认识的形状退回整库扫描。
func (st *storageIDState) notified(payload string) {
	ids, stamp, ok := parseStorageNotification(payload)
	st.mu.Lock()
	defer st.mu.Unlock()
	switch {
	case !ok:
		st.rescan = metric.StorageReadScanUnrecognized
	case stamp > st.stamp:
		st.ids = ids
		st.stamp = stamp
		st.rescan = ""
	case st.ids != nil && slices.Equal(ids, st.ids):
		// 另一个订阅已采用的同一条通知。
		return
	default:
		// 不比已采用的通知新，却列出不同的集合：写方时钟回拨或两个订阅交错，以扫描为准。
		st.rescan = metric.StorageReadScanConflict
	}
	st.version++
}

func parseStorageNotification(payload string) ([]string, float64, bool) {
	var body struct {
		StorageIDs *[]any   `json:"storage_ids"`
		Timestamp  *float64 `json:"timestamp"`
	}
	if err := json.Unmarshal([]byte(payload), &body); err != nil || body.StorageIDs == nil || body.Timestamp == nil {
		return nil, 0, false
	}
	ids := make([]string, 0, len(*body.StorageIDs))
	for _, raw := range *body.StorageIDs {
		switch id := raw.(type) {
		case string:
			if id == "" {
				return nil, 0, false
			}
			ids = append(ids, id)
		case float64:
			if id < 0 || id != math.Trunc(id) || id > 1<<53 {
				return nil, 0, false
			}
			ids = append(ids, strconv.FormatInt(int64(id), 10))
		default:
			return nil, 0, false
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), *body.Timestamp, true
}
