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
	"reflect"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/metric"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/saltswitch"
)

// The Leader writes its confirmations each round as the whole hash at the configured key (006 design 7.2 item 3):
// __schema__ "1" and one field a table, <tenant>|<table>, whose value is {mode, for_from, at}, with a TTL no shorter
// than metadata waits for a confirmation - a Leader lost for a while leaves the hash, and metadata waits rather than
// turn salt off under groups still split by it - and a hash of __schema__ alone while it confirms nothing, so metadata
// waits. Each write replaces the whole hash: a field it does not write is gone. A table a group of which the publication
// splits by salt is not confirmed until it no longer does. A publication that cannot be read renews what was confirmed
// and confirms nothing new; no key, nothing is written.
func TestTheLeaderWritesItsConfirmationsAsTheWholeHashEachRound(t *testing.T) {
	// metadataAckWait is how long metadata waits for a confirmation before it gives the switchover up (006 design 7.2
	// item 3): 30 minutes.
	const metadataAckWait = 30 * time.Minute
	_, client := startPhaseTwoRedis(t)
	ctx := context.Background()
	at := time.Unix(1_800_000_000, 0)
	windows := map[string][]saltswitch.Window{}
	salted := map[string]bool{}
	var publication error
	acks := &saltAcks{client: client, key: "bk_monitorv3.ce.cache.salt_mode_acks",
		windows: func(context.Context) map[string][]saltswitch.Window { return windows },
		salted:  func(context.Context) (map[string]bool, error) { return salted, publication },
		now:     func() time.Time { return at }}
	read := func() map[string]string {
		t.Helper()
		values, err := client.HGetAll(ctx, acks.key).Result()
		if err != nil {
			t.Fatal(err)
		}
		if ttl := client.TTL(ctx, acks.key).Val(); ttl < metadataAckWait || ttl > saltAcksTTL {
			t.Fatalf("the hash's TTL %v, want no shorter than metadata's wait %v, up to %v", ttl, metadataAckWait, saltAcksTTL)
		}
		return values
	}
	// A field no round of this Leader wrote - another Leader's, an older binary's - is gone after its first.
	if err := client.HSet(ctx, acks.key, "tenant-z|gone", `{"mode":"series_hash","for_from":1,"at":2}`).Err(); err != nil {
		t.Fatal(err)
	}
	if err := acks.write(ctx); err != nil {
		t.Fatal(err)
	}
	if got := read(); !reflect.DeepEqual(got, map[string]string{"__schema__": "1"}) {
		t.Fatalf("nothing open, a field left from before: the hash %v, want __schema__ alone", got)
	}
	windows["tenant-a|system.cpu"] = []saltswitch.Window{{Kind: saltswitch.KindDisable, From: 1_799_999_000}}
	salted["tenant-a|system.cpu"] = true
	if err := acks.write(ctx); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 1 {
		t.Fatalf("a disable open, the table split by salt: the hash %v, want no confirmation yet", got)
	}
	delete(salted, "tenant-a|system.cpu")
	if err := acks.write(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"__schema__": "1",
		"tenant-a|system.cpu": `{"mode":"series_hash","for_from":1799999000,"at":1800000000}`}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the table no longer split by salt: the hash %v, want %v", got, want)
	}
	at = at.Add(time.Minute)
	publication = errors.New("activation head unreadable")
	windows["tenant-b|system.mem"] = []saltswitch.Window{{Kind: saltswitch.KindRekey, From: 1_799_999_500}}
	if err := acks.write(ctx); err != nil {
		t.Fatal(err)
	}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("the publication unreadable: the hash %v, want what was confirmed renewed and nothing new", got)
	}
	none := &saltAcks{client: client, windows: acks.windows, salted: acks.salted, now: acks.now}
	if err := none.write(ctx); err != nil {
		t.Fatal(err)
	}
}

