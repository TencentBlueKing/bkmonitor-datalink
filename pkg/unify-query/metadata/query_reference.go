// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/set"
)

func SetQueryReference(ctx context.Context, reference QueryReference) {
	md.set(ctx, QueryReferenceKey, reference)
	return
}

func GetQueryReference(ctx context.Context) QueryReference {
	r, ok := md.get(ctx, QueryReferenceKey)
	if ok {
		if v, ok := r.(QueryReference); ok {
			return v
		}
	}
	return nil
}

func (q *Query) DataReload(data map[string]any) {
	if data == nil {
		return
	}

	data[KeyTableID] = q.TableID
	data[KeyDataLabel] = q.DataLabel
	data[KeyTableUUID] = q.TableUUID()
}

// BaseTableUUID 返回仅包含 tableID + storageID + sliceID 的基础标识（用于旧游标兼容与前缀匹配）。
func (q *Query) BaseTableUUID() string {
	var l []string
	for _, s := range []string{
		q.TableID, q.StorageID, q.SliceID,
	} {
		if s != "" {
			l = append(l, s)
		}
	}
	return strings.Join(l, "|")
}

// BkSqlDBs 返回 BKSQL 查询涉及的排序后非空 DB 列表；未合并时回退到单表 DB。
func (q *Query) BkSqlDBs() []string {
	if len(q.DBs) > 0 {
		dbs := make([]string, 0, len(q.DBs))
		for _, db := range q.DBs {
			if db != "" {
				dbs = append(dbs, db)
			}
		}
		sort.Strings(dbs)
		return dbs
	}
	if q.DB != "" {
		return []string{q.DB}
	}
	return nil
}

// TableUUID 查询主体唯一标识：基础部分为 tableID + storageID + sliceID，
// Doris 直查追加物理库表，BKSQL 路径追加 DB 列表，避免同集群换表后游标 key 冲突。
func (q *Query) TableUUID() string {
	var l []string
	for _, s := range []string{
		q.TableID, q.StorageID, q.SliceID,
	} {
		if s != "" {
			l = append(l, s)
		}
	}

	if q.QueryBackend == DorisStorageType {
		l = append(l, DorisStorageType)
		for _, t := range q.DorisTables() {
			l = append(l, PhysicalTableSQL(t))
		}
	} else if q.StorageType == BkSqlStorageType || q.QueryBackend == BkSqlStorageType {
		if dbs := q.BkSqlDBs(); len(dbs) > 0 {
			l = append(l, BkSqlStorageType)
			l = append(l, dbs...)
		}
	}

	return strings.Join(l, "|")
}

// StorageUUID 获取存储唯一标识
// storageType 存储类型
// storageID 存储唯一标识
// storageName 集群名称
// measurementType 表类型
// timeField 内置时间配置
func (q *Query) StorageUUID() string {
	var l []string
	for _, s := range []any{
		q.StorageType, q.StorageID, q.StorageName, q.MeasurementType, q.TimeField, q.FieldAlias,
	} {
		switch ns := s.(type) {
		case string:
			if ns != "" {
				l = append(l, ns)
			}
		default:
			nt, _ := json.Marshal(ns)
			if len(nt) > 0 {
				l = append(l, string(nt))
			}
		}
	}
	for _, t := range []time.Time{q.RouteStart, q.RouteEnd, q.RouteQueryStart, q.RouteQueryEnd} {
		if !t.IsZero() {
			l = append(l, fmt.Sprintf("%d", t.UnixNano()))
		}
	}
	if q.RouteEndInclusive {
		l = append(l, "route-end-inclusive")
	}

	return strings.Join(l, "|")
}

// MetricLabels 获取真实指标名称
func (q *Query) MetricLabels(ctx context.Context) *prompb.Label {
	if GetQueryParams(ctx).IsReference {
		return nil
	}

	var (
		metrics    []string
		encodeFunc = GetFieldFormat(ctx).EncodeFunc()
	)

	if q.DataSource != "" {
		metrics = append(metrics, q.DataSource)
	}

	for _, n := range strings.Split(q.TableID, ".") {
		metrics = append(metrics, n)
	}
	metrics = append(metrics, q.Field)

	metricName := strings.Join(metrics, ":")
	if encodeFunc != nil {
		metricName = encodeFunc(metricName)
	}

	return &prompb.Label{
		Name:  labels.MetricName,
		Value: metricName,
	}
}

// CheckDruidQuery 判断是否是 druid 查询
func (q *Query) CheckDruidQuery(ctx context.Context, dims *set.Set[string]) bool {
	checkDims := set.New[string]([]string{"bk_obj_id", "bk_inst_id"}...)

	// 判断查询条件中是否有以上两个维度中的任意一个
	isDruid := func() bool {
		for _, conditions := range q.AllConditions {
			for _, con := range conditions {
				if checkDims.Existed(con.DimensionName) {
					return true
				}
			}
		}

		if dims.Intersection(checkDims).Size() > 0 {
			return true
		}

		return false
	}()

	// 如果是查询 druid 的数据，vt 名称需要进行替换
	if isDruid {

		replaceLabels := make(ReplaceLabels)

		// 替换 vmrt 的值
		oldVmRT := q.VmRt
		var newVmRT string
		if q.CmdbLevelVmRt != "" {
			newVmRT = q.CmdbLevelVmRt
		} else {
			newVmRT = strings.TrimSuffix(oldVmRT, MaDruidQueryRawSuffix) + MaDruidQueryCmdbSuffix
		}

		if newVmRT != oldVmRT {
			q.VmRt = newVmRT

			replaceLabels["result_table_id"] = ReplaceLabel{
				Source: oldVmRT,
				Target: newVmRT,
			}
		}

		q.VmCondition = ReplaceVmCondition(q.VmCondition, replaceLabels)
	}
	return isDruid
}
