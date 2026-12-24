// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package window

import (
	"maps"
	"math/bits"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/apm/pre_calculate/core"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
)

const packedSpanFieldCount = 64

var spanFieldIndex = func() map[string]int {
	index := make(map[string]int, len(core.StandardFields))
	for i, field := range core.StandardFields[:min(len(core.StandardFields), packedSpanFieldCount)] {
		index[field.FullKey] = i
	}
	return index
}()

// spanCollections stores the present standard fields in catalog order. The
// bitmap distinguishes a missing field from a present empty string.
type spanCollections struct {
	present uint64
	values  []string
	extra   map[string]string
}

type spanCollectionBuilder struct {
	present uint64
	values  [packedSpanFieldCount]string
	count   int
	extra   map[string]string
}

// append is called in catalog order so rank in present is the value index.
func (b *spanCollectionBuilder) append(index int, key, value string) {
	if index >= packedSpanFieldCount {
		if b.extra == nil {
			b.extra = make(map[string]string)
		}
		b.extra[key] = value
		return
	}
	b.values[b.count] = value
	b.count++
	b.present |= uint64(1) << index
}

func (b *spanCollectionBuilder) build() spanCollections {
	values := make([]string, b.count)
	copy(values, b.values[:b.count])
	return spanCollections{present: b.present, values: values, extra: b.extra}
}

func (c spanCollections) packedValue(index int) (string, bool) {
	bit := uint64(1) << index
	if c.present&bit == 0 {
		return "", false
	}
	return c.values[bits.OnesCount64(c.present&(bit-1))], true
}

func (c spanCollections) fieldValue(field core.CommonField) (string, bool) {
	if index, ok := spanFieldIndex[field.FullKey]; ok && core.StandardFields[index] == field {
		return c.packedValue(index)
	}
	key := field.DisplayKey()
	if index, ok := spanFieldIndex[key]; ok {
		return c.packedValue(index)
	}
	value, found := c.extra[key]
	return value, found
}

func (c spanCollections) entries(yield func(string, string) bool) {
	unvisited := c.present
	for _, value := range c.values {
		index := bits.TrailingZeros64(unvisited)
		if !yield(core.StandardFields[index].FullKey, value) {
			return
		}
		unvisited &= unvisited - 1
	}
	for key, value := range c.extra {
		if !yield(key, value) {
			return
		}
	}
}

func (c spanCollections) asMap() map[string]string {
	if c.values == nil && c.extra == nil {
		return nil
	}
	fields := make(map[string]string, len(c.values)+len(c.extra))
	for key, value := range c.entries {
		fields[key] = value
	}
	return fields
}

func (c spanCollections) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal(c.asMap())
}

func (c *spanCollections) UnmarshalJSON(data []byte) error {
	fields := c.asMap()
	if err := jsonx.Unmarshal(data, &fields); err != nil {
		return err
	}
	*c = packSpanCollections(fields)
	return nil
}

// packSpanCollections consumes an owned map from a cached span. Keys outside
// the packed catalog remain available and retain their original JSON shape.
func packSpanCollections(fields map[string]string) spanCollections {
	if fields == nil {
		return spanCollections{}
	}
	var builder spanCollectionBuilder
	for index, field := range core.StandardFields[:min(len(core.StandardFields), packedSpanFieldCount)] {
		if value, ok := fields[field.FullKey]; ok {
			builder.append(index, field.FullKey, value)
			delete(fields, field.FullKey)
		}
	}
	if len(fields) != 0 {
		builder.extra = make(map[string]string, len(fields))
		maps.Copy(builder.extra, fields)
	}
	return builder.build()
}

type cachedSpanFields StandardSpan

type cachedStandardSpan struct {
	cachedSpanFields
	Collections map[string]string
}

// Project the fields for the whole cache batch so jsonx can encode and decode
// the original object shape without re-entering it for each span.
func marshalSpanCache(nodes []Node) ([]byte, error) {
	var cached []cachedStandardSpan
	if len(nodes) > 0 {
		cached = make([]cachedStandardSpan, len(nodes))
		for i := range nodes {
			span := &nodes[i].StandardSpan
			cached[i] = cachedStandardSpan{
				cachedSpanFields: cachedSpanFields(*span),
				Collections:      span.Collections.asMap(),
			}
		}
	}
	return jsonx.Marshal(cached)
}

func unmarshalSpanCache(data []byte) ([]*StandardSpan, error) {
	var cached []*cachedStandardSpan
	err := jsonx.Unmarshal(data, &cached)
	if cached == nil {
		return nil, err
	}
	spans := make([]*StandardSpan, 0, len(cached))
	for _, cachedSpan := range cached {
		if cachedSpan == nil {
			continue
		}
		span := (*StandardSpan)(&cachedSpan.cachedSpanFields)
		span.Collections = packSpanCollections(cachedSpan.Collections)
		cachedSpan.Collections = nil
		spans = append(spans, span)
	}
	return spans, err
}
