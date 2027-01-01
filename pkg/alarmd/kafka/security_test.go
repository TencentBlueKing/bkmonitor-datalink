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
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shopify/sarama"
	"github.com/xdg-go/scram"
)

// brokerPassword holds a character SASLprep refuses and one it rewrites: Kafka prepares neither side's.
const (
	brokerUser     = "demo-user"
	brokerPassword = "demo-\tPassw0rd-\u00aa-7f3a"
	// passwordPart is of it, and stays as it is however an error quotes the whole.
	passwordPart = "Passw0rd"
)

// saslListener is a broker's SASL port: a connection is handed on once its client has authenticated with the mechanism
// the port takes. Refused credentials close the connection of a PLAIN client on the first version of the handshake,
// which names no reason; a SCRAM client's, on the second version, are answered as refused.
type saslListener struct {
	net.Listener
	mechanism string
}

func (l saslListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.authenticate(conn) == nil {
			return conn, nil
		}
		_ = conn.Close()
	}
}

func (l saslListener) authenticate(conn net.Conn) error {
	correlation, version, body, err := readRequest(conn, 17)
	if err != nil {
		return err
	}
	asked, code := string(body[2:]), uint16(0)
	if (asked == "PLAIN") != (version == 0) {
		return fmt.Errorf("version %d of the handshake for %s", version, asked)
	}
	if asked != l.mechanism {
		code = uint16(sarama.ErrUnsupportedSASLMechanism)
	}
	answer := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint16(correlation, code), 1)
	answer = append(binary.BigEndian.AppendUint16(answer, uint16(len(l.mechanism))), l.mechanism...)
	if err := writeSized(conn, answer); err != nil {
		return err
	}
	if l.mechanism == "PLAIN" {
		// RFC 4616.
		token, err := readSized(conn)
		if err != nil {
			return err
		}
		if string(token) != "\x00"+brokerUser+"\x00"+brokerPassword {
			return errors.New("refused")
		}
		return writeSized(conn, nil)
	}
	return l.authenticateSCRAM(conn)
}

// authenticateSCRAM is RFC 5802 over SaslAuthenticate requests, on the hash the mechanism's name says.
func (l saslListener) authenticateSCRAM(conn net.Conn) error {
	hash := map[string]scram.HashGeneratorFcn{"SCRAM-SHA-256": scram.SHA256, "SCRAM-SHA-512": scram.SHA512}[l.mechanism]
	user, err := hash.NewClientUnprepped(brokerUser, brokerPassword, "")
	if err != nil {
		return err
	}
	server, err := hash.NewServer(func(name string) (scram.StoredCredentials, error) {
		if name != brokerUser {
			return scram.StoredCredentials{}, errors.New("no such user")
		}
		return user.GetStoredCredentials(scram.KeyFactors{Salt: "salt", Iters: 4096}), nil
	})
	if err != nil {
		return err
	}
	for conversation := server.NewConversation(); !conversation.Done(); {
		correlation, _, body, err := readRequest(conn, 36)
		if err != nil {
			return err
		}
		challenge, refused := conversation.Step(string(body[4:]))
		code := uint16(0)
		if refused != nil {
			code = uint16(sarama.ErrSASLAuthenticationFailed)
		}
		// The error, no message for it, the bytes.
		answer := binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(correlation, code), 0xffff)
		answer = append(binary.BigEndian.AppendUint32(answer, uint32(len(challenge))), challenge...)
		if err := writeSized(conn, answer); err != nil || refused != nil {
			return errors.Join(err, refused)
		}
	}
	return nil
}

// endingListener is a port that ends each connection on its first request: it says last, and resets the connection when
// that is nothing.
type endingListener struct {
	net.Listener
	last []byte
}

// notTLS is the alert a JVM broker's TLS port says to a client that does not speak TLS.
var notTLS = []byte{21, 3, 3, 0, 2, 2, 80}

func (l endingListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		_, _ = readSized(conn)
		if _, _ = conn.Write(l.last); l.last == nil {
			_ = conn.(*net.TCPConn).SetLinger(0)
		}
		_ = conn.Close()
	}
}

// readRequest is a request's correlation id, its version and its body after the client id, refused when it is of
// another api. A broker answers ApiVersions to a client that has not authenticated, and so do these.
func readRequest(conn net.Conn, key uint16) (correlation []byte, version uint16, body []byte, err error) {
	request, err := readSized(conn)
	for ; err == nil && binary.BigEndian.Uint16(request) == 18; request, err = readSized(conn) {
		if err := writeSized(conn, append(append([]byte(nil), request[4:8]...), 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 3)); err != nil {
			return nil, 0, nil, err
		}
	}
	if err != nil {
		return nil, 0, nil, err
	}
	if got := binary.BigEndian.Uint16(request); got != key {
		return nil, 0, nil, fmt.Errorf("request %d, want %d", got, key)
	}
	return append([]byte(nil), request[4:8]...), binary.BigEndian.Uint16(request[2:]), request[10+int(binary.BigEndian.Uint16(request[8:])):], nil
}

