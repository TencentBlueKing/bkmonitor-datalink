// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package scheduler

import (
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/example"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/internal/metadata/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/processor"
)

type Task struct {
	Handler processor.HandlerFunc
}

var (
	exampleTask   = "async:test_example"
	CollectESTask = "async:collect_es_task"

	asyncTaskDefine = map[string]Task{
		task.PushUpdatedMetricRoutesTask: {Handler: task.PushUpdatedMetricRoutes},
		exampleTask: {
			Handler: example.HandleExampleTask,
		},
		CollectESTask: {
			Handler: task.CollectESTask,
		},
	}
)

func GetAsyncTaskMapping() map[string]Task {
	return asyncTaskDefine
}
