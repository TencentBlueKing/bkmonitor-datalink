// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package observability

// StageInputSliceValuesListed is a listing of a Query Group's dimension
// values asked of the provider at its cold start - its read whole timed out
// by the provider, no value of it ever delivered - to cut its starting
// slices by (InputSliceValuesFacts; 015 C2 section 4.9, (d)). Said once a
// cold start, whatever the listing came to.
const StageInputSliceValuesListed = "input_slice_values_listed"
