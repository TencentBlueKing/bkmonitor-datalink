// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package fleet

import "testing"

// A raw read meeting two series of one identity - a REAL_TIME item grouped by a dimension that does not name its
// series - is the strategy's shape, filed as a Plan that cannot be evaluated as configured and owned by the strategy,
// not alarmd's defect (016 B12 section 8). The generic duplicate keeps no verdict of its own: a duplicate the worker
// cannot name a shape for is still alarmd's to explain.
func TestARawReadWhoseIdentityIsNotUniqueIsTheStrategysShape(t *testing.T) {
	verdict, known := codeChecks["UNAGGREGATED_IDENTITY_NOT_UNIQUE"]
	if !known || verdict.normal || verdict.check != CheckPlanUnevaluable {
		t.Fatalf("UNAGGREGATED_IDENTITY_NOT_UNIQUE lands %+v (known %v), want PLAN_UNEVALUABLE", verdict, known)
	}
	if answer := checkAnswers[CheckPlanUnevaluable]; answer.Owner != OwnerStrategy {
		t.Fatalf("PLAN_UNEVALUABLE is owned by %q, want the strategy's owner", answer.Owner)
	}
	if verdict, known := codeChecks["STREAMED_NAMED_INPUT_DUPLICATE"]; known {
		t.Fatalf("STREAMED_NAMED_INPUT_DUPLICATE lands %+v, want no verdict of its own", verdict)
	}
}
