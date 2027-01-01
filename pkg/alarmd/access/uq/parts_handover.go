// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

import (
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// PartsHandover is how one query of a Query Group is read in parts, as the
// process that lets the Query Group go hands it to the next, WholeAt when it
// was last not answered whole.
type PartsHandover struct {
	Revision  execution.QueryRevision `json:"revision"`
	Dimension string                  `json:"dimension"`
	Parts     []PartHandover          `json:"parts"`
	WholeAt   int64                   `json:"whole_at"`
}

type PartHandover struct {
	Ends []string   `json:"ends,omitempty"`
	But  [][]string `json:"but,omitempty"`
}

// HandOverParts is how the queries of queryGroup are read in parts here, but
// for those on trial.
func (client *Client) HandOverParts(queryGroup execution.QueryGroupIdentity) []PartsHandover {
	if client == nil || client.parts == nil {
		return nil
	}
	client.parts.mu.Lock()
	defer client.parts.mu.Unlock()
	var handed []PartsHandover
	for revision, cut := range client.parts.cuts {
		if _, reads := cut.last[queryGroup]; !reads || cut.trial != nil {
			continue
		}
		of := PartsHandover{Revision: revision, Dimension: cut.parts[0].dimension, WholeAt: cut.wholeAt.Unix()}
		for _, part := range cut.parts {
			of.Parts = append(of.Parts, PartHandover{Ends: part.ends, But: part.but})
		}
		handed = append(handed, of)
	}
	return handed
}

// TakeOverParts has the queries of queryGroup read by the parts its last owner
// handed over, but for those this process knows itself.
func (client *Client) TakeOverParts(queryGroup execution.QueryGroupIdentity, handed []PartsHandover) {
	if client == nil || client.parts == nil {
		return
	}
	client.parts.mu.Lock()
	defer client.parts.mu.Unlock()
	for _, of := range handed {
		cut := client.parts.cuts[of.Revision]
		if cut == nil {
			cut = &partsCut{wholeAt: time.Unix(of.WholeAt, 0), stands: true, used: client.now(),
				last: map[execution.QueryGroupIdentity]PartsReading{}}
			for _, part := range of.Parts {
				cut.parts = append(cut.parts, queryPart{dimension: of.Dimension, ends: part.Ends, but: part.But})
			}
			client.parts.cuts[of.Revision] = cut
		}
		if _, known := cut.last[queryGroup]; !known {
			cut.last[queryGroup] = PartsReading{}
		}
	}
}
