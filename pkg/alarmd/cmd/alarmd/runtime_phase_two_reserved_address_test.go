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
	"net"
	"testing"
)

// An address reserved for a bundle stays bound until its stream is served on it: nothing else - another case's
// listener, a connection's local port - takes it in between, and the stream is served on the very listener reserved.
func TestAReservedBundleAddressIsStillTheBundlesWhenItsStreamIsServed(t *testing.T) {
	address := reserveAddressForBundle(t)
	if other, err := net.Listen("tcp", address); err == nil {
		_ = other.Close()
		t.Fatalf("another listener bound %s between its reservation and its stream", address)
	}
	served, err := listenTracked(address)
	if err != nil {
		t.Fatalf("listenTracked(%s) = %v, want the reserved listener", address, err)
	}
	defer served.Close()
	if served.Addr().String() != address {
		t.Fatalf("the stream is served on %s, want %s", served.Addr(), address)
	}
	if _, held := heldListeners.Load(address); held {
		t.Fatal("the reserved listener is still held after its stream took it")
	}
}
