// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package execution

import (
	"context"
	"errors"
	"testing"
	"time"
)

// refusedLease is an authority whose refused confirmation ends it: its
// deadline is then zero, as a Session's is once it stops accepting.
type refusedLease struct{ deadline time.Time }

func (lease *refusedLease) Deadline() time.Time { return lease.deadline }

func (lease *refusedLease) Confirm(context.Context, time.Time) error {
	lease.deadline = time.Time{}
	return errors.New("stale fence")
}

// A write held back by a refused confirmation says what the lease had left
// when it asked, not the distance to a deadline the refusal took away.
func TestARefusedConfirmationSaysWhatTheLeaseHadLeft(t *testing.T) {
	now := time.Unix(1_788_000_000, 0)
	short := HoldLease(context.Background(), &refusedLease{deadline: now.Add(4 * time.Second)},
		func() time.Time { return now }, 11*time.Second)
	if short == nil || short.Cause != LeaseShortRefused || short.Remaining != 4*time.Second {
		t.Fatalf("HoldLease() = %+v, want it refused with four seconds left", short)
	}
}
