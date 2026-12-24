// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package daemon

import (
	"context"
	"fmt"
	"time"

	linq "github.com/ahmetb/go-linq/v3"
	"golang.org/x/exp/maps"
	"golang.org/x/exp/slices"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/common"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/service"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/task"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bk-monitor-worker/utils/jsonx"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

type DefaultNumeratorOptions struct {
	checkInterval time.Duration
}

type DefaultNumerator struct {
	ctx context.Context

	config DefaultNumeratorOptions
	*Binding
}

func (d *DefaultNumerator) start() {
	ticker := time.NewTicker(d.config.checkInterval)
	logger.Infof("\nDaemonTask [DefaultNumerator] numerator started\n - \t interval: %s", d.config.checkInterval)

	for {
		select {
		case <-ticker.C:
			d.reconcile()

		case <-d.ctx.Done():
			logger.Info("Daemon task-scheduler numerator stopped.")
			ticker.Stop()
			return
		}
	}
}

func (d *DefaultNumerator) reconcile() {
	if d.scope != "" {
		// With takeover disabled there is no reason to scan Redis for eligible workers.
		count, err := d.redisClient.Exists(d.ctx, d.scope+common.DaemonTaskKey(), d.taskBindingKey()).Result()
		if err != nil {
			logger.Errorf("FTA daemon registration lookup failed: %v", err)
			return
		}
		if count == 0 {
			return
		}
	}
	workers, err := d.listWorker()
	if err != nil {
		logger.Errorf("Numerator loop failed. error: %s", err)
		return
	}
	if d.scope != "" && len(workers) == 0 {
		return
	}
	taskUniIdMapping, err := d.listTask()
	if err != nil {
		logger.Errorf("Numerator loop failed. %s", err)
		return
	}
	workerTaskMapping, taskWorkerMapping, err := d.listBindingMapping(workers, taskUniIdMapping)
	if err != nil {
		logger.Errorf("Numerator loop failed. %s", err)
		return
	}
	invalidTaskUniIdBindings := d.checkWorkerCorrect(workers, workerTaskMapping, taskUniIdMapping)
	exceptAddTasks, invalidWorkerIdBindings := d.checkTaskCorrect(taskUniIdMapping, taskWorkerMapping, workers)

	linq.From(invalidTaskUniIdBindings).ForEach(func(i any) {
		if err = d.deleteBinding(i.(string)); err != nil {
			logger.Errorf("Numerator delete binding failed, error: %s", err)
		}
	})
	linq.From(exceptAddTasks).ForEach(func(i any) { d.addTask(i.(task.SerializerTask)) })
	linq.From(invalidWorkerIdBindings).ForEach(func(i any) {
		if err = d.deleteWorkerBinding(i.(string), taskUniIdMapping); err != nil {
			logger.Errorf("Numerator delete worker binding failed, error: %s", err)
		}
	})
}

func (d *DefaultNumerator) checkWorkerCorrect(
	workers []service.WorkerInfo,
	workerTaskMapping map[string][]string,
	taskUniIdMapping map[string]task.SerializerTask,
) []string {
	var res []string
	taskUniIds := maps.Keys(taskUniIdMapping)

	for _, worker := range workers {
		workerTaskUniIds, workerHasTask := workerTaskMapping[worker.Id]
		if !workerHasTask {
			logger.Infof("worker: %s idle", worker.Id)
		} else {
			invalidTaskUniIds := d.checkTasksValid(workerTaskUniIds, taskUniIds)
			if len(invalidTaskUniIds) != 0 {
				// 发现了关系中绑定了不存在的task 需要从binding中去除
				logger.Warnf("%d invalid tasks(%+v) have binding relation.", len(invalidTaskUniIds), invalidTaskUniIds)
				res = append(res, invalidTaskUniIds...)
			}
		}
	}
	return res
}

func (d *DefaultNumerator) checkTasksValid(workerTasks []string, taskUniIds []string) []string {
	var res []string
	for _, item := range workerTasks {
		if !slices.Contains(taskUniIds, item) {
			res = append(res, item)
		}
	}
	return res
}

func (d *DefaultNumerator) checkTaskCorrect(
	taskUniMapping map[string]task.SerializerTask,
	taskWorkerMapping map[string]string,
	workers []service.WorkerInfo,
) ([]task.SerializerTask, []string) {
	var invalidWorkerIds []string
	var expectAddTasks []task.SerializerTask
	var workerIds []string
	linq.From(workers).Select(func(i any) any { return i.(service.WorkerInfo).Id }).ToSlice(&workerIds)

	for taskUniId, taskInstance := range taskUniMapping {
		bindingWorkerStr, taskHasWorker := taskWorkerMapping[taskUniId]

		if !taskHasWorker {
			logger.Warnf(
				"Task that was not had binding worker was found: taskKin: %s(taskUniId: %s)",
				taskInstance.Kind, taskUniId,
			)
			expectAddTasks = append(expectAddTasks, taskInstance)
		} else {
			workerBinding, err := d.toWorkerBinding(bindingWorkerStr)
			if err != nil {
				logger.Errorf("failed to parse value to WorkerBinding: %s, error: %s", bindingWorkerStr, err)
				continue
			}
			if !slices.Contains(workerIds, workerBinding.WorkerId) {
				logger.Warnf("Binding(%s <----> %s(INVALID!)) found invalid worker", taskUniId, workerBinding.WorkerId)
				invalidWorkerIds = append(invalidWorkerIds, workerBinding.WorkerId)
			}
		}
	}

	slices.Sort(invalidWorkerIds)
	return expectAddTasks, slices.Compact(invalidWorkerIds)
}

func (d *DefaultNumerator) listWorker() ([]service.WorkerInfo, error) {
	var res []service.WorkerInfo
	workerPrefix := d.scope + common.WorkerKeyPrefix() + "*"
	workers, err := d.redisClient.Keys(d.ctx, workerPrefix).Result()
	if err != nil {
		return res, fmt.Errorf("failed to obtain all worker keys whose prefix is: %s. error: %s", workerPrefix, err)
	}

	for _, key := range workers {
		bytesData, _ := d.redisClient.Get(d.ctx, key).Bytes()
		var workerInfo service.WorkerInfo
		if err = jsonx.Unmarshal(bytesData, &workerInfo); err != nil {
			return res, fmt.Errorf(
				"failed to unmarshal value to WorkerInfo with key: %s(value: %s). error: %s",
				key, bytesData, err,
			)
		}

		res = append(res, workerInfo)
	}

	return res, nil
}

func (d *DefaultNumerator) listTask() (map[string]task.SerializerTask, error) {
	res := make(map[string]task.SerializerTask)
	tasks, err := d.redisClient.SMembers(d.ctx, d.scope+common.DaemonTaskKey()).Result()
	if err != nil {
		return res, fmt.Errorf("failed to get list of tasks with key: %s, error: %s", d.scope+common.DaemonTaskKey(), err)
	}

	for _, item := range tasks {
		var instance task.SerializerTask
		if err = jsonx.Unmarshal([]byte(item), &instance); err != nil {
			return res, fmt.Errorf("failed to unmarshal value(%s) to Task on %s. error: %s", item, d.scope+common.DaemonTaskKey(), err)
		}
		res[ComputeTaskUniId(instance)] = instance
	}

	return res, nil
}

func (d *DefaultNumerator) listBindingMapping(workers []service.WorkerInfo, taskUniIdMapping map[string]task.SerializerTask) (map[string][]string, map[string]string, error) {
	workerTaskMapping := make(map[string][]string, len(workers))
	taskWorkerMapping := make(map[string]string, len(taskUniIdMapping))

	var workerIds []string
	for _, w := range workers {
		workerIds = append(workerIds, w.Id)
	}

	for _, workerId := range workerIds {
		workerTaskBindings, err := d.redisClient.HKeys(d.ctx, d.workerBindingKey(workerId)).Result()
		if err != nil {
			return workerTaskMapping, taskWorkerMapping, fmt.Errorf(
				"failed to obtain current binding tasks with workerIdKey: %s, error: %s",
				d.workerBindingKey(workerId), err,
			)
		}

		workerTaskMapping[workerId] = workerTaskBindings
	}

	for taskUniId := range taskUniIdMapping {

		exist, err := d.redisClient.HExists(d.ctx, d.taskBindingKey(), taskUniId).Result()
		if err != nil {
			return workerTaskMapping, taskWorkerMapping, fmt.Errorf(
				"failed to obtain current binding worker with taskUniId: %s, error: %s", taskUniId, err,
			)
		}
		if exist {
			workerId, err := d.redisClient.HGet(d.ctx, d.taskBindingKey(), taskUniId).Result()
			if err != nil {
				return workerTaskMapping, taskWorkerMapping, fmt.Errorf(
					"failed to obtain current workerId "+
						"with taskUnidId on field: %s of key: %s. error: %s",
					taskUniId, d.taskBindingKey(), err)
			}
			if workerId != "" {
				taskWorkerMapping[taskUniId] = workerId
			}
		}
	}

	return workerTaskMapping, taskWorkerMapping, nil
}

func NewDefaultNumerator(ctx context.Context) Numerator {
	return newNumerator(ctx, GetBinding())
}

func newNumerator(ctx context.Context, binding *Binding) *DefaultNumerator {
	opts := DefaultNumeratorOptions{
		checkInterval: config.SchedulerDaemonTaskNumeratorInterval,
	}
	return &DefaultNumerator{ctx: ctx, config: opts, Binding: binding}
}
