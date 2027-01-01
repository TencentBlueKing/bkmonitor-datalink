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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// errProcessGone is what everything outside a killed process answers it.
var errProcessGone = errors.New("the process is gone")

// processCut is where one Worker process is cut: everything it does outside
// itself passes here - each command it sends to Redis, each query, each event
// - and once armed the cut counts what of it took effect and stops the
// process at one of them. What a process keeps to itself is gone with it, so
// two moments with no effect between them are one to whoever comes after: a
// process cut at each effect in turn is cut at every moment there is.
//
// At its effect the process is killed - nothing it does reaches anything from
// there on, the answer to that effect included - or held, the effect not
// answered until the case lets it go.
type processCut struct {
	mu    sync.Mutex
	armed bool
	at    int
	kills bool
	seen  []string
	dead  bool
	conns map[net.Conn]struct{}
	// reached is closed at the cut, and let once what is held there goes on.
	reached, let chan struct{}
	letOnce      sync.Once
	// serial has one command at a time while armed: what it changed is told
	// by the server's count of changes before it and after.
	serial sync.Mutex
}

func newProcessCut() *processCut {
	return &processCut{conns: map[net.Conn]struct{}{}, reached: make(chan struct{}), let: make(chan struct{})}
}

// arm has the process cut at its effect number at from now on, 0 for one that
// is counted and never cut.
func (cut *processCut) arm(at int, kills bool) {
	cut.mu.Lock()
	defer cut.mu.Unlock()
	cut.armed, cut.at, cut.kills = true, at, kills
}

// disarm counts no more, and returns the effects counted.
func (cut *processCut) disarm() []string {
	cut.mu.Lock()
	defer cut.mu.Unlock()
	cut.armed = false
	return append([]string(nil), cut.seen...)
}

func (cut *processCut) counting() bool {
	cut.mu.Lock()
	defer cut.mu.Unlock()
	return cut.armed
}

func (cut *processCut) gone() bool {
	cut.mu.Lock()
	defer cut.mu.Unlock()
	return cut.dead
}

// letGo has what is held at the cut go on.
func (cut *processCut) letGo() { cut.letOnce.Do(func() { close(cut.let) }) }

// kill cuts the process off from everything, at once.
func (cut *processCut) kill() {
	cut.mu.Lock()
	cut.killLocked()
	cut.mu.Unlock()
	cut.letGo()
}

func (cut *processCut) killLocked() {
	cut.dead = true
	for conn := range cut.conns {
		_ = conn.Close()
	}
}

// effect is one effect of the process's having taken place: an error once the
// process is gone, for the caller to answer it nothing.
func (cut *processCut) effect(ctx context.Context, what string) error {
	cut.mu.Lock()
	if cut.dead {
		cut.mu.Unlock()
		return errProcessGone
	}
	if !cut.armed {
		cut.mu.Unlock()
		return nil
	}
	cut.seen = append(cut.seen, what)
	if len(cut.seen) != cut.at {
		cut.mu.Unlock()
		return nil
	}
	if cut.kills {
		cut.killLocked()
		cut.mu.Unlock()
		close(cut.reached)
		return errProcessGone
	}
	cut.mu.Unlock()
	close(cut.reached)
	select {
	case <-cut.let:
	case <-ctx.Done():
		return ctx.Err()
	}
	if cut.gone() {
		return errProcessGone
	}
	return nil
}

// redisProxy is the address the process reaches the Redis server at backend
// by. changes is the server's count of the changes made to its data: a
// command that moved it had an effect, whatever its name.
func (cut *processCut) redisProxy(t *testing.T, backend string, client *redis.Client) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close(); cut.kill() })
	changes := func() int64 {
		info, err := client.Info(context.Background(), "persistence").Result()
		if err != nil {
			return -1
		}
		_, after, _ := strings.Cut(info, "rdb_changes_since_last_save:")
		count, _ := strconv.ParseInt(strings.TrimSpace(strings.SplitN(after, "\n", 2)[0]), 10, 64)
		return count
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go cut.serveRedis(conn, backend, changes)
		}
	}()
	return listener.Addr().String()
}

// adopt keeps conn to be closed with the process, false for a process gone.
func (cut *processCut) adopt(conn net.Conn) bool {
	cut.mu.Lock()
	defer cut.mu.Unlock()
	if cut.dead {
		return false
	}
	cut.conns[conn] = struct{}{}
	return true
}

func (cut *processCut) serveRedis(conn net.Conn, backend string, changes func() int64) {
	defer conn.Close()
	server, err := net.Dial("tcp", backend)
	if err != nil {
		return
	}
	defer server.Close()
	if !cut.adopt(conn) || !cut.adopt(server) {
		return
	}
	requests, replies := bufio.NewReaderSize(conn, 64<<10), bufio.NewReaderSize(server, 64<<10)
	for {
		request, args, err := readRedisCommand(requests)
		if err != nil {
			return
		}
		reply, effect, err := cut.forward(server, replies, request, changes)
		if err != nil {
			return
		}
		if name := redisCommandName(args); effect && !strings.Contains(name, besideTheRound) && cut.effect(context.Background(), "redis "+name) != nil {
			return
		}
		if _, err := conn.Write(reply); err != nil {
			return
		}
	}
}

