// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package pipelinev2 实现 Linkd 2.0 端到端 Raw Alert → Alert 处理流水线与 Handle 桥接适配器。
//
// 处理引擎 Engine 串联以下五个阶段：
//  1. Enrich v2：按来源加载 AlertEnrichPolicy，顺序执行 cmdb → normal，直接覆写 Event 可检索本体并记录 RawOverrides 与 EnrichTrace；
//  2. 同指纹去重与 Suppression v2：复用活跃告警或按 updated_at DESC, id ASC 独占防抖，恢复/关闭同步清理防抖窗与执行终态级联；
//  3. Shield v2 与到期重开：基于 Alert 视图与 IngestedAt 判定时间屏蔽，支持 RecheckShields 解除屏蔽后自动续走收敛与处置；
//  4. Convergence v2：支持 custom_dependency、cmdb_dependency 与 aggregate 三类真实主子收敛方案；
//  5. Event 单次合并 CAS 写回与 Handle 触发发射：通过 store.V2Store.UpdateEventEnrichAndProcess 原子提交 Event 终态，
//     并将放行告警以与 handle.StreamConsumer 完全一致的格式写入 Redis Stream（linkd:handle:triggers）。
//
// 同时提供 CloseAlertClient、PolicyEvaluator、AlertViewReader 与 AlertDisposalUpdater 桥接适配器，
// 使 Handle 编排器与端到端测试无需额外胶水即可直连。
package pipelinev2
