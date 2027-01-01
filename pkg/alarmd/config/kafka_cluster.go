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
	"fmt"
	"net"
	"strconv"
	"strings"

	enginekafka "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/kafka"
)

// KafkaClusterConfig is one Kafka cluster as alarmd reaches it: the output's, a realtime input cluster, the feed's.
type KafkaClusterConfig struct {
	Brokers []string `yaml:"brokers"`
	// SASL is one of enginekafka's mechanisms. The realtime input and the feed state it; the output, which was
	// PLAINTEXT before it could be stated, is none when it is not.
	SASL         string         `yaml:"sasl"`
	UsernameFile string         `yaml:"username_file"`
	PasswordFile string         `yaml:"password_file"`
	TLS          KafkaTLSConfig `yaml:"tls"`
	// Username and Password are resolved from their files (resolveCredentials).
	Username string `yaml:"-" json:"-"`
	Password string `yaml:"-" json:"-"`
	// InlineUsername and InlinePassword are only here to be refused: the credentials are given by file, never written
	// in the configuration, whose values are kept with the deployment's.
	InlineUsername string `yaml:"username" json:"-"`
	InlinePassword string `yaml:"password" json:"-"`
}

// KafkaTLSConfig is whether a cluster is reached over TLS and what its brokers' certificates are checked against: the
// certificates in CAFile, the system's when it is empty.
type KafkaTLSConfig struct {
	Enabled            bool   `yaml:"enabled"`
	CAFile             string `yaml:"ca_file"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
}

// Security is the cluster's security as its client takes it.
func (c KafkaClusterConfig) Security() enginekafka.Security {
	security := enginekafka.Security{SASL: c.SASL, Username: c.Username, Password: c.Password}
	if c.TLS.Enabled {
		security.TLS = &enginekafka.TLS{CAFile: c.TLS.CAFile, InsecureSkipVerify: c.TLS.InsecureSkipVerify}
	}
	return security
}

// credentialReferences are the cluster's credentials, none for a cluster not stated.
func (c *KafkaClusterConfig) credentialReferences(field string) []credentialReference {
	if c == nil {
		return nil
	}
	return []credentialReference{
		{field: field + ".username", value: &c.Username, file: &c.UsernameFile},
		{field: field + ".password", value: &c.Password, file: &c.PasswordFile}}
}

// stated refuses a cluster written in a shape no process takes, whatever the roles: none at all, or credentials
// written inline, which are given by file only.
func (c *KafkaClusterConfig) stated(field string) error {
	if c == nil {
		return fmt.Errorf("%s: a cluster states its brokers and sasl", field)
	}
	if c.InlineUsername != "" || c.InlinePassword != "" {
		return fmt.Errorf("%s: username and password are given by username_file and password_file only", field)
	}
	return nil
}

// reachable refuses a cluster the process that opens it cannot reach by, naming the field: no broker or one not
// host:port or given twice, and what secured refuses.
func (c *KafkaClusterConfig) reachable(field string) error {
	if len(c.Brokers) == 0 {
		return fmt.Errorf("%s.brokers: at least one broker is required", field)
	}
	seen := make(map[string]bool, len(c.Brokers))
	for _, broker := range c.Brokers {
		if !hostPort(broker) {
			return fmt.Errorf("%s.brokers: %q is not host:port", field, broker)
		}
		if seen[broker] {
			return fmt.Errorf("%s.brokers: %q is given twice", field, broker)
		}
		seen[broker] = true
	}
	return c.secured(field)
}

// secured refuses a security no client can be made of, naming the field: a mechanism not stated or not one alarmd has,
// one without both credentials, none with one, and TLS settings that contradict each other.
func (c *KafkaClusterConfig) secured(field string) error {
	switch c.SASL {
	case enginekafka.SASLNone:
		if c.Username != "" || c.Password != "" {
			return fmt.Errorf("%s: sasl %s takes no username_file or password_file", field, c.SASL)
		}
	case enginekafka.SASLPlain, enginekafka.SASLSCRAMSHA256, enginekafka.SASLSCRAMSHA512:
		if c.Username == "" || c.Password == "" {
			return fmt.Errorf("%s: sasl %s needs username_file and password_file", field, c.SASL)
		}
	default:
		return fmt.Errorf("%s.sasl %q must be one of %s, %s, %s, %s", field, c.SASL, enginekafka.SASLNone,
			enginekafka.SASLPlain, enginekafka.SASLSCRAMSHA256, enginekafka.SASLSCRAMSHA512)
	}
	switch {
	case !c.TLS.Enabled && (c.TLS.CAFile != "" || c.TLS.InsecureSkipVerify):
		return fmt.Errorf("%s.tls: ca_file and insecure_skip_verify are for tls.enabled: true", field)
	case c.TLS.CAFile != "" && c.TLS.InsecureSkipVerify:
		return fmt.Errorf("%s.tls: ca_file checks the brokers' certificates and insecure_skip_verify does not; give one", field)
	}
	return nil
}

// hostPort says broker is canonical host:port.
func hostPort(broker string) bool {
	if strings.TrimSpace(broker) != broker {
		return false
	}
	host, port, err := net.SplitHostPort(broker)
	number, parseErr := strconv.Atoi(port)
	return err == nil && host != "" && parseErr == nil && number > 0 && number <= 65535
}
