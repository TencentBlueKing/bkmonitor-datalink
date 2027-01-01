// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package kafka

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/Shopify/sarama"
	"github.com/xdg-go/scram"
)

// The SASL mechanisms a Kafka cluster is reached with, as the configuration names them. None authenticates nobody.
const (
	SASLNone        = "none"
	SASLPlain       = "plain"
	SASLSCRAMSHA256 = "scram-sha-256"
	SASLSCRAMSHA512 = "scram-sha-512"
)

// Security is how a Kafka cluster is reached beside its brokers: who the client says it is, and whether over TLS. Every
// client alarmd opens on Kafka takes it from here. Its zero value is PLAINTEXT, as SASLNone without TLS is.
type Security struct {
	SASL     string
	Username string
	Password string
	// TLS is nil for a cluster reached without it.
	TLS *TLS
}

// TLS is how the brokers' certificates are checked: against CAFile's certificates, the system's when it is empty, or
// not at all.
type TLS struct {
	CAFile             string
	InsecureSkipVerify bool
}

// SCRAM says the mechanism is one of the SCRAM ones, which a broker takes from 1.0.0 on.
func (s Security) SCRAM() bool { return s.SASL == SASLSCRAMSHA256 || s.SASL == SASLSCRAMSHA512 }

// apply puts the cluster's security into config. It reads the CA file and touches no network.
func (s Security) apply(config *sarama.Config) error {
	if s.TLS != nil {
		config.Net.TLS.Enable = true
		config.Net.TLS.Config = &tls.Config{InsecureSkipVerify: s.TLS.InsecureSkipVerify}
		if s.TLS.CAFile != "" {
			pem, err := os.ReadFile(s.TLS.CAFile)
			if err != nil {
				return fmt.Errorf("tls.ca_file: %w", err)
			}
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(pem) {
				return fmt.Errorf("tls.ca_file %s holds no PEM certificate", s.TLS.CAFile)
			}
			config.Net.TLS.Config.RootCAs = roots
		}
	}
	switch s.SASL {
	case "", SASLNone:
		return nil
	case SASLPlain:
		config.Net.SASL.Mechanism = sarama.SASLTypePlaintext
		// The first version of the handshake: every broker with SASL takes it, the oldest alarmd speaks to included
		// (MinimumBrokerVersion), and the second is only there from 1.0.0 on. What it lacks is an answer to refused
		// credentials: the broker closes the connection, which notAuthenticated says.
		config.Net.SASL.Version = sarama.SASLHandshakeV0
	case SASLSCRAMSHA256:
		config.Net.SASL.Mechanism = sarama.SASLTypeSCRAMSHA256
		config.Net.SASL.Version = sarama.SASLHandshakeV1
		config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient { return &scramClient{hash: scram.SHA256} }
	case SASLSCRAMSHA512:
		config.Net.SASL.Mechanism = sarama.SASLTypeSCRAMSHA512
		config.Net.SASL.Version = sarama.SASLHandshakeV1
		config.Net.SASL.SCRAMClientGeneratorFunc = func() sarama.SCRAMClient { return &scramClient{hash: scram.SHA512} }
	default:
		return fmt.Errorf("SASL mechanism %q is not supported", s.SASL)
	}
	config.Net.SASL.Enable = true
	config.Net.SASL.Handshake = true
	config.Net.SASL.User = s.Username
	config.Net.SASL.Password = s.Password
	return nil
}

// Secure puts security into config and checks the whole.
func Secure(config *sarama.Config, security Security) error {
	if err := security.apply(config); err != nil {
		return err
	}
	return config.Validate()
}

// scramClient is sarama's SCRAM client over xdg-go/scram.
type scramClient struct {
	hash         scram.HashGeneratorFcn
	conversation *scram.ClientConversation
}

// Begin takes the credentials as they are, as Kafka's brokers and clients do: SASLprep, which RFC 5802 asks for, would
// refuse a password Kafka takes, with the password in the error, and rewrite another.
func (c *scramClient) Begin(user, password, authzID string) error {
	client, err := c.hash.NewClientUnprepped(user, password, authzID)
	if err != nil {
		return err
	}
	c.conversation = client.NewConversation()
	return nil
}

