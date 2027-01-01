// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import (
	"fmt"
	"time"
)

// HistoryStoreFacts is where alarmd's own store of a query's settled points
// is, on the row of an object whose history the storage refuses to read back
// (017): it answers the comparisons once it holds every point they read.
type HistoryStoreFacts struct {
	// Since is when the first of the object's points was kept, and ServesFrom
	// when the oldest its comparisons read will have been; both absent
	// before one is.
	Since      *time.Time `json:"since,omitempty"`
	ServesFrom *time.Time `json:"serves_from,omitempty"`
	// LastSettled is the end of the latest window whose points are held,
	// absent when none is, and LastOutcome what became of the latest window
	// due (alarmd_history_store_settled_total).
	LastSettled *time.Time `json:"last_settled,omitempty"`
	LastOutcome string     `json:"last_outcome,omitempty"`
}

// historyNotKept says why a window was not kept, by its outcome; one it has
// no words for was kept.
var historyNotKept = map[string]string{
	"refused":            "存储连十分钟前的数据也拒绝读取",
	"failed":             "留存用的查询失败",
	"partial":            "留存用的查询只读到一部分数据",
	"unreadable":         "留存用的查询返回的数据不在所要的时刻，或不是数值",
	"late":               "这个指标的数据在窗口结束十分钟以后还在到",
	"arrival_unmeasured": "还没有量到这个指标的数据多久到齐",
	"missed":             "一直没有空闲的查询名额",
	"over_budget":        "alarmd 的 Redis 没有余量，一个点也没留过，每小时再看一次",
	historyStopped:       "alarmd 的 Redis 没有余量了，停了留存，每小时再看一次",
	"not_stored":         "写 alarmd 的 Redis 失败",
}

// historyStopped is the outcome of a query whose points were kept until the
// Redis had no room for more.
const historyStopped = "over_budget_stopped"

// AttachHistoryStore puts facts, by query group, on the rows whose query the
// storage refused for its samples.
func AttachHistoryStore(rows []Anomaly, facts map[string]HistoryStoreFacts) {
	for index := range rows {
		if of, held := facts[rows[index].QueryGroup]; held && refusalNamesStrategyQuery(rows[index].Failure) {
			rows[index].HistoryStore = &of
		}
	}
}

// historyStoreWords is what the refused query's sentence adds when it was the
// history that was refused, and alarmd keeps the points itself.
func historyStoreWords(facts *HistoryStoreFacts, at time.Time) string {
	if facts == nil {
		return ""
	}
	if why, not := historyNotKept[facts.LastOutcome]; not {
		if facts.LastOutcome == historyStopped && facts.LastSettled != nil {
			why = fmt.Sprintf("alarmd 的 Redis 没有余量了，%s 以后的点没有留，每小时再看一次", facts.LastSettled.UTC().Format("2006-01-02 15:04Z"))
		}
		return "。被拒的是同比、环比要读的历史数据，alarmd 会自己留存历史点代替，但现在没有留成：" + why
	}
	if facts.Since == nil || facts.ServesFrom == nil {
		return "。被拒的是同比、环比要读的历史数据，alarmd 会自己留存历史点代替，还没有留下第一个：先要量出这个指标的数据多久到齐，一般在一小时内"
	}
	if facts.ServesFrom.After(at) {
		return fmt.Sprintf("。被拒的是同比、环比要读的历史数据，不改策略也行：alarmd 从 %s 起自己留存历史点，%s后攒够，自动恢复检测",
			facts.Since.UTC().Format("2006-01-02 15:04Z"), aboutWords(int64(facts.ServesFrom.Sub(at)/time.Second)))
	}
	return "。被拒的是同比、环比要读的历史数据，alarmd 用自己留存的历史点代替，这一期要的点没有留全，不检测"
}
