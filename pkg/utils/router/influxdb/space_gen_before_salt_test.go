// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package influxdb

import (
	"encoding/json"
	"testing"

	"github.com/tinylib/msgp/msgp"
)

// resultTableDetailBeforeSalt is ResultTableDetail and its generated UnmarshalMsg as they were before
// salt_switchovers, copied verbatim with the type renamed: the decoder a version without the field reads the local
// store with, for TestDetailWithSaltSwitchoversReadByTheVersionBefore.
type resultTableDetailBeforeSalt struct {
	PhysicalTables        map[string]PhysicalTable `json:"physical_tables,omitempty"`
	StorageId             int64                    `json:"storage_id"`
	StorageName           string                   `json:"storage_name"`
	StorageType           string                   `json:"storage_type"`
	StorageClusterRecords []Record                 `json:"storage_cluster_records"`
	ClusterName           string                   `json:"cluster_name"`
	DB                    string                   `json:"db"`
	TableId               string                   `json:"table_id"`
	Measurement           string                   `json:"measurement"`
	VmRt                  string                   `json:"vm_rt"`
	CmdbLevelVmRt         string                   `json:"cmdb_level_vm_rt"`
	Fields                []string                 `json:"fields"`
	FieldAlias            map[string]string        `json:"field_alias"` // 字段别名，key 为新字段，value 为老字段
	MeasurementType       string                   `json:"measurement_type"`
	BcsClusterID          string                   `json:"bcs_cluster_id"`
	DataLabel             string                   `json:"data_label"`
	TagsKey               []string                 `json:"tags_key"`
	DataId                int64                    `json:"bk_data_id"`
	SourceType            string                   `json:"source_type"`
	Labels                map[string]string        `json:"labels"` // 表标签，用于 __bk_query_label_selector_* / table_id_conditions 路由过滤
	Options               struct {
		// 自定义时间聚合字段
		TimeField TimeField `json:"time_field"`
		// db 是否拼接时间格式
		NeedAddTime bool `json:"need_add_time"`
	} `json:"options"`
}

