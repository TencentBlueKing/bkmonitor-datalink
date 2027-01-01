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
	"path/filepath"
	"strings"
	"testing"

	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
)

// realtimeCluster is the lines of one realtime input cluster named name, beneath phase_two.realtime_input.
func realtimeCluster(name string, lines ...string) []string {
	out := []string{"clusters:", "  " + name + ":"}
	for _, line := range lines {
		out = append(out, "    "+line)
	}
	return out
}

// A Worker reads a SCRAM cluster's credentials from their files, each reference cleared once read; a cluster reached
// with none states none, and the Worker reads realtime input from the clusters it is configured with.
func TestARealtimeClusterTakesItsCredentialsFromFiles(t *testing.T) {
	clearCredentialEnvironment(t)
	username, password := writeCredential(t, "username", "reader\n"), writeCredential(t, "password", "test-password-1\n")
	lines := append(realtimeCluster("kafka-inner-system", "brokers: [192.0.2.20:9092, 192.0.2.21:9092]", "sasl: scram-sha-512",
		"username_file: "+username, "password_file: "+password), "  kafka-inner-plain:", "    brokers: [192.0.2.22:9092]", "    sasl: none")
	cfg, err := LoadWithRoles(writeConfig(t, credentialConfig(map[string][]string{"phase_two.realtime_input": lines})), roles.Set{roles.Worker})
	if err != nil {
		t.Fatal(err)
	}
	input := cfg.PhaseTwo.RealtimeInput
	cluster := input.Clusters["kafka-inner-system"]
	if cluster == nil || cluster.Username != "reader" || cluster.Password != "test-password-1" || cluster.UsernameFile != "" ||
		cluster.PasswordFile != "" || cluster.SASL != enginekafka.SASLSCRAMSHA512 || len(cluster.Brokers) != 2 {
		t.Fatal("the cluster's credentials were not read from their files with the references cleared")
	}
	if !input.Configured() || strings.Join(input.Names(), ",") != "kafka-inner-plain,kafka-inner-system" {
		t.Fatalf("configured %v, names %v; want both clusters, in order", input.Configured(), input.Names())
	}
	none, err := LoadWithRoles(writeConfig(t, credentialConfig(nil)), roles.Set{roles.Worker})
	if err != nil {
		t.Fatal(err)
	}
	if none.PhaseTwo.RealtimeInput.Configured() {
		t.Fatal("a Worker configured with no cluster reads realtime input")
	}
}

// A realtime cluster stated in a shape the Worker cannot reach it by refuses the load, naming the field: a mechanism
// not stated or not one alarmd has, no broker or one not host:port, a broker twice, SCRAM without both credentials,
// none with one, a name that is no KafkaChannel's. Credentials written inline are refused whatever the roles: they
// are given by file only.
func TestARealtimeClusterInAShapeTheWorkerCannotReachIsRefusedByField(t *testing.T) {
	clearCredentialEnvironment(t)
	password := writeCredential(t, "password", "test-password-1\n")
	const field = "phase_two.realtime_input.clusters.inner"
	cases := []struct {
		name  string
		roles roles.Set
		lines []string
		names string
	}{
		{"no mechanism", roles.Set{roles.Worker}, realtimeCluster("inner", "brokers: [192.0.2.20:9092]"), field + ".sasl"},
		{"another mechanism", roles.Set{roles.Worker}, realtimeCluster("inner", "brokers: [192.0.2.20:9092]", "sasl: gssapi"), field + ".sasl"},
		{"a CA without tls", roles.Set{roles.Worker},
			realtimeCluster("inner", "brokers: [192.0.2.20:9092]", "sasl: none", "tls: {ca_file: /etc/alarmd/secrets/kafka-ca}"), field + ".tls"},
		{"no broker", roles.Set{roles.Worker}, realtimeCluster("inner", "sasl: none"), field + ".brokers"},
		{"a broker not host:port", roles.Set{roles.Worker}, realtimeCluster("inner", "brokers: [kafka]", "sasl: none"), field + ".brokers"},
		{"a broker's port past the last", roles.Set{roles.Worker},
			realtimeCluster("inner", "brokers: [192.0.2.20:70000]", "sasl: none"), field + ".brokers"},
		{"a broker twice", roles.Set{roles.Worker},
			realtimeCluster("inner", "brokers: [192.0.2.20:9092, 192.0.2.20:9092]", "sasl: none"), field + ".brokers"},
		{"scram without a password", roles.Set{roles.Worker},
			realtimeCluster("inner", "brokers: [192.0.2.20:9092]", "sasl: scram-sha-256", "username_file: "+password), field},
		{"none with a password", roles.Set{roles.Worker},
			realtimeCluster("inner", "brokers: [192.0.2.20:9092]", "sasl: none", "password_file: "+password), field},
		{"a name no KafkaChannel has", roles.Set{roles.Worker},
			realtimeCluster("inner cluster", "brokers: [192.0.2.20:9092]", "sasl: none"), "phase_two.realtime_input.clusters"},
		{"a password written inline", roles.Set{roles.Control},
			realtimeCluster("inner", "brokers: [192.0.2.20:9092]", "sasl: scram-sha-256", "password: test-password-1"), field},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := LoadWithRoles(writeConfig(t, credentialConfig(map[string][]string{"phase_two.realtime_input": test.lines})), test.roles)
			if err == nil || !strings.Contains(err.Error(), test.names) {
				t.Fatalf("error = %v, want the load refused naming %s", err, test.names)
			}
			if strings.Contains(err.Error(), "test-password-1") {
				t.Fatalf("error = %v, carries the credential", err)
			}
		})
	}
}

