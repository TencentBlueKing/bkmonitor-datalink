// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

// Package policyv2 实现 Linkd 2.0 统一告警策略引擎、不可变发布存储与控制面 v2 HTTP API。
//
// 本包覆盖五类声明式 As-Code 策略（AlertEnrichPolicy、AlertSuppressionPolicy、
// AlertShieldPolicy、AlertConvergencePolicy、AlertHandlePolicy）的严格解析、静态校验与编译、
// 三值安全逻辑求值、纯大括号模板渲染、时间窗与共享日历求值、字段路径视图、
// Memory/Elasticsearch 双实现不可变 Release 存储、三模式 Dry-Run 预览以及控制面 v2 HTTP 路由。
// 本包不直接访问外部通知、工单或自愈执行端口，外部依赖均通过窄接口注入。
package policyv2
