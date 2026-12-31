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
	"sync"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// earlyLeaseHolder is a Query Group's runtime that holds the lease its Slots
// write under.
type earlyLeaseHolder interface {
	earlyLeaseAuthority() (execution.LeaseAuthority, bool)
}

// The production runtime holds its lease: were its method renamed, every
// early write would be refused as holding none.
var _ earlyLeaseHolder = (*productionPhaseTwoQueryGroup)(nil)

// earlyLeaseAuthority is the session the Query Group's Runner and its Slots
// write under (scheduler.NewRunner takes the same one): an event written
// early is admitted against the lease a Slot's is.
func (runtime *productionPhaseTwoQueryGroup) earlyLeaseAuthority() (execution.LeaseAuthority, bool) {
	if runtime == nil || runtime.session == nil {
		return nil, false
	}
	return runtime.session, true
}

// EnterLease is execution.LeaseAuthorities over the Query Groups this
// replica holds: an early write is owned work on its Query Group as a
// lookback supplement is (enterOwnedWork), counted in flight on its current
// lifecycle until done, refused once the lifecycle is detached or the
// replica draining, and a handover's drain waits for it. A runtime holding
// no lease refuses it, nothing counted.
func (bundle *phaseTwoWorkerBundle) EnterLease(queryGroup execution.QueryGroupIdentity) (execution.LeaseAuthority, func(), bool) {
	lifecycle, owned := bundle.enterOwnedWork(queryGroup, workEarlyWrite)
	if !owned {
		return nil, nil, false
	}
	// Once however often called: a second exit would take the count below
	// zero, and a handover would wait on work gone or release under work in
	// flight.
	done := sync.OnceFunc(func() { bundle.exitOwnedWork(lifecycle, workEarlyWrite) })
	holder, holds := lifecycle.runner.(earlyLeaseHolder)
	if !holds {
		done()
		return nil, nil, false
	}
	authority, held := holder.earlyLeaseAuthority()
	if !held {
		done()
		return nil, nil, false
	}
	return authority, done, true
}

var _ execution.LeaseAuthorities = (*phaseTwoWorkerBundle)(nil)