func writeSized(conn net.Conn, body []byte) error {
	_, err := conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...))
	return err
}

func readSized(conn net.Conn) ([]byte, error) {
	var size [4]byte
	if _, err := io.ReadFull(conn, size[:]); err != nil {
		return nil, err
	}
	body := make([]byte, binary.BigEndian.Uint32(size[:]))
	_, err := io.ReadFull(conn, body)
	return body, err
}

// The output is opened on a broker that asks for a user, for TLS, for both or for neither; what refuses it is named,
// and the password is in no error.
func TestTheOutputOpensOnABrokerAsItIsReached(t *testing.T) {
	authority := httptest.NewUnstartedServer(nil)
	authority.StartTLS()
	defer authority.Close()
	certificate := authority.TLS.Certificates[0]
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	notPEM := filepath.Join(t.TempDir(), "not.pem")
	if err := os.WriteFile(notPEM, []byte("no certificate"), 0o600); err != nil {
		t.Fatal(err)
	}

	plain := Security{SASL: SASLPlain, Username: brokerUser, Password: brokerPassword}
	scram256 := Security{SASL: SASLSCRAMSHA256, Username: brokerUser, Password: brokerPassword}
	scram512 := Security{SASL: SASLSCRAMSHA512, Username: brokerUser, Password: brokerPassword}
	other := func(security Security) Security { security.Password += "x"; return security }
	with := func(security Security, tls TLS) Security { security.TLS = &tls; return security }
	for _, test := range []struct {
		name string
		// asks and overTLS are the broker's port: the mechanism it takes, none when empty, "reset" for a port that
		// resets its connections, "tls alert" for one that says it is not spoken TLS to, and whether it is a TLS one.
		asks     string
		overTLS  bool
		security Security
		// refused is what the error says; empty when the output opens.
		refused string
	}{
		{"no authentication", "", false, Security{}, ""},
		{"no authentication, stated", "", false, Security{SASL: SASLNone}, ""},
		{"plain", "PLAIN", false, plain, ""},
		{"plain, another password", "PLAIN", false, other(plain), "the user or its password is refused"},
		{"plain asked of a scram broker", "SCRAM-SHA-512", false, plain, "does not take SASL PLAIN"},
		{"scram-sha-256", "SCRAM-SHA-256", false, scram256, ""},
		{"scram-sha-256, another password", "SCRAM-SHA-256", false, other(scram256), "refused the user or its password"},
		{"scram-sha-256 asked of a scram-sha-512 broker", "SCRAM-SHA-512", false, scram256, "does not take SASL SCRAM-SHA-256"},
		{"scram-sha-512", "SCRAM-SHA-512", false, scram512, ""},
		{"scram-sha-512, another password", "SCRAM-SHA-512", false, other(scram512), "refused the user or its password"},
		{"no user given to a broker that asks for one", "PLAIN", false, Security{}, "SASL or TLS is not as configured"},
		{"a user given to a broker that asks for none", "", false, scram512, "the port does not take SASL"},
		{"the connection reset", "reset", false, plain, "the user or its password is refused"},
		{"the connection reset on scram", "reset", false, scram512, "older than 1.0.0"},
		{"no tls to a jvm broker's tls port", "tls alert", false, Security{}, "SASL or TLS is not as configured"},
		{"plain to a jvm broker's tls port without tls", "tls alert", false, plain, "differs in TLS"},
		{"tls", "", true, with(Security{}, TLS{CAFile: caFile}), ""},
		{"tls, the certificate unknown", "", true, with(Security{}, TLS{}), "certificate is not trusted"},
		{"tls, the certificate not checked", "", true, with(Security{}, TLS{InsecureSkipVerify: true}), ""},
		{"no tls to a tls port", "", true, Security{}, "SASL or TLS is not as configured"},
		{"plain over tls", "PLAIN", true, with(plain, TLS{CAFile: caFile}), ""},
		{"scram-sha-512 over tls", "SCRAM-SHA-512", true, with(scram512, TLS{CAFile: caFile}), ""},
		{"plain over tls, the certificate unknown", "PLAIN", true, with(plain, TLS{}), "certificate is not trusted"},
		{"plain to a tls port without tls", "PLAIN", true, plain, "differs in TLS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			if test.overTLS {
				listener = tls.NewListener(listener, &tls.Config{Certificates: []tls.Certificate{certificate}})
			}
			switch test.asks {
			case "":
			case "reset":
				listener = endingListener{listener, nil}
			case "tls alert":
				listener = endingListener{listener, notTLS}
			default:
				listener = saslListener{Listener: listener, mechanism: test.asks}
			}
			coordinates := validDecisionSinkConfig()
			broker := sarama.NewMockBrokerListener(quietReporter{t}, 1, listener)
			defer broker.Close()
			broker.SetHandlerByMap(map[string]sarama.MockResponse{
				"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).
					SetLeader(coordinates.OutputTopic, 0, broker.BrokerID()),
				"ApiVersionsRequest": sarama.NewMockWrapper(&sarama.ApiVersionsResponse{ApiVersions: []*sarama.ApiVersionsResponseBlock{{ApiKey: 0, MinVersion: 0, MaxVersion: 3}}}),
				// What a port without SASL answers a client that asks for it.
				"SaslHandshakeRequest": sarama.NewMockSaslHandshakeResponse(t).SetError(sarama.ErrIllegalSASLState),
			})
			coordinates.Brokers, coordinates.Security = []string{broker.Addr()}, test.security
			opener, err := PrepareTriggerEventSink(coordinates)
			if err != nil {
				t.Fatal(err)
			}
			sink, err := opener.Open()
			if err == nil {
				err = sink.Close()
			}
			if (err == nil) != (test.refused == "") || err != nil && !strings.Contains(err.Error(), test.refused) {
				t.Fatalf("open: %v, want %q", err, test.refused)
			}
			if err != nil && strings.Contains(err.Error(), passwordPart) {
				t.Fatalf("the error carries the password: %v", err)
			}
			// A reader's client, which asks for the metadata as it opens and nothing before, says the same.
			reading := *opener.config
			reading.Metadata.Full, reading.Metadata.Retry.Max = true, 0
			client, err := NewClient(coordinates.Brokers, &reading)
			if err == nil {
				err = client.Close()
			}
			if (err == nil) != (test.refused == "") || err != nil && !strings.Contains(err.Error(), test.refused) {
				t.Fatalf("client: %v, want %q", err, test.refused)
			}
			if err != nil && strings.Contains(err.Error(), passwordPart) {
				t.Fatalf("the client's error carries the password: %v", err)
			}
		})
	}

	for name, security := range map[string]Security{
		"a mechanism alarmd has not": {SASL: "gssapi", Username: "u", Password: "p"},
		"plain without a password":   {SASL: SASLPlain, Username: "u"},
		"a CA file that is absent":   {TLS: &TLS{CAFile: filepath.Join(t.TempDir(), "absent.pem")}},
		"a CA file without one":      {TLS: &TLS{CAFile: notPEM}},
	} {
		coordinates := validDecisionSinkConfig()
		coordinates.Security = security
		if _, err := PrepareTriggerEventSink(coordinates); err == nil {
			t.Errorf("%s was accepted before the network is touched", name)
		}
	}
}