// A key a realtime cluster does not read is named with every other the configuration does not read, and the load
// goes on: as every unknown key is.
func TestAKeyARealtimeClusterDoesNotReadIsNamedAndNotRefused(t *testing.T) {
	clearCredentialEnvironment(t)
	lines := realtimeCluster("inner", "brokers: [192.0.2.20:9092]", "sasl: none", "client_id: alarmd")
	cfg, err := LoadWithRoles(writeConfig(t, credentialConfig(map[string][]string{"phase_two.realtime_input": lines})), roles.Set{roles.Worker})
	if err != nil {
		t.Fatalf("a key no field reads refused the load: %v", err)
	}
	named := false
	for _, key := range cfg.UnknownKeys {
		named = named || strings.Contains(key, "client_id")
	}
	if !named {
		t.Fatalf("unknown keys = %v, want the cluster's client_id named", cfg.UnknownKeys)
	}
}

// Only the Worker reads realtime input, so only it opens the clusters' credentials: a Control Pod not mounting them
// still starts, and a Worker whose reference is absent is refused under the path written.
func TestOnlyTheWorkerReadsTheRealtimeClustersCredentials(t *testing.T) {
	clearCredentialEnvironment(t)
	absent := filepath.Join(t.TempDir(), "absent")
	lines := realtimeCluster("inner", "brokers: [192.0.2.20:9092]", "sasl: scram-sha-512", "username_file: "+absent, "password_file: "+absent)
	path := writeConfig(t, credentialConfig(map[string][]string{"phase_two.realtime_input": lines}))
	if _, err := LoadWithRoles(path, roles.Set{roles.Control}); err != nil {
		t.Fatalf("a Control process refused the load for a credential it never opens: %v", err)
	}
	_, err := LoadWithRoles(path, roles.Set{roles.Worker})
	var reference *CredentialReferenceError
	if !errors.As(err, &reference) || reference.Field != "phase_two.realtime_input.clusters.inner.username_file" ||
		reference.Reason != CredentialNotFound {
		t.Fatalf("error = %v, want phase_two.realtime_input.clusters.inner.username_file not_found", err)
	}
}

// A Worker reading realtime input names the strategy cache its channel records are kept in
// (<prefix>.realtime_channels): one that does not would read the records of no prefix, and is refused naming it. A
// Worker reading none needs no prefix.
func TestAWorkerReadingRealtimeInputNamesTheStrategyCache(t *testing.T) {
	input := RealtimeInputConfig{Clusters: map[string]*KafkaClusterConfig{"inner": {Brokers: []string{"192.0.2.20:9092"},
		SASL: enginekafka.SASLNone}}}
	if err := input.validate(true, ""); err == nil || !strings.Contains(err.Error(), "phase_two.control.strategy_cache_prefix") {
		t.Fatalf("validate = %v, want refused naming phase_two.control.strategy_cache_prefix", err)
	}
	if err := input.validate(true, "alarm-config"); err != nil {
		t.Fatalf("validate = %v, want a Worker naming its prefix let through", err)
	}
	if err := (RealtimeInputConfig{}).validate(true, ""); err != nil {
		t.Fatalf("validate = %v, want a Worker reading no realtime input let through", err)
	}
}
