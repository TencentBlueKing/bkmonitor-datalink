// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package execution

import (
	"context"
	"errors"
	"net/http"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// TransientAttempt is whether a failed attempt failed for a reason a later
// read of the same range may not meet: the provider ran out of time, was
// failing or shedding load, or gave no answer. A refusal of the query as it
// is written, a limit it went past, and a whole answer that says it failed
// are none - asking again gets the same, unless it is asked in parts then.
func TransientAttempt(attempt RouteAttemptFact) bool {
	if attempt.Result != RouteAttemptFailed {
		return false
	}
	switch status := attempt.HTTPStatus; {
	case status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError:
		return true
	case status == http.StatusBadRequest:
		// The provider answers a storage of its own that ran out of time
		// as a bad request.
		return attempt.AskedOtherwise || attempt.Rejection != nil && attempt.Rejection.Class == RejectionClassStorageReadTimeout
	case status != 0 || attempt.Request != nil && attempt.Request.AnswerStatus != 0:
		return false
	}
	return attempt.ReasonCode == ReasonCode(contract.ReasonQueryTimeout) || attempt.ReasonCode == ReasonCode(contract.ReasonQueryUnavailable)
}

// TransientFailure is the same of an attempt at a Slot that ended in an
// error rather than a completion: a deadline that passed, or a query whose
// answer began and broke off.
func TransientFailure(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var diagnostic interface{ QueryFailure() (string, string) }
	if !errors.As(err, &diagnostic) {
		return false
	}
	switch _, code := diagnostic.QueryFailure(); code {
	case contract.ReasonQueryTimeout, contract.ReasonQueryUnavailable, contract.ReasonQueryDeliveryTimeout:
		return true
	}
	return false
}

// OutputAway is whether an attempt that ended in an error ended with events
// not written, the output away: SlotExecutionResult.OutputAway of one that
// returned no result.
func OutputAway(err error) bool {
	var said interface{ OutputAway() bool }
	return errors.As(err, &said) && said.OutputAway()
}
