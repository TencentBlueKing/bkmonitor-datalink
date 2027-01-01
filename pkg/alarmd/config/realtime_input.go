// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package config

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
)

// RealtimeInputConfig is the Kafka clusters a Worker reads realtime input from (016 B6 section 7b), by the name a
// channel record gives each - a BKBase KafkaChannel's. The record names its cluster only; what the cluster is reached
// by is the deployment's: its brokers, how it authenticates, and its credentials, by file only. A Worker configured
// with no cluster reads no realtime input, and a group whose channel names a cluster the Worker is not configured with
// is refused.
type RealtimeInputConfig struct {
	Clusters map[string]*KafkaClusterConfig `yaml:"clusters"`
	// PieceSeriesPlansCap caps the (series, Plan) records one piece of a realtime group takes, below what the worker's
	// share would hold (016 B9 section 11, item 4). It is an operator's, for two cases the process cannot tell itself:
	// a test environment whose groups are too small ever to split, to have one split for its acceptance; and a
	// deployment whose measured share runs higher than its workers carry, to hold one piece down by hand until the
	// estimate is put right. Zero, the default, caps nothing. Set too low, a group is split into
	// more pieces than its share calls for: each piece is a Query Group of its own, its gap and no-data memory built
	// anew; a worker holding few of a split group's pieces reads every point of the group's topic and counts the rest
	// not_owned; and past the cap a piece refuses new series over_quota until the group is split, as its fleet
	// readings and alarmd_realtime_piece_splits_total say. A group is never joined back once split.
	PieceSeriesPlansCap uint64 `yaml:"piece_series_plans_cap"`
}

// realtimeClusterName is a KafkaChannel's name as a channel record gives it.
var realtimeClusterName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Names is the clusters' names, in order.
func (c RealtimeInputConfig) Names() []string {
	names := make([]string, 0, len(c.Clusters))
	for name := range c.Clusters {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Configured says the Worker reads realtime input: it is configured with a cluster.
func (c RealtimeInputConfig) Configured() bool { return len(c.Clusters) > 0 }

// credentialReferences are each cluster's credentials, the clusters in order.
func (c RealtimeInputConfig) credentialReferences() []credentialReference {
	var references []credentialReference
	for _, name := range c.Names() {
		references = append(references, c.Clusters[name].credentialReferences("phase_two.realtime_input.clusters."+name)...)
	}
	return references
}

// validate refuses a cluster stated in a shape the Worker cannot reach it by, naming the field. A key no field reads
// is not refused: it is named with every other the configuration does not read (Config.UnknownKeys). Credentials
// written inline are refused whatever the roles; the rest is checked for the Worker, the one role that reads it and
// opens its credentials.
func (c RealtimeInputConfig) validate(worker bool, strategyCachePrefix string) error {
	if worker && c.Configured() && strategyCachePrefix == "" {
		return errors.New("phase_two.control.strategy_cache_prefix: a Worker reading realtime input reads its channel " +
			"records under it (<prefix>.realtime_channels)")
	}
	for _, name := range c.Names() {
		cluster, field := c.Clusters[name], "phase_two.realtime_input.clusters."+name
		if err := cluster.stated(field); err != nil {
			return err
		}
		if !worker {
			continue
		}
		if !realtimeClusterName.MatchString(name) {
			return fmt.Errorf("phase_two.realtime_input.clusters: %q is not a KafkaChannel name (letters, digits, '-' and '_')", name)
		}
		if err := cluster.reachable(field); err != nil {
			return err
		}
	}
	return nil
}
