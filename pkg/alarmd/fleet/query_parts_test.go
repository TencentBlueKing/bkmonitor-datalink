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
	"strings"
	"testing"
	"time"

	routedetail "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// The row of a query for the highest series refused for its samples says it is
// read in parts from the next round on, or which part is refused with nothing
// smaller to cut. One whose own points were read in parts says nothing of
// them: what was refused is its history.
func TestARefusedHighestsSentenceSaysHowItIsReadInParts(t *testing.T) {
	at := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	refused := func(of string) Anomaly {
		return Anomaly{QueryGroup: of, Failure: &FailureRef{Code: "400", Rejection: &RejectionRef{Class: routedetail.RejectionClassVMSampleLimit}}}
	}
	rows := []Anomaly{refused("refused whole"), refused("a part cut again"), refused("at most"), refused("its history"), refused("not in parts")}
	AttachQueryParts(rows, map[string]QueryPartsFacts{
		"refused whole":    {Of: 11},
		"a part cut again": {Of: 21, ReadAt: &at, NotRead: "channel ^.*[3]$"},
		"at most":          {Of: 40, ReadAt: &at, NotRead: "channel ^.*[3][3]$", AtMost: true},
		"its history":      {Of: 11, ReadAt: &at, TookSeconds: 14},
	})
	for index, want := range []string{
		"从下一轮起把它拆成 11 份读，读到就自动恢复检测", "拆成 21 份读，上一轮有一份（channel ^.*[3]$）没读到，下一轮接着读",
		"拆成 40 份读，其中一份（channel ^.*[3][3]$）仍然超过上限，不能再拆，没有在检测", "单次查询样本上限是否设得过低", "单次查询样本上限是否设得过低",
	} {
		sentence, facts, given := factSentence(CheckPlanUnevaluable, rows[index], at)
		if !given || !strings.HasSuffix(sentence, want) || facts.QueryParts != rows[index].QueryParts {
			t.Errorf("%s: %q, %+v; want it to end %q", rows[index].QueryGroup, sentence, facts, want)
		}
	}
	waited := []Anomaly{{QueryGroup: "waited out twice"}, {QueryGroup: "a part not read"}, {QueryGroup: "read since"}, {QueryGroup: "not in parts"}}
	AttachQueryParts(waited, map[string]QueryPartsFacts{
		"waited out twice": {Of: 11},
		"a part not read":  {Of: 21, ReadAt: &at, NotRead: "channel ^.*[3]$"},
		"read since":       {Of: 11, ReadAt: &at},
	})
	for index, want := range []string{"先不用改策略：alarmd 从下一轮起把它拆成 11 份读，读到就自动恢复检测",
		"拆成 21 份读，上一轮有一份（channel ^.*[3]$）没读到，下一轮接着读", "", ""} {
		sentence, facts, given := factSentence(CheckBackendNotAnswering, waited[index], at)
		if given != (want != "") || !strings.HasSuffix(sentence, want) || given && facts.QueryParts != waited[index].QueryParts {
			t.Errorf("%s: %q, %+v; want it to end %q", waited[index].QueryGroup, sentence, facts, want)
		}
	}
	if rows[4].QueryParts != nil {
		t.Error("the row of a query read whole carries parts")
	}
}
