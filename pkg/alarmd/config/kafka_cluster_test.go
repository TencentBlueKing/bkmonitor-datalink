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
	"strings"
	"testing"

	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
)

// outputConfig is base with lines added to its kafka section.
func outputConfig(base string, lines ...string) string {
	const brokers = "  brokers: [127.0.0.1:9092]\n"
	stated := brokers
	for _, line := range lines {
		stated += "  " + line + "\n"
	}
	return strings.Replace(base, brokers, stated, 1)
}

// The output's Kafka is PLAINTEXT when the configuration says nothing of it, as every configuration written before it
// could be said; stated, each part reaches the producer.
func TestTheOutputIsReachedAsItsKafkaStates(t *testing.T) {
	clearCredentialEnvironment(t)
	username, password := writeCredential(t, "username", "writer\n"), writeCredential(t, "password", "test-password-1\n")
	for _, test := range []struct {
		name  string
		lines []string
		want  enginekafka.Security
	}{
		{"nothing stated", nil, enginekafka.Security{SASL: enginekafka.SASLNone}},
		{"plain", []string{"sasl: plain", "username_file: " + username, "password_file: " + password},
			enginekafka.Security{SASL: enginekafka.SASLPlain, Username: "writer", Password: "test-password-1"}},
		{"scram over tls", []string{"sasl: scram-sha-512", "username_file: " + username, "password_file: " + password,
			"tls: {enabled: true, ca_file: /etc/alarmd/secrets/kafka-ca}"},
			enginekafka.Security{SASL: enginekafka.SASLSCRAMSHA512, Username: "writer", Password: "test-password-1",
				TLS: &enginekafka.TLS{CAFile: "/etc/alarmd/secrets/kafka-ca"}}},
		{"tls alone, not checked", []string{"tls: {enabled: true, insecure_skip_verify: true}"},
			enginekafka.Security{SASL: enginekafka.SASLNone, TLS: &enginekafka.TLS{InsecureSkipVerify: true}}},
	} {
		for _, role := range []roles.Role{roles.Control, roles.Worker} {
			cfg, err := LoadWithRoles(writeConfig(t, outputConfig(credentialConfig(nil), test.lines...)), roles.Set{role})
			if err != nil {
				t.Fatalf("%s, %s: %v", test.name, role, err)
			}
			got := cfg.Kafka.TriggerEventCoordinates().Security
			if got.SASL != test.want.SASL || got.Username != test.want.Username || got.Password != test.want.Password ||
				(got.TLS == nil) != (test.want.TLS == nil) || got.TLS != nil && *got.TLS != *test.want.TLS {
				t.Fatalf("%s, %s: the producer is given a security that is not the one stated", test.name, role)
			}
			if len(cfg.UnknownKeys) != 0 {
				t.Fatalf("%s, %s: keys %v are not read", test.name, role, cfg.UnknownKeys)
			}
		}
	}
}

// A security no client can be made of refuses the load of a process that opens the output's Kafka, naming the field.
func TestAnOutputThatCannotBeReachedAsStatedIsRefusedByField(t *testing.T) {
	clearCredentialEnvironment(t)
	file := writeCredential(t, "password", "test-password-1\n")
	for _, test := range []struct {
		name  string
		lines []string
		names string
	}{
		{"another mechanism", []string{"sasl: gssapi"}, "kafka.sasl"},
		{"plain without a user", []string{"sasl: plain", "password_file: " + file}, "kafka: sasl plain"},
		{"credentials without a mechanism", []string{"username_file: " + file, "password_file: " + file}, "kafka: sasl none"},
		{"a password written inline", []string{"sasl: plain", "username_file: " + file, "password: test-password-1"}, "kafka: username and password"},
		{"a user written inline", []string{"sasl: plain", "username: demo-user", "password_file: " + file}, "kafka: username and password"},
		{"a CA without tls", []string{"tls: {ca_file: /etc/alarmd/secrets/kafka-ca}"}, "kafka.tls"},
		{"a CA and no check", []string{"tls: {enabled: true, ca_file: /etc/alarmd/secrets/kafka-ca, insecure_skip_verify: true}"}, "kafka.tls"},
	} {
		for role, base := range map[roles.Role]string{
			roles.Worker:  credentialConfig(nil),
			roles.Channel: feedConfig("brokers: [192.0.2.30:9092]", "sasl: none"),
		} {
			_, err := LoadWithRoles(writeConfig(t, outputConfig(base, test.lines...)), roles.Set{role})
			if err == nil || !strings.Contains(err.Error(), test.names) || strings.Contains(err.Error(), "test-password-1") {
				t.Fatalf("%s, %s: error %v, want the load refused naming %s and not the credential", test.name, role, err, test.names)
			}
		}
	}
}

// Control and Worker write the output and read its credentials; the channel reads them only with a feed, whose events
// it reads back from there. A process that does not is not held up by a file it was not given.
func TestTheOutputsCredentialsAreReadByWhoOpensIt(t *testing.T) {
	clearCredentialEnvironment(t)
	absent := []string{"sasl: plain", "username_file: /etc/alarmd/secrets/absent-username", "password_file: /etc/alarmd/secrets/absent-password"}
	for _, test := range []struct {
		name  string
		role  roles.Role
		base  string
		reads bool
	}{
		{"control", roles.Control, credentialConfig(nil), true},
		{"worker", roles.Worker, credentialConfig(nil), true},
		{"channel", roles.Channel, credentialConfig(nil), false},
		{"channel with a feed", roles.Channel, feedConfig("brokers: [192.0.2.30:9092]", "sasl: none"), true},
	} {
		_, err := LoadWithRoles(writeConfig(t, outputConfig(test.base, absent...)), roles.Set{test.role})
		if (err != nil) != test.reads || err != nil && !strings.Contains(err.Error(), "kafka.username_file") {
			t.Fatalf("%s: error %v, want its credentials read %t", test.name, err, test.reads)
		}
	}
}
