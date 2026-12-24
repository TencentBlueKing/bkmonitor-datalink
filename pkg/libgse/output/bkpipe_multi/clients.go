// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package bkpipe_multi

import (
	"fmt"
	"sync"
	"time"

	"github.com/cenkalti/backoff"
	"github.com/elastic/beats/libbeat/beat"
	"github.com/elastic/beats/libbeat/common"
	"github.com/elastic/beats/libbeat/outputs"
	"github.com/elastic/beats/libbeat/publisher"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/libgse/output/gse"
)

const EventTaskIDMetaFieldName = "bk_task_id"

const GseOutputGroupName = "default"

type output struct {
	config            common.ConfigNamespace
	client            outputs.Client
	retryBackoff      *backoff.ExponentialBackOff
	lastRetryTime     time.Time
	nextRetryDuration time.Duration
	connecting        bool
}

// taskRegistry 任务注册表。key 为任务ID，value 为任务发送配置的计算哈希值
var taskRegistry = map[string]string{}

// outputRegistry 发送配置注册表。key 为任务发送配置的计算哈希值，value 为具体配置内容及生成的客户端对象
var outputRegistry = map[string]*output{}

var (
	mutex          sync.RWMutex
	clientsClosing bool
	clientsCloseCh = make(chan struct{})
)

// RegisterTaskOutput 按任务ID注册发送配置
func RegisterTaskOutput(taskID string, config common.ConfigNamespace) error {
	if config.Name() != "" && gse.IsReliableMode() {
		return fmt.Errorf("task %s: custom output %q is not supported when reliable_mode is enabled", taskID, config.Name())
	}

	mutex.Lock()
	defer mutex.Unlock()

	configHash, err := HashRawConfig(config)
	if err != nil {
		return err
	}
	taskRegistry[taskID] = configHash

	_, ok := outputRegistry[configHash]

	if ok {
		return nil
	}

	// 初始化指数后退对象
	bo := backoff.ExponentialBackOff{
		InitialInterval:     1 * time.Second,     // 初始间隔
		RandomizationFactor: 0.5,                 // 随机因子
		Multiplier:          2,                   // 乘数
		MaxInterval:         60 * time.Second,    // 最大间隔
		MaxElapsedTime:      0,                   // 最大重试时间，0代表一直重试
		Clock:               backoff.SystemClock, // 使用系统时钟
	}
	bo.Reset()

	outputRegistry[configHash] = &output{
		config:       config,
		retryBackoff: &bo,
	}

	return nil
}

// DeregisterTaskOutput 按任务ID反注册发送配置，当没有任务引用该配置时关闭对应的客户端连接
func DeregisterTaskOutput(taskID string) {
	mutex.Lock()
	configHash, ok := taskRegistry[taskID]
	if !ok {
		mutex.Unlock()
		return
	}
	delete(taskRegistry, taskID)

	for _, hash := range taskRegistry {
		if hash == configHash {
			mutex.Unlock()
			return
		}
	}

	var clientToClose outputs.Client
	if out, ok := outputRegistry[configHash]; ok {
		clientToClose = out.client
		delete(outputRegistry, configHash)
	}
	mutex.Unlock()

	if clientToClose != nil {
		_ = clientToClose.Close()
	}
}

