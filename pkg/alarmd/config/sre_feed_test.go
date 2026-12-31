// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/roles"
)

// feedConfig is a configuration with the feed cluster of lines, beneath sre.feed.kafka.
func feedConfig(lines ...string) string {
	out := credentialConfig(nil) + "sre:\n  feed:\n    kafka:\n"
	for _, line := range lines {
		out += "      " + line + "\n"
	}
	return out
}

// The channel reads a SCRAM feed cluster's credentials from their files, each reference cleared once read; with no
// feed cluster stated, the feed is not configured.
func TestAFeedClusterTakesItsCredentialsFromFilesOnTheChannel(t *testing.T) {
	clearCredentialEnvironment(t)
	username, password := writeCredential(t, "username", "feeder\n"), writeCredential(t, "password", "test-password-2\n")
	cfg, err := LoadWithRoles(writeConfig(t, feedConfig("brokers: [192.0.2.20:9092]", "sasl: scram-sha-512",
		"username_file: "+username, "password_file: "+password)), roles.Set{roles.Channel})
	if err != nil {
		t.Fatal(err)
	}
	cluster := cfg.SRE.Feed.Kafka
	if !cfg.SRE.Feed.Configured() || cluster == nil || cluster.Username != "feeder" || cluster.Password != "test-password-2" ||
		cluster.UsernameFile != "" || cluster.PasswordFile != "" || cluster.SASL != enginekafka.SASLSCRAMSHA512 {
		t.Fatal("the feed cluster's credentials were not read from their files with the references cleared")
	}
	none, err := LoadWithRoles(writeConfig(t, credentialConfig(nil)), roles.Set{roles.Channel})
	if err != nil {
		t.Fatal(err)
	}
	if none.SRE.Feed.Configured() {
		t.Fatal("a deployment stating no feed cluster has the feed configured")
	}
}

// A feed cluster stated in a shape the channel cannot reach it by refuses the load, naming the field; credentials
// written inline are refused whatever the roles.
func TestAFeedClusterInAShapeTheChannelCannotReachIsRefusedByField(t *testing.T) {
	clearCredentialEnvironment(t)
	password := writeCredential(t, "password", "test-password-2\n")
	cases := []struct {
		name  string
		roles roles.Set
		lines []string
		names string
	}{
		{"no mechanism", roles.Set{roles.Channel}, []string{"brokers: [192.0.2.20:9092]"}, "sre.feed.kafka.sasl"},
		{"no broker", roles.Set{roles.Channel}, []string{"sasl: none"}, "sre.feed.kafka.brokers"},
		{"a broker not host:port", roles.Set{roles.Channel}, []string{"brokers: [kafka]", "sasl: none"}, "sre.feed.kafka.brokers"},
		{"scram without a password", roles.Set{roles.Channel},
			[]string{"brokers: [192.0.2.20:9092]", "sasl: scram-sha-256", "username_file: " + password}, "sre.feed.kafka"},
		{"a password written inline", roles.Set{roles.Worker},
			[]string{"brokers: [192.0.2.20:9092]", "sasl: scram-sha-256", "password: test-password-2"}, "sre.feed.kafka"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := LoadWithRoles(writeConfig(t, feedConfig(test.lines...)), test.roles)
			if err == nil || !strings.Contains(err.Error(), test.names) {
				t.Fatalf("error = %v, want the load refused naming %s", err, test.names)
			}
			if strings.Contains(err.Error(), "test-password-2") {
				t.Fatalf("error = %v, carries the credential", err)
			}
		})
	}
}

// Only the channel runs the feed, so only it opens the feed cluster's credentials: a Worker not mounting them still
// starts, and a channel whose reference is absent is refused under the path written.
func TestOnlyTheChannelOpensTheFeedClustersCredentials(t *testing.T) {
	clearCredentialEnvironment(t)
	absent := filepath.Join(t.TempDir(), "absent")
	path := writeConfig(t, feedConfig("brokers: [192.0.2.20:9092]", "sasl: scram-sha-512", "username_file: "+absent, "password_file: "+absent))
	if _, err := LoadWithRoles(path, roles.Set{roles.Worker}); err != nil {
		t.Fatalf("a Worker refused the load for a credential it never opens: %v", err)
	}
	_, err := LoadWithRoles(path, roles.Set{roles.Channel})
	var reference *CredentialReferenceError
	if !errors.As(err, &reference) || reference.Field != "sre.feed.kafka.username_file" || reference.Reason != CredentialNotFound {
		t.Fatalf("error = %v, want sre.feed.kafka.username_file not_found", err)
	}
}
