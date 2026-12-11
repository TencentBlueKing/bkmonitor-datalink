// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package ingest 实现 Linkd 2.0 统一标准告警 REST/HTTP 接收端。
//
// 本包聚焦标准告警协议校验、来源鉴权、载荷预算保护、确定性分区键计算与 Kafka 投递，
// 不承载告警源插件运行时、主动拉取调度或第三方原始数据清洗。输出到 Kafka 的 JSON
// 载荷严格兼容 internal/cleaner.StandardCleaner 的标准事件输入契约，保证
// REST 接入 → Kafka → Cleaner → Lifecycle 链路畅通。
package ingest
