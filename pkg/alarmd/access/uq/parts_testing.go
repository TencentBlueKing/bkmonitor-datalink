// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package uq

// AwaitPartsBesideForTest returns once nothing is under way for the queries read
// in parts beside their rounds: their values listed, how they are cut written,
// one of them read whole. Rounds are a minute apart in production and not at all
// in a test, whose next one would else find it done or not as it happened.
func AwaitPartsBesideForTest() { partsBeside.Wait() }
