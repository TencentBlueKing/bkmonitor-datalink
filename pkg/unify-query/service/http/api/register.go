// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package api

import (
	"github.com/gin-gonic/gin"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/service/http/endpoint"
)

func RegisterRelation(registerHandler *endpoint.RegisterHandler) {
	registerHandler.Register("POST", RelationMultiResource, HandlerAPIRelationMultiResource)
	registerHandler.Register("POST", RelationMultiResourceRange, HandlerAPIRelationMultiResourceRange)

	registerHandler.Register("POST", RelationV1Beta3MultiResource, requireStorageCoverage, HandlerAPIRelationV1Beta3MultiResource)
	registerHandler.Register("POST", RelationV1Beta3MultiResourceRange, requireStorageCoverage, HandlerAPIRelationV1Beta3MultiResourceRange)
	registerHandler.Register("POST", RelationV1Beta3Topology, requireStorageCoverage, HandlerAPIRelationV1Beta3Topology)
	registerHandler.Register("POST", RelationV1Beta3TopologyRange, requireStorageCoverage, HandlerAPIRelationV1Beta3TopologyRange)
}

// TimeGraph 依赖 BKBase 的存储覆盖信息判定 partial。注册在具体路由上，代理调用也会执行。
func requireStorageCoverage(c *gin.Context) {
	c.Request = c.Request.WithContext(metadata.WithoutVMDirectQuery(c.Request.Context()))
}
