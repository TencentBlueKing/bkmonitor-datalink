// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

import (
	"context"
	"sync"
	"testing"
	"time"

	cache "github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/require"
)

// 并发的子查询同时记录，一次也不丢；同一次读取被多处引用时只计一次。
func TestTruncatedDimensionsAddUpAcrossConcurrentReads(t *testing.T) {
	InitMetadata()
	ctx := InitHashID(context.Background())
	// 几路同时开始、各写很多次：漏掉先读后写的保护，几乎每次运行都会丢。
	var wait sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			for range 500 {
				AddTruncatedDimensions(ctx, map[string]int64{"host": 2, "service": 3})
			}
		}()
	}
	close(start)
	wait.Wait()
	AddTruncatedReads(ctx, GetTruncatedReads(ctx))
	require.Equal(t, []TruncatedDimension{{Dimension: "host", OmittedDocCount: 8000}, {Dimension: "service", OmittedDocCount: 12000}}, GetTruncatedDimensions(ctx))
	require.Nil(t, GetTruncatedDimensions(InitHashID(context.Background())))
}

// 先返回的一路记下截断后，其余几路过了缓存的缺省时长才返回：截断还在。
func TestTruncatedDimensionsOutliveTheDefaultExpiration(t *testing.T) {
	InitMetadata()
	md.c = cache.New(time.Millisecond, 0)
	ctx := InitHashID(context.Background())
	AddTruncatedDimensions(ctx, map[string]int64{"host": 2})
	md.set(ctx, "beside", 1)
	require.Eventually(t, func() bool {
		_, found := md.get(ctx, "beside")
		return !found
	}, time.Second, time.Millisecond)
	require.Equal(t, []TruncatedDimension{{Dimension: "host", OmittedDocCount: 2}}, GetTruncatedDimensions(ctx))
}
