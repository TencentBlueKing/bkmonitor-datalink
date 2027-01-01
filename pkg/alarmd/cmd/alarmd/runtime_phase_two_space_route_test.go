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
	"testing"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/fleet"
)

// The space route read on the strategy source's or the runtime store's client says whose, for the fleet's row to
// read that client's health; an unrendered route reads on none and shares with none.
func TestTheSpaceRouteSaysWhoseClientItIsReadOn(t *testing.T) {
	source := config.RedisConnectionConfig{Mode: config.RedisModeStandalone, Address: "source:6379"}
	runtime := config.RedisConnectionConfig{Mode: config.RedisModeStandalone, Address: "runtime:6379", DB: 2}
	sourceClient := redis.NewClient(&redis.Options{Addr: source.Address})
	runtimeClient := redis.NewClient(&redis.Options{Addr: runtime.Address})
	defer func() { _ = sourceClient.Close(); _ = runtimeClient.Close() }()
	key := "space_route_hash"
	for name, test := range map[string]struct {
		route *config.RedisConnectionConfig
		want  string
	}{
		"on the source's":  {&source, fleet.EndpointStrategyCache},
		"on the runtime's": {&runtime, fleet.EndpointStateRedis},
		"not rendered":     {nil, ""},
	} {
		cfg := config.Default()
		cfg.PlatformCache.SpaceRoute = test.route
		if test.route != nil {
			cfg.PlatformCache.SpaceRouteKey = &key
		}
		reader, closeRoute, err := openSpaceRoute(context.Background(), cfg, startupWaiter{}, nil, source, runtime,
			sourceClient, runtimeClient)
		if err != nil || closeRoute != nil {
			t.Fatalf("%s: opened %v, close %v: want the shared client's, nothing to close", name, err, closeRoute != nil)
		}
		if reader.sharedWith != test.want || (test.route != nil) != (reader.client != nil) {
			t.Fatalf("%s: shared with %q (client %v), want %q", name, reader.sharedWith, reader.client != nil, test.want)
		}
	}
}

// A route whose key does not name where the data labels and the result table details are beside it - not
// "<prefix>:space_to_result_table" - is read as a read that failed every round: the names are not looked up in the
// route as they are, which the unified query does not do.
func TestARouteWhoseKeyNamesNoPlaceForTheNamesIsAReadThatFailed(t *testing.T) {
	source := config.RedisConnectionConfig{Mode: config.RedisModeStandalone, Address: "source:6379"}
	sourceClient := redis.NewClient(&redis.Options{Addr: source.Address})
	defer func() { _ = sourceClient.Close() }()
	for key, besideRoute := range map[string]bool{"space_route_hash": false, "bkmonitorv3:spaces:space_to_result_table": true} {
		cfg := config.Default()
		cfg.PlatformCache.SpaceRoute = &source
		cfg.PlatformCache.SpaceRouteKey = &key
		reader, _, err := openSpaceRoute(context.Background(), cfg, startupWaiter{}, nil, source, config.RedisConnectionConfig{},
			sourceClient, nil)
		if err != nil || reader.besideRoute != besideRoute {
			t.Fatalf("%s: beside the route %v (%v), want %v", key, reader.besideRoute, err, besideRoute)
		}
		if besideRoute {
			continue
		}
		routes := reader.read(context.Background(), []controlplane.RealtimeSpaceKey{{Tenant: "system", Space: "bkcc__2"}},
			[]controlplane.RealtimeTableKey{{Tenant: "system", Name: "k8s"}})
		if !routes.Rendered || routes.Answered {
			t.Fatalf("%s: read %+v, want rendered and not answered", key, routes)
		}
	}
}
