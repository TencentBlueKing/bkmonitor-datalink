// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"context"
	"reflect"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/redisfailure"
)

// spaceRouteReader is where the Control Leader reads the space route (016 B15): the client, and the hashes - the
// route's, and beside it the data labels' and the result table details' the unified query reads a name by before the
// route (controlplane.RealtimeSpaceRouteKeysOf). The zero reader reads none, and every REAL_TIME item of a strategy
// scoped to a space keeps the filter it was published with, or is polled for its route
// (controlplane.ReasonRealtimeSpaceRouteUnread).
type spaceRouteReader struct {
	client redis.Cmdable
	keys   controlplane.RealtimeSpaceRouteKeys
	// besideRoute is false where the route's key does not name where the other two are: every round is then a read
	// that failed (read_failed), not names looked up as they are.
	besideRoute bool
	// sharedWith is the endpoint role whose client the route is read on, empty on a client of its own: the fleet's
	// space route row reads that client's health.
	sharedWith string
}

// openSpaceRoute is the reader of the deployment's space route (config.SpaceRouteRedis): on the strategy source's
// or the runtime store's client where the route is written on the same connection - each named for the space route
// by the caller (redisForCaller) - and on a client of its own otherwise, whose close it returns for the caller to
// make with its own; nil where it opened none. A deployment that renders no route has the zero reader.
func openSpaceRoute(ctx context.Context, cfg config.Config, wait startupWaiter, recorder *metric.Recorder,
	source, runtime config.RedisConnectionConfig, sourceRoute, runtimeRoute redis.Cmdable,
) (spaceRouteReader, func() error, error) {
	connection, key, rendered := cfg.SpaceRouteRedis()
	if !rendered {
		return spaceRouteReader{}, nil, nil
	}
	keys, besideRoute := controlplane.RealtimeSpaceRouteKeysOf(key)
	switch {
	case reflect.DeepEqual(connection, source) && sourceRoute != nil:
		return spaceRouteReader{client: sourceRoute, keys: keys, besideRoute: besideRoute, sharedWith: fleet.EndpointStrategyCache}, nil, nil
	case reflect.DeepEqual(connection, runtime) && runtimeRoute != nil:
		return spaceRouteReader{client: runtimeRoute, keys: keys, besideRoute: besideRoute, sharedWith: fleet.EndpointStateRedis}, nil, nil
	}
	opened, err := wait.openRedis(ctx, "redis_space_route", connection, recorder.RedisHook("space_route"))
	if err != nil {
		return spaceRouteReader{}, nil, err
	}
	return spaceRouteReader{client: redisForCaller(opened, redisfailure.CallerSpaceRoute), keys: keys, besideRoute: besideRoute},
		opened.Close, nil
}

// read is the round's read of the routes of spaces, and of the names their items read their tables by: not rendered
// where the deployment renders no route, and unanswered where the read failed or the route's key names no place for
// the names - either way every item keeps the filter it was published with, or is polled.
func (reader spaceRouteReader) read(ctx context.Context, spaces []controlplane.RealtimeSpaceKey,
	tables []controlplane.RealtimeTableKey,
) controlplane.RealtimeSpaceRoutes {
	if reader.client == nil {
		return controlplane.RealtimeSpaceRoutes{}
	}
	if len(spaces) == 0 {
		return controlplane.RealtimeSpaceRoutes{Rendered: true, Answered: true}
	}
	if !reader.besideRoute {
		return controlplane.RealtimeSpaceRoutes{Rendered: true}
	}
	routes, err := controlplane.ReadRealtimeSpaceRoutes(ctx, reader.client, reader.keys, spaces, tables)
	if err != nil {
		return controlplane.RealtimeSpaceRoutes{Rendered: true}
	}
	return routes
}
