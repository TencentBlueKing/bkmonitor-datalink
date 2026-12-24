// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

const (
	BkQuerySourceHeader = "Bk-Query-Source"
	QueryUsernameHeader = "X-Bk-Query-Username"
	SpaceUIDHeader      = "X-Bk-Scope-Space-Uid"
	SkipSpaceHeader     = "X-Bk-Scope-Skip-Space"
	TenantIDHeader      = "X-Bk-Tenant-Id"

	UserKey                 = "user"
	StatusKey               = "message"
	ExpandKey               = "expand"
	CheckPreviewMetricQLKey = "check_preview_metricql"
	QueriesKey              = "queries"
	QueryParamsKey          = "query_params"
	QueryReferenceKey       = "query_reference"
	QueryClusterMetricKey   = "query_cluster_metric"
	JwtPayLoadKey           = "jwt_payload"

	FieldFormatKey = "field_format"

	ExceedsMaximumLimit  = "EXCEEDS_MAXIMUM_LIMIT"
	ExceedsMaximumSlimit = "EXCEEDS_MAXIMUM_SLIMIT"

	SpaceIsNotExists             = "SPACE_IS_NOT_EXISTS"
	SpaceTableIDFieldIsNotExists = "SPACE_TABLE_ID_FIELD_IS_NOT_EXISTS"
	// SpaceTableIDFieldMissingFallback 显式 table_id/data_label 路由下，字段在 RT Fields 中缺失（元数据可能过期/延迟）
	SpaceTableIDFieldMissingFallback = "SPACE_TABLE_ID_FIELD_MISSING_FALLBACK"
	TableIDProxyISNotExists          = "TABLE_ID_PROXY_IS_NOT_EXISTS"

	QueryRawError = "QUERY_RAW_ERROR"

	// QueryRawPartial 原始查询有成功返回，但存在失败的子查询或 ES 分片。
	QueryRawPartial = "QUERY_RAW_PARTIAL"
	// QueryTsPartial 时序查询有成功返回，但存在失败的子查询或 ES 分片。
	QueryTsPartial = "QUERY_TS_PARTIAL"

	StorageTimeout = "STORAGE_TIMEOUT"
	StorageError   = "STORAGE_ERROR"

	KeyDocID     = "__doc_id"
	KeyTableUUID = "__table_uuid"
	KeyTableID   = "__result_table"
	KeyDataLabel = "__data_label"
	KeyIndex     = "__index"

	HandlerMapKey = "handler_map_key"
)
