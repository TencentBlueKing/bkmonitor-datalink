// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package state

import "github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"

// EncodeRuntimeRecordForTest is the record the execution store writes for
// mutation at blob revision revision, framed as it writes every record
// (encodeRuntimePackedCounted): what LoadRuntime reads back. A fixture of
// another package that stores a runtime record by hand writes these bytes,
// not an envelope of its own the store no longer reads.
func EncodeRuntimeRecordForTest(mutation execution.StateMutation, revision uint64) ([]byte, error) {
	encoded, _, err := encodeRuntimePackedCounted(mutation, revision)
	return encoded, err
}
