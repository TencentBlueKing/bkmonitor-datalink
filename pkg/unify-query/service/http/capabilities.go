// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package http

import (
	"net/http"
	"os"

	"github.com/gin-gonic/gin"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/systemlabel"
)

// CapabilitiesResponse is what GET /capabilities returns. A caller that turns an ingestion feature on reads it from
// every query instance first: a version without the endpoint answers 404, which the caller takes as "too old", and a
// capability reported "disabled" means the instance is new enough but its switch is off.
type CapabilitiesResponse struct {
	Capabilities map[string]string `json:"capabilities"`
	Instance     string            `json:"instance"`
	Version      string            `json:"version"`
	CommitID     string            `json:"commit_id"`
}

// instanceName names the answering instance: the Pod name when the deployment passes it, the host name otherwise.
func instanceName() string {
	if name := os.Getenv("POD_NAME"); name != "" {
		return name
	}
	name, _ := os.Hostname()
	return name
}

// HandlerCapabilities reports the switches other components check before they change what the query path sees. It is
// registered beside the health check, without authentication.
func HandlerCapabilities(c *gin.Context) {
	c.JSON(http.StatusOK, CapabilitiesResponse{
		Capabilities: map[string]string{systemlabel.Capability: systemlabel.CapabilityState()},
		Instance:     instanceName(),
		Version:      config.Version,
		CommitID:     config.CommitHash,
	})
}