func (c *scramClient) Step(challenge string) (string, error) { return c.conversation.Step(challenge) }

func (c *scramClient) Done() bool { return c.conversation.Done() }

// NewClient opens a client on the cluster. One that cannot open says what the first broker did: the library's own error
// for it is only that it ran out of brokers, whichever of the network, the certificate and the credentials it was.
func NewClient(brokers []string, config *sarama.Config) (sarama.Client, error) {
	client, err := sarama.NewClient(brokers, config)
	if err == nil {
		return client, nil
	}
	// Credentials a broker answers as refused are the one error of a broker's the library hands over as it is.
	if !errors.Is(err, sarama.ErrOutOfBrokers) || len(brokers) == 0 {
		return nil, notAuthenticated(config, err)
	}
	broker, asked := openBroker(brokers[0], config)
	if asked == nil {
		// What the client asked. ApiVersions is no test: a broker answers it to a client that has not authenticated.
		_, asked = broker.GetMetadata(&sarama.MetadataRequest{})
		asked = noAnswer(config, asked)
		_ = broker.Close()
	}
	if asked == nil {
		return nil, err
	}
	return nil, fmt.Errorf("broker %s: %w", brokers[0], asked)
}

// openBroker is a connection to one broker, authenticated as config says.
func openBroker(addr string, config *sarama.Config) (*sarama.Broker, error) {
	broker := sarama.NewBroker(addr)
	if err := broker.Open(config); err != nil {
		return nil, err
	}
	if connected, err := broker.Connected(); err != nil || !connected {
		_ = broker.Close()
		if err == nil {
			err = errors.New("not connected")
		}
		return nil, notAuthenticated(config, err)
	}
	return broker, nil
}

// notAuthenticated names what a connection that asks for SASL was refused for; the certificate is only checked by the
// first bytes the client writes, which are then the handshake's.
func notAuthenticated(config *sarama.Config, err error) error {
	mechanism := config.Net.SASL.Mechanism
	switch {
	case !config.Net.SASL.Enable:
		return err
	case errors.Is(err, sarama.ErrUnsupportedSASLMechanism):
		return fmt.Errorf("the broker does not take SASL %s: %w", mechanism, err)
	case errors.Is(err, sarama.ErrSASLAuthenticationFailed):
		return fmt.Errorf("the broker refused the user or its password (SASL %s): %w", mechanism, err)
	case errors.Is(err, sarama.ErrIllegalSASLState):
		return fmt.Errorf("the port does not take SASL: %w", err)
	case closedByBroker(err) && mechanism == sarama.SASLTypePlaintext:
		return fmt.Errorf("the broker closed the connection while the client authenticated (SASL %s): the user or its "+
			"password is refused, or the port differs in TLS: %w", mechanism, err)
	case closedByBroker(err):
		return fmt.Errorf("the broker closed the connection while the client authenticated (SASL %s): the port differs in "+
			"TLS, or the broker is older than 1.0.0, the first to take SCRAM as the client speaks it: %w", mechanism, err)
	}
	return untrusted(err)
}

// noAnswer names why a connected broker did not answer a question, where its error does not. A broker that took the
// client's credentials is reached as configured, and closed the connection for something else.
func noAnswer(config *sarama.Config, err error) error {
	if closedByBroker(err) && !config.Net.SASL.Enable {
		return fmt.Errorf("the broker closed the connection instead of answering, as a port does whose SASL or TLS is not "+
			"as configured: %w", err)
	}
	return untrusted(err)
}

func untrusted(err error) error {
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &certificate) {
		return fmt.Errorf("the broker's certificate is not trusted: %w", err)
	}
	return err
}

// closedByBroker says the connection ended where an answer was due. It may end inside one: a JVM broker's TLS port says
// a TLS alert, shorter than any answer, to a client that does not speak TLS.
func closedByBroker(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}
