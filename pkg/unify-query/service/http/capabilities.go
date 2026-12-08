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
	"context"
	"net/http"
	"os"
	"regexp"

	"github.com/gin-gonic/gin"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/influxdb"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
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
	// SaltTable is set when the request names a table (table_id, with bk_tenant_id in multi-tenant mode): the From of
	// every salt switchover of that table, as this instance's query path resolves it - the same route lookup and memory
	// cache a query goes through, not a read of Redis. The side turning Salt on for a table waits until every instance
	// lists the switchover it just published. Empty when the table has none or this instance does not route it.
	SaltTable *[]int64 `json:"salt_table,omitempty"`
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
	resp := CapabilitiesResponse{
		Capabilities: map[string]string{systemlabel.Capability: systemlabel.CapabilityState()},
		Instance:     instanceName(),
		Version:      config.Version,
		CommitID:     config.CommitHash,
	}
	if tableID := c.Query("table_id"); tableID != "" {
		tenantID := c.Query("bk_tenant_id")
		// The endpoint is not authenticated: only a well-formed name reaches the router, and the lookup does not cache a
		// table the router does not have (GetResultTableIfPresent).
		if !capabilityTableIDPattern.MatchString(tableID) || !capabilityTenantIDPattern.MatchString(tenantID) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid table_id or bk_tenant_id"})
			return
		}
		froms := saltSwitchoverFroms(c.Request.Context(), tableID, tenantID)
		resp.SaltTable = &froms
	}
	c.JSON(http.StatusOK, resp)
}

// The names /capabilities looks up: a table id as the routes write it (letters, digits, "_", ".", ":", "-") and a
// tenant id, possibly empty.
var (
	capabilityTableIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,256}$`)
	capabilityTenantIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{0,128}$`)
)

// saltSwitchoverFroms resolves the table the way a query does (the local KV behind the memory cache, kept up by the
// route channel; only a miss is not cached) and lists its switchovers' From.
func saltSwitchoverFroms(ctx context.Context, tableID, tenantID string) []int64 {
	froms := make([]int64, 0)
	router, err := influxdb.GetSpaceTsDbRouter()
	if err != nil {
		return froms
	}
	ctx = metadata.InitHashID(ctx)
	metadata.SetUser(ctx, &metadata.User{TenantID: tenantID})
	if detail := router.GetResultTableIfPresent(ctx, tableID); detail != nil {
		for _, switchover := range detail.SaltSwitchovers {
			froms = append(froms, switchover.From)
		}
	}
	return froms
}
