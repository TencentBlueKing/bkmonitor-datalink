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
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/testwait"
)

// unansweredConn is a connection whose reads return once let go, not as it is
// closed, and which is closed once: again, it says so as a socket does.
type unansweredConn struct {
	net.Conn
	closed chan struct{}
	letGo  chan struct{}
	once   sync.Once
}

func (conn *unansweredConn) Write(raw []byte) (int, error) { return len(raw), nil }

func (conn *unansweredConn) Read([]byte) (int, error) {
	<-conn.letGo
	return 0, net.ErrClosed
}

func (conn *unansweredConn) Close() error {
	err := error(&net.OpError{Op: "close", Net: "tcp", Err: net.ErrClosed})
	conn.once.Do(func() { err = nil; close(conn.closed) })
	return err
}

// clientClosedInPart is a client that has closed its one connection itself, the
// context of the command on it having ended, and not let it go yet.
func clientClosedInPart(t *testing.T) *redis.Client {
	t.Helper()
	near, far := net.Pipe()
	conn := &unansweredConn{Conn: near, closed: make(chan struct{}), letGo: make(chan struct{})}
	client := redis.NewClient(&redis.Options{MaxRetries: -1, ReadTimeout: -1, WriteTimeout: -1,
		Dialer: func(context.Context, string, string) (net.Conn, error) { return conn, nil }})
	ctx, cancel := context.WithCancel(testwait.Context(t))
	answered := make(chan error, 1)
	go func() { answered <- client.Ping(ctx).Err() }()
	t.Cleanup(func() {
		close(conn.letGo)
		<-answered
		_, _ = near.Close(), far.Close()
	})
	testwait.Until(t, "the command holds the connection", func() bool { return client.PoolStats().TotalConns == 1 })
	cancel()
	select {
	case <-conn.closed:
	case <-testwait.Expired(t):
		t.Fatal("the client did not close the connection of the command whose context ended")
	}
	return client
}

// A stop that finds a command's context just ended closes a connection the
// Redis client closed itself. It is a stop that went well; a close that failed
// is still said, with its step.
func TestAStopClosesAClientWhoseConnectionIsClosedAlready(t *testing.T) {
	err := clientClosedInPart(t).Close()
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Close() error = %v, want the connection said closed already", err)
	}
	if err := closeStep("close control", err); err != nil {
		t.Errorf("the step says %v, want nothing", err)
	}
	failed := errors.New("no route to host")
	if err := closeStep("close control", failed); !errors.Is(err, failed) || err.Error() != "close control: no route to host" {
		t.Errorf("the step says %v, want the failure and the step", err)
	}
}

// Of several clients closed together the one closed already is not said, and
// does not hide the one whose close failed.
func TestAClientClosedAlreadyDoesNotHideOneWhoseCloseFailed(t *testing.T) {
	failing := redis.NewClient(&redis.Options{})
	if err := failing.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closeClients("close owned client", []redis.UniversalClient{clientClosedInPart(t), failing}); err == nil ||
		err.Error() != "close owned client 1: redis: client is closed" {
		t.Errorf("closing both says %v, want the second's failure alone", err)
	}
	if err := closeClients("close owned client", []redis.UniversalClient{clientClosedInPart(t)}); err != nil {
		t.Errorf("closing the one closed already says %v, want nothing", err)
	}
}
