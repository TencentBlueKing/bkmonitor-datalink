// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package config

import (
	"reflect"
	"strings"
	"testing"
)

// programFactsConfig is the go_access fixture with the four program facts
// either stated at the values every deployment states today, or absent.
func programFactsConfig(stated bool) string {
	text := validGoAccessRuntimeConfigYAML("facts-worker")
	if stated {
		return text
	}
	for _, line := range []string{
		"  state_prefix: alarmd:phase-two:g2:v1\n",
		"    timezone: Asia/Shanghai\n",
		"    query_source: alarmd\n",
	} {
		if !strings.Contains(text, line) {
			panic("fixture no longer states " + strings.TrimSpace(line))
		}
		text = strings.Replace(text, line, "", 1)
	}
	return text
}

// The state prefix, timezone and query source are program facts: a
// deployment that states them at the values every deployment states today
// loads to exactly what a deployment that omits them loads to, which is the
// proof a values file needs before those lines are removed.
// Stating another value still takes effect, and an unparseable timezone is
// still refused.
func TestProgramFactsLoadTheSameStatedOrAbsent(t *testing.T) {
	stated, err := LoadWithRoles(writeConfig(t, programFactsConfig(true)), nil)
	if err != nil {
		t.Fatalf("stated: %v", err)
	}
	// The fixture states its own test prefix; the deployment value is what
	// the default has to equal, so it is compared on the absent side.
	stated.Redis.StatePrefix = DefaultStatePrefix
	absent, err := LoadWithRoles(writeConfig(t, programFactsConfig(false)), nil)
	if err != nil {
		t.Fatalf("absent: %v", err)
	}
	if absent.Redis.StatePrefix != DefaultStatePrefix || absent.PhaseTwo.Control.Timezone != DefaultTimezone ||
		absent.PhaseTwo.Access.QuerySource != DefaultQuerySource {
		t.Fatalf("absent facts = prefix %q tz %q source %q", absent.Redis.StatePrefix, absent.PhaseTwo.Control.Timezone,
			absent.PhaseTwo.Access.QuerySource)
	}
	if !reflect.DeepEqual(stated, absent) {
		t.Fatalf("stated and absent program facts load differently:\nstated = %+v\nabsent = %+v", stated, absent)
	}
	// The override is spliced into the fixture's existing control block: a
	// second control block would be a duplicate key the strict decoder refuses.
	text := strings.Replace(programFactsConfig(false), "    strategy_cache_prefix: alarm-config\n", "    strategy_cache_prefix: alarm-config\n    timezone: UTC\n", 1)
	overridden, err := LoadWithRoles(writeConfig(t, text), nil)
	if err != nil {
		t.Fatal(err)
	}
	if overridden.PhaseTwo.Control.Timezone != "UTC" {
		t.Fatalf("a stated timezone must take effect, got %q", overridden.PhaseTwo.Control.Timezone)
	}
	text = strings.Replace(programFactsConfig(false), "    strategy_cache_prefix: alarm-config\n", "    strategy_cache_prefix: alarm-config\n    timezone: Mars/Olympus\n", 1)
	if _, err := LoadWithRoles(writeConfig(t, text), nil); err == nil {
		t.Fatal("an unknown timezone must still be refused")
	}
}

// The Leader's confirmations key is the whole key the deployment renders, read as given; empty, none is written. A
// key that is not canonical Redis text - a space, a hash tag - is refused.
func TestTheSaltModeAcksKeyIsReadAsGivenAndRefusedWhereNotCanonical(t *testing.T) {
	text := strings.Replace(programFactsConfig(false), "    strategy_cache_prefix: alarm-config\n",
		"    strategy_cache_prefix: alarm-config\n    salt_mode_acks_key: alarm-config.salt_mode_acks\n", 1)
	loaded, err := LoadWithRoles(writeConfig(t, text), nil)
	if err != nil {
		t.Fatal(err)
	}
	if key := loaded.PhaseTwo.Control.SaltModeAcksKey; key != "alarm-config.salt_mode_acks" {
		t.Fatalf("salt_mode_acks_key read %q, want alarm-config.salt_mode_acks", key)
	}
	absent, err := LoadWithRoles(writeConfig(t, programFactsConfig(false)), nil)
	if err != nil || absent.PhaseTwo.Control.SaltModeAcksKey != "" {
		t.Fatalf("no salt_mode_acks_key: %q (%v), want none", absent.PhaseTwo.Control.SaltModeAcksKey, err)
	}
	for _, key := range []string{"alarm config.salt_mode_acks", "{alarm-config}.salt_mode_acks"} {
		text := strings.Replace(programFactsConfig(false), "    strategy_cache_prefix: alarm-config\n",
			"    strategy_cache_prefix: alarm-config\n    salt_mode_acks_key: \""+key+"\"\n", 1)
		if _, err := LoadWithRoles(writeConfig(t, text), nil); err == nil {
			t.Fatalf("salt_mode_acks_key %q accepted, want refused", key)
		}
	}
}
