// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.

package main

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/observability"
)

// closeFailingOwnership is a Worker's ownership whose close fails with err.
type closeFailingOwnership struct {
	*fakePhaseTwoOwnership
	err error
}

func (owner *closeFailingOwnership) Close() error { return owner.err }

// A shutdown's error names the step each of its parts came from, and is still the error it wraps: a failed shutdown
// says in one read where it failed. A connection closed twice, said with no step, is what left a shutdown failure
// unplaced.
func TestAShutdownErrorNamesTheStepItCameFrom(t *testing.T) {
	closed := &net.OpError{Op: "close", Net: "tcp", Err: net.ErrClosed}
	for name, test := range map[string]struct {
		ownership error
		resources error
		step      string
	}{
		"the ownership's close": {ownership: closed, step: "close ownership: "},
		"the resources' close":  {resources: closed, step: "close resources: "},
	} {
		owner := &closeFailingOwnership{err: test.ownership, fakePhaseTwoOwnership: &fakePhaseTwoOwnership{
			assigned: []execution.QueryGroupIdentity{"query-group-1"}, runner: newFakePhaseTwoQueryGroup(),
		}}
		bundle, err := newPhaseTwoWorkerBundle(phaseTwoWorkerBundleDependencies{
			Config: validGoAccessRuntimeConfig(), Health: newPhaseTwoApplicationHealth(),
			Control: &fakePhaseTwoControl{queryGroups: []execution.QueryGroupIdentity{"query-group-1"}}, Ownership: owner,
			Now: time.Now, CloseResources: func(context.Context) error { return test.resources },
			Observer: observability.ObserverFunc(func(context.Context, observability.Observation) {}),
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := bundle.Start(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err = bundle.Shutdown(context.Background())
		if err == nil || !strings.HasPrefix(err.Error(), test.step) || !errors.Is(err, net.ErrClosed) {
			t.Errorf("%s: Shutdown() error = %v, want it said from %q and still a closed connection", name, err, test.step)
		}
	}
}
