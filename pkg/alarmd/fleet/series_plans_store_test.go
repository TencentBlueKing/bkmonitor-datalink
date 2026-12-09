// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A summarized publish writes the replica's series plan readings to a key of its own beside the snapshot, with the
// same life, and leaves them out of the snapshot (016 B9 section 11, 3b): the Leader reads every replica's each round
// without loading a snapshot, and a replica that wrote none, or whose key expired, is absent - no reading, not zero.
func TestASummarizedPublishWritesTheSeriesPlanReadingsBesideTheSnapshot(t *testing.T) {
	_, client := realRedis(t)
	store := mustStore(t, client, time.Minute, 0)
	snapshot := summarizedSnapshot("pod-a", 2)
	snapshot.SeriesPlans = map[string]SeriesPlanReading{"qg-big": {Observed: 200_000, Bound: 130_000}, "qg-small": {Observed: 12, Bound: 0}}
	if _, err := store.PublishSummarized(context.Background(), snapshot, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	readings, err := store.LoadSeriesPlans(context.Background(), []string{"pod-a", "pod-gone"})
	if err != nil || len(readings) != 1 || len(readings["pod-a"]) != 2 ||
		readings["pod-a"]["qg-big"] != (SeriesPlanReading{Observed: 200_000, Bound: 130_000}) ||
		readings["pod-a"]["qg-small"] != (SeriesPlanReading{Observed: 12}) {
		t.Fatalf("series plan readings %v error %v, want pod-a's two alone", readings, err)
	}
	if ttl := client.TTL(context.Background(), store.seriesPlansKey("pod-a")).Val(); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("series plan readings ttl %v, want the store's", ttl)
	}
	if raw := storedSnapshotJSON(t, client, store, "pod-a"); strings.Contains(raw, "qg-big") {
		t.Fatalf("the snapshot carries the series plan readings: %s", raw)
	}
}