// A broker that goes away once it took the credentials is not said to be reached otherwise than configured.
func TestABrokerGoneOnceAuthenticatedIsNotSaidMisconfigured(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ending := endingListener{saslListener{Listener: listener, mechanism: "PLAIN"}, []byte{}}
	broker := sarama.NewMockBrokerListener(quietReporter{t}, 1, ending)
	defer broker.Close()
	coordinates := validDecisionSinkConfig()
	coordinates.Brokers = []string{broker.Addr()}
	coordinates.Security = Security{SASL: SASLPlain, Username: brokerUser, Password: brokerPassword}
	opener, err := PrepareTriggerEventSink(coordinates)
	if err != nil {
		t.Fatal(err)
	}
	_, opened := opener.Open()
	reading := *opener.config
	reading.Metadata.Full, reading.Metadata.Retry.Max = true, 0
	_, read := NewClient(coordinates.Brokers, &reading)
	for what, err := range map[string]error{"open": opened, "client": read} {
		if err == nil || !strings.Contains(err.Error(), broker.Addr()) || !strings.Contains(err.Error(), "EOF") ||
			strings.Contains(err.Error(), "as configured") || strings.Contains(err.Error(), "refused") {
			t.Errorf("%s: %v, want the broker and what its connection ended with, no more", what, err)
		}
	}
}

// quietReporter is a mock broker's reporter where refused connections are the case: the broker reports each connection
// that ends in the middle of a request as an error.
type quietReporter struct{ *testing.T }

func (r quietReporter) Error(args ...interface{}) { r.Log(args...) }

func (r quietReporter) Errorf(format string, args ...interface{}) { r.Logf(format, args...) }