// forward has the server run one command, and says whether it changed
// anything: only while the cut is counting.
func (cut *processCut) forward(server net.Conn, replies *bufio.Reader, request []byte, changes func() int64) ([]byte, bool, error) {
	counting, before := cut.counting(), int64(0)
	if counting {
		cut.serial.Lock()
		defer cut.serial.Unlock()
		before = changes()
	}
	if cut.gone() {
		return nil, false, errProcessGone
	}
	if _, err := server.Write(request); err != nil {
		return nil, false, err
	}
	var reply bytes.Buffer
	if err := readRedisValue(replies, &reply, nil); err != nil {
		return nil, false, err
	}
	return reply.Bytes(), counting && changes() != before, nil
}

// readRedisCommand reads one command as a client sends it, and its arguments.
func readRedisCommand(reader *bufio.Reader) ([]byte, []string, error) {
	var raw bytes.Buffer
	var args []string
	if err := readRedisValue(reader, &raw, &args); err != nil {
		return nil, nil, err
	}
	return raw.Bytes(), args, nil
}

// readRedisValue reads one RESP2 value into raw, and its bulk strings into
// strings unless it is nil.
func readRedisValue(reader *bufio.Reader, raw *bytes.Buffer, bulks *[]string) error {
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return err
	}
	raw.Write(line)
	if line[0] != '$' && line[0] != '*' {
		return nil
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(line[1:])))
	if err != nil {
		return fmt.Errorf("a RESP size %q: %w", line, err)
	}
	if line[0] == '*' {
		for range max(size, 0) {
			if err := readRedisValue(reader, raw, bulks); err != nil {
				return err
			}
		}
		return nil
	}
	if size < 0 {
		return nil
	}
	body := make([]byte, size+2)
	if _, err := io.ReadFull(reader, body); err != nil {
		return err
	}
	raw.Write(body)
	if bulks != nil {
		*bulks = append(*bulks, string(body[:size]))
	}
	return nil
}

// besideTheRound is in the keys of what a process tells the page of itself on
// a timer of its own: no part of a round, and not one its cut counts.
const besideTheRound = ":fleet:"

var redisKeyIdentity = regexp.MustCompile(`\{[^}]*\}|[0-9a-f]{16,}|[0-9]{3,}`)

// redisCommandName is a command and the key it is about, identities left out:
// what it is, whichever strategy and Slot it is of. A script fenced by the
// Query Group's ownership names those keys beside the one it writes.
func redisCommandName(args []string) string {
	if len(args) == 0 {
		return ""
	}
	name, keys := strings.ToLower(args[0]), args[1:min(len(args), 2)]
	if strings.HasPrefix(name, "eval") && len(args) > 3 {
		count, _ := strconv.Atoi(args[2])
		keys = args[3:min(len(args), 3+count)]
	}
	for _, key := range keys {
		if len(keys) == 1 || !strings.Contains(key, ":ownership:") {
			return name + " " + redisKeyIdentity.ReplaceAllString(key, "*")
		}
	}
	if len(keys) == 0 {
		return name
	}
	return name + " " + redisKeyIdentity.ReplaceAllString(keys[len(keys)-1], "*")
}

// cutQueries is the process's way to the query service: a query sent is one
// effect and its answer come back another.
type cutQueries struct {
	cut       *processCut
	transport http.RoundTripper
}

func (queries cutQueries) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := queries.cut.effect(request.Context(), "query sent"); err != nil {
		return nil, err
	}
	response, err := queries.transport.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return nil, err
	}
	if err := queries.cut.effect(request.Context(), "query answered"); err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response, nil
}

// cutEvents is the process's way to the brokers, a batch taken in halves: it
// may be cut before it, between them, and with all of it written and the
// acknowledgement not come.
type cutEvents struct {
	*recordingPhaseTwoEventSink
	cut *processCut
	// taken is told each part of a batch the brokers took.
	taken func([]contract.TriggerEventV1)
}

// cutUnacknowledged is the sink's error for a batch cut while it was being sent: whether it landed is not known
// (kafka.TriggerEventSink).
type cutUnacknowledged struct{ error }

func (cutUnacknowledged) OutputFailureKind() string { return observability.OutputFailureAckUnknown }

func (err cutUnacknowledged) Unwrap() error { return err.error }

func (events *cutEvents) WriteBatch(ctx context.Context, batch []contract.TriggerEventV1) error {
	if len(batch) == 0 {
		return events.recordingPhaseTwoEventSink.WriteBatch(ctx, batch)
	}
	if err := events.cut.effect(ctx, "events about to be written"); err != nil {
		return err
	}
	half := (len(batch) + 1) / 2
	for part, said := range []string{"half the events written", "all the events written"} {
		if part == 1 && half == len(batch) {
			// One event has no half: the last effect is all of them.
			break
		}
		if half == len(batch) {
			said = "all the events written"
		}
		from, to := part*half, min((part+1)*half, len(batch))
		if err := events.recordingPhaseTwoEventSink.WriteBatch(ctx, batch[from:to]); err != nil {
			return err
		}
		if events.taken != nil {
			events.taken(batch[from:to])
		}
		if err := events.cut.effect(ctx, said); err != nil {
			return cutUnacknowledged{err}
		}
	}
	return nil
}