// LoadOutputClient 根据任务发送配置的哈希值，获取发送客户端对象（锁外执行可取消连接）。
func LoadOutputClient(
	configHash string,
	im outputs.IndexManager,
	info beat.Info,
	stats outputs.Observer,
) (outputs.Client, error) {
	mutex.Lock()
	if clientsClosing {
		mutex.Unlock()
		return nil, fmt.Errorf("output clients closing")
	}

	out, ok := outputRegistry[configHash]
	if !ok {
		mutex.Unlock()
		return nil, fmt.Errorf("output config hash does not registered: %s", configHash)
	}
	if out.client != nil {
		client := out.client
		mutex.Unlock()
		return client, nil
	}
	if out.connecting {
		mutex.Unlock()
		return nil, nil
	}

	// 指数后退重试判断，避免短时间内多次重试导致不合理的资源占用
	elapsedTime := time.Since(out.lastRetryTime)
	if elapsedTime < out.nextRetryDuration {
		mutex.Unlock()
		return nil, nil
	}
	out.nextRetryDuration = out.retryBackoff.NextBackOff()
	out.lastRetryTime = time.Now()
	out.connecting = true
	outCfg := out.config
	retryBackoff := out.retryBackoff
	closeCh := clientsCloseCh
	mutex.Unlock()

	clearConnecting := func() {
		mutex.Lock()
		if cur, exists := outputRegistry[configHash]; exists {
			cur.connecting = false
		}
		mutex.Unlock()
	}

	// 锁外构造并连接客户端，避免 30s Connect 持有全局锁阻塞 CloseOutputClients
	group, err := outputs.Load(im, info, stats, outCfg.Name(), outCfg.Config())
	if err != nil {
		clearConnecting()
		return nil, err
	}
	outClient := group.Clients[0]
	if networkClient, ok := outClient.(outputs.NetworkClient); ok {
		connectDone := make(chan error, 1)
		go func() {
			connectDone <- networkClient.Connect()
		}()

		timer := time.NewTimer(30 * time.Second)
		select {
		case err = <-connectDone:
			timer.Stop()
			if err != nil {
				clearConnecting()
				_ = outClient.Close()
				return nil, fmt.Errorf("failed to connect to %s: %v", outCfg.Name(), err)
			}
		case <-closeCh:
			timer.Stop()
			clearConnecting()
			go func() {
				<-connectDone
				_ = outClient.Close()
			}()
			return nil, fmt.Errorf("connect to %s canceled on shutdown", outCfg.Name())
		case <-timer.C:
			clearConnecting()
			go func() {
				<-connectDone
				_ = outClient.Close()
			}()
			return nil, fmt.Errorf("connect to %s timed out after 30s", outCfg.Name())
		}
	}

	mutex.Lock()
	cur, stillExists := outputRegistry[configHash]
	if clientsClosing || !stillExists {
		if stillExists {
			cur.connecting = false
		}
		mutex.Unlock()
		_ = outClient.Close()
		return nil, fmt.Errorf("output config %s closed during connect", configHash)
	}
	cur.connecting = false
	cur.client = outClient
	retryBackoff.Reset()
	mutex.Unlock()

	return outClient, nil
}

// SetEventTaskID 为事件注入任务ID属性，用于后续路由到正确的发送端
func SetEventTaskID(event beat.Event, taskID string) beat.Event {
	if event.Meta == nil {
		event.Meta = common.MapStr{
			EventTaskIDMetaFieldName: taskID,
		}
	} else {
		event.Meta[EventTaskIDMetaFieldName] = taskID
	}
	return event
}

func hasCustomOutputRoute(events []publisher.Event) bool {
	mutex.RLock()
	defer mutex.RUnlock()
	for i := range events {
		if events[i].Content.Meta == nil {
			continue
		}
		taskID, ok := events[i].Content.Meta[EventTaskIDMetaFieldName].(string)
		if !ok {
			continue
		}
		if _, exists := taskRegistry[taskID]; exists {
			return true
		}
	}
	return false
}

// GroupEventsByOutput 根据事件中的任务ID，按发送端类型进行分组
func GroupEventsByOutput(events []beat.Event) map[string][]beat.Event {
	mutex.RLock()
	defer mutex.RUnlock()

	groups := make(map[string][]beat.Event)

	for i := range events {
		groupName := GseOutputGroupName

		event := events[i]
		taskID, ok := event.Meta[EventTaskIDMetaFieldName].(string)

		if !ok {
			// Meta字段中没找到任务ID字段，走默认上报
			groups[groupName] = append(groups[groupName], event)
			continue
		}

		configHash, ok := taskRegistry[taskID]
		if ok {
			// Meta字段中有任务字段，并且有对应的 Output 记录，则使用 Output 配置的哈希值作为 key
			groupName = configHash
			// 任务ID用完后即清除，避免上报上去
			delete(event.Meta, EventTaskIDMetaFieldName)
		}

		groups[groupName] = append(groups[groupName], event)
	}
	return groups
}

// CloseOutputClients 广播取消正在进行的自定义连接，并在锁外关闭全部已初始化客户端。
func CloseOutputClients() {
	mutex.Lock()
	if !clientsClosing {
		clientsClosing = true
		close(clientsCloseCh)
	}
	var toClose []outputs.Client
	for _, out := range outputRegistry {
		if out.client == nil {
			continue
		}
		toClose = append(toClose, out.client)
		out.client = nil
	}
	mutex.Unlock()

	var wg sync.WaitGroup
	for _, client := range toClose {
		wg.Add(1)
		go func(c outputs.Client) {
			defer wg.Done()
			_ = c.Close()
		}(client)
	}
	wg.Wait()
}