func (z *resultTableDetailBeforeSalt) UnmarshalMsg(bts []byte) (o []byte, err error) {
	var field []byte
	_ = field
	var zb0001 uint32
	zb0001, bts, err = msgp.ReadMapHeaderBytes(bts)
	if err != nil {
		err = msgp.WrapError(err)
		return
	}
	for zb0001 > 0 {
		zb0001--
		field, bts, err = msgp.ReadMapKeyZC(bts)
		if err != nil {
			err = msgp.WrapError(err)
			return
		}
		switch msgp.UnsafeString(field) {
		case "PhysicalTables":
			var zb0002 uint32
			zb0002, bts, err = msgp.ReadMapHeaderBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "PhysicalTables")
				return
			}
			if z.PhysicalTables == nil {
				z.PhysicalTables = make(map[string]PhysicalTable, zb0002)
			} else if len(z.PhysicalTables) > 0 {
				for key := range z.PhysicalTables {
					delete(z.PhysicalTables, key)
				}
			}
			for zb0002 > 0 {
				var za0001 string
				var za0002 PhysicalTable
				zb0002--
				za0001, bts, err = msgp.ReadStringBytes(bts)
				if err != nil {
					err = msgp.WrapError(err, "PhysicalTables")
					return
				}
				bts, err = za0002.UnmarshalMsg(bts)
				if err != nil {
					err = msgp.WrapError(err, "PhysicalTables", za0001)
					return
				}
				z.PhysicalTables[za0001] = za0002
			}
		case "StorageId":
			z.StorageId, bts, err = msgp.ReadInt64Bytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "StorageId")
				return
			}
		case "StorageName":
			z.StorageName, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "StorageName")
				return
			}
		case "StorageType":
			z.StorageType, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "StorageType")
				return
			}
		case "StorageClusterRecords":
			var zb0003 uint32
			zb0003, bts, err = msgp.ReadArrayHeaderBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "StorageClusterRecords")
				return
			}
			if cap(z.StorageClusterRecords) >= int(zb0003) {
				z.StorageClusterRecords = (z.StorageClusterRecords)[:zb0003]
			} else {
				z.StorageClusterRecords = make([]Record, zb0003)
			}
			for za0003 := range z.StorageClusterRecords {
				bts, err = z.StorageClusterRecords[za0003].UnmarshalMsg(bts)
				if err != nil {
					err = msgp.WrapError(err, "StorageClusterRecords", za0003)
					return
				}
			}
		case "ClusterName":
			z.ClusterName, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "ClusterName")
				return
			}
		case "DB":
			z.DB, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "DB")
				return
			}
		case "TableId":
			z.TableId, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "TableId")
				return
			}
		case "Measurement":
			z.Measurement, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "Measurement")
				return
			}
		case "VmRt":
			z.VmRt, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "VmRt")
				return
			}
		case "CmdbLevelVmRt":
			z.CmdbLevelVmRt, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "CmdbLevelVmRt")
				return
			}
		case "Fields":
			var zb0004 uint32
			zb0004, bts, err = msgp.ReadArrayHeaderBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "Fields")
				return
			}
			if cap(z.Fields) >= int(zb0004) {
				z.Fields = (z.Fields)[:zb0004]
			} else {
				z.Fields = make([]string, zb0004)
			}
			for za0004 := range z.Fields {
				z.Fields[za0004], bts, err = msgp.ReadStringBytes(bts)
				if err != nil {
					err = msgp.WrapError(err, "Fields", za0004)
					return
				}
			}
		case "FieldAlias":
			var zb0005 uint32
			zb0005, bts, err = msgp.ReadMapHeaderBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "FieldAlias")
				return
			}
			if z.FieldAlias == nil {
				z.FieldAlias = make(map[string]string, zb0005)
			} else if len(z.FieldAlias) > 0 {
				for key := range z.FieldAlias {
					delete(z.FieldAlias, key)
				}
			}
			for zb0005 > 0 {
				var za0005 string
				var za0006 string
				zb0005--
				za0005, bts, err = msgp.ReadStringBytes(bts)
				if err != nil {
					err = msgp.WrapError(err, "FieldAlias")
					return
				}
				za0006, bts, err = msgp.ReadStringBytes(bts)
				if err != nil {
					err = msgp.WrapError(err, "FieldAlias", za0005)
					return
				}
				z.FieldAlias[za0005] = za0006
			}
		case "MeasurementType":
			z.MeasurementType, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "MeasurementType")
				return
			}
		case "BcsClusterID":
			z.BcsClusterID, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "BcsClusterID")
				return
			}
		case "DataLabel":
			z.DataLabel, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "DataLabel")
				return
			}
		case "TagsKey":
			var zb0006 uint32
			zb0006, bts, err = msgp.ReadArrayHeaderBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "TagsKey")
				return
			}
			if cap(z.TagsKey) >= int(zb0006) {
				z.TagsKey = (z.TagsKey)[:zb0006]
			} else {
				z.TagsKey = make([]string, zb0006)
			}
			for za0007 := range z.TagsKey {
				z.TagsKey[za0007], bts, err = msgp.ReadStringBytes(bts)
				if err != nil {
					err = msgp.WrapError(err, "TagsKey", za0007)
					return
				}
			}
		case "DataId":
			z.DataId, bts, err = msgp.ReadInt64Bytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "DataId")
				return
			}
		case "SourceType":
			z.SourceType, bts, err = msgp.ReadStringBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "SourceType")
				return
			}
		case "Labels":
			var zb0007 uint32
			zb0007, bts, err = msgp.ReadMapHeaderBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "Labels")
				return
			}
			if z.Labels == nil {
				z.Labels = make(map[string]string, zb0007)
			} else if len(z.Labels) > 0 {
				for key := range z.Labels {
					delete(z.Labels, key)
				}
			}
			for zb0007 > 0 {
				var za0008 string
				var za0009 string
				zb0007--
				za0008, bts, err = msgp.ReadStringBytes(bts)
				if err != nil {
					err = msgp.WrapError(err, "Labels")
					return
				}
				za0009, bts, err = msgp.ReadStringBytes(bts)
				if err != nil {
					err = msgp.WrapError(err, "Labels", za0008)
					return
				}
				z.Labels[za0008] = za0009
			}
		case "Options":
			var zb0008 uint32
			zb0008, bts, err = msgp.ReadMapHeaderBytes(bts)
			if err != nil {
				err = msgp.WrapError(err, "Options")
				return
			}
			for zb0008 > 0 {
				zb0008--
				field, bts, err = msgp.ReadMapKeyZC(bts)
				if err != nil {
					err = msgp.WrapError(err, "Options")
					return
				}
				switch msgp.UnsafeString(field) {
				case "TimeField":
					var zb0009 uint32
					zb0009, bts, err = msgp.ReadMapHeaderBytes(bts)
					if err != nil {
						err = msgp.WrapError(err, "Options", "TimeField")
						return
					}
					for zb0009 > 0 {
						zb0009--
						field, bts, err = msgp.ReadMapKeyZC(bts)
						if err != nil {
							err = msgp.WrapError(err, "Options", "TimeField")
							return
						}
						switch msgp.UnsafeString(field) {
						case "Name":
							z.Options.TimeField.Name, bts, err = msgp.ReadStringBytes(bts)
							if err != nil {
								err = msgp.WrapError(err, "Options", "TimeField", "Name")
								return
							}
						case "Type":
							z.Options.TimeField.Type, bts, err = msgp.ReadStringBytes(bts)
							if err != nil {
								err = msgp.WrapError(err, "Options", "TimeField", "Type")
								return
							}
						case "Unit":
							z.Options.TimeField.Unit, bts, err = msgp.ReadStringBytes(bts)
							if err != nil {
								err = msgp.WrapError(err, "Options", "TimeField", "Unit")
								return
							}
						default:
							bts, err = msgp.Skip(bts)
							if err != nil {
								err = msgp.WrapError(err, "Options", "TimeField")
								return
							}
						}
					}
				case "NeedAddTime":
					z.Options.NeedAddTime, bts, err = msgp.ReadBoolBytes(bts)
					if err != nil {
						err = msgp.WrapError(err, "Options", "NeedAddTime")
						return
					}
				default:
					bts, err = msgp.Skip(bts)
					if err != nil {
						err = msgp.WrapError(err, "Options")
						return
					}
				}
			}
		default:
			bts, err = msgp.Skip(bts)
			if err != nil {
				err = msgp.WrapError(err)
				return
			}
		}
	}
	o = bts
	return
}

// A version without salt_switchovers reads a detail this version wrote to the local store (both run during a rolling
// upgrade, and the store outlives a downgrade): the new field is skipped, the rest decodes as before.
func TestDetailWithSaltSwitchoversReadByTheVersionBefore(t *testing.T) {
	var detail ResultTableDetail
	if err := json.Unmarshal([]byte(saltSwitchoversDetail), &detail); err != nil {
		t.Fatal(err)
	}
	detail.Fields = []string{"usage"}
	detail.Labels = map[string]LabelValue{"scene": {Scalar: "k8s"}}
	data, err := detail.MarshalMsg(nil)
	if err != nil {
		t.Fatal(err)
	}
	var before resultTableDetailBeforeSalt
	left, err := before.UnmarshalMsg(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("%d bytes left over", len(left))
	}
	if before.TableId != detail.TableId || before.VmRt != detail.VmRt || before.Fields[0] != "usage" || before.Labels["scene"] != "k8s" {
		t.Fatalf("decoded as %+v", before)
	}
	_ = msgp.Unmarshaler(&before)
}