// A successful publication sets how many realtime Query Groups it splits by salt and how many it holds by why, and
// counts each group split by salt the publication before did not, and each no longer split by salt that it did, by
// why (016 section 4). The first publication of the process only sets them: what was split before it led is not known.
func TestAPublicationsSaltModesAreReadAndItsChangesCounted(t *testing.T) {
	recorder := metric.NewRecorder(metric.BuildInfo{})
	runtime := &productionPhaseTwoControl{dependencies: productionPhaseTwoControlDependencies{Recorder: recorder}}
	salted := func(group string, reason string) controlplane.RealtimeSaltMode {
		return controlplane.RealtimeSaltMode{QueryGroup: execution.QueryGroupIdentity(group), Partitions: 8, Pieces: 4, Reason: reason}
	}
	hashed := func(group, reason string) controlplane.RealtimeSaltMode {
		return controlplane.RealtimeSaltMode{QueryGroup: execution.QueryGroupIdentity(group), Pieces: 4, Reason: reason}
	}
	read := func(name string, labels map[string]string) float64 { return counterValue(t, recorder, name, labels) }
	runtime.observeRealtimeSaltModes([]controlplane.RealtimeSaltMode{salted("a", ""), salted("b", controlplane.SaltHeldVersionShort),
		hashed("c", controlplane.SaltHeldAcksOff)})
	if groups, kept, off, entered := read("alarmd_realtime_salt_groups", nil),
		read("alarmd_realtime_salt_held_groups", map[string]string{"reason": controlplane.SaltHeldVersionShort}),
		read("alarmd_realtime_salt_held_groups", map[string]string{"reason": controlplane.SaltHeldAcksOff}),
		read("alarmd_realtime_salt_entered_total", nil); groups != 2 || kept != 1 || off != 1 || entered != 0 {
		t.Fatalf("the first publication: %v groups split by salt, %v kept, %v off, %v entered; want 2, 1, 1 and none counted",
			groups, kept, off, entered)
	}
	runtime.observeRealtimeSaltModes([]controlplane.RealtimeSaltMode{salted("a", ""), hashed("b", controlplane.SaltHeldWindowOpen),
		salted("c", "")})
	if groups, entered, left, kept := read("alarmd_realtime_salt_groups", nil), read("alarmd_realtime_salt_entered_total", nil),
		read("alarmd_realtime_salt_left_total", map[string]string{"reason": controlplane.SaltHeldWindowOpen}),
		read("alarmd_realtime_salt_held_groups", map[string]string{"reason": controlplane.SaltHeldVersionShort}); groups != 2 ||
		entered != 1 || left != 1 || kept != 0 {
		t.Fatalf("c split by salt, b sent back: %v groups, %v entered, %v left as window_open, %v kept; want 2, 1, 1, 0",
			groups, entered, left, kept)
	}
}

// saltStepDowns counts the reconciler's step-downs for controlLeaderSteppedDown.
type saltStepDowns struct{ count int }

func (downs *saltStepDowns) StepDown() { downs.count++ }

// A Leader that published groups split by salt and lost its lease reads 0 groups split by salt and 0 held: rolling
// back waits for every Leader to read 0, and a former Leader still reading its term's last publication would hold that
// up, or - read with max - say salt is on after the new Leader turned it off. Leading again, its first publication
// only sets them: what was split between its terms, another Leader published.
func TestALeaderThatLosesItsLeaseReadsNoSaltGroupsAndStartsItsNextTermAfresh(t *testing.T) {
	recorder := metric.NewRecorder(metric.BuildInfo{})
	runtime := &productionPhaseTwoControl{dependencies: productionPhaseTwoControlDependencies{Recorder: recorder,
		Repository: &fakeProductionCatalogRepository{activationErr: controlplane.ErrActivationUnavailable}}}
	salted := func(group string) controlplane.RealtimeSaltMode {
		return controlplane.RealtimeSaltMode{QueryGroup: execution.QueryGroupIdentity(group), Partitions: 8, Pieces: 4}
	}
	held := controlplane.RealtimeSaltMode{QueryGroup: "c", Pieces: 4, Reason: controlplane.SaltHeldVersionShort}
	read := func(name string, labels map[string]string) float64 { return counterValue(t, recorder, name, labels) }
	runtime.observeRealtimeSaltModes([]controlplane.RealtimeSaltMode{salted("a"), salted("b"), held})
	downs := &saltStepDowns{}
	controlLeaderSteppedDown(downs, recorder)()
	if groups, kept := read("alarmd_realtime_salt_groups", nil),
		read("alarmd_realtime_salt_held_groups", map[string]string{"reason": controlplane.SaltHeldVersionShort}); groups != 0 ||
		kept != 0 || downs.count != 1 {
		t.Fatalf("the lease lost: %v groups split by salt, %v held, %d step-downs; want 0, 0 and the reconciler's one",
			groups, kept, downs.count)
	}
	// A follower tick, then a new term whose first publication splits c by salt and no longer a.
	_, _ = runtime.LoadActive(context.Background())
	runtime.observeRealtimeSaltModes([]controlplane.RealtimeSaltMode{salted("b"), salted("c"),
		{QueryGroup: "a", Pieces: 4, Reason: controlplane.SaltHeldWindowOpen}})
	if groups, entered, left := read("alarmd_realtime_salt_groups", nil), read("alarmd_realtime_salt_entered_total", nil),
		read("alarmd_realtime_salt_left_total", map[string]string{"reason": controlplane.SaltHeldWindowOpen}); groups != 2 ||
		entered != 0 || left != 0 {
		t.Fatalf("the next term's first publication: %v groups, %v entered, %v left; want 2 and none counted",
			groups, entered, left)
	}
}
