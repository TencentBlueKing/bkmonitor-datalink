// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package objectsref

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	clienttesting "k8s.io/client-go/testing"

	loggingv1alpha1 "github.com/TencentBlueKing/bkmonitor-datalink/pkg/operator/apis/logging/v1alpha1"
	bkfake "github.com/TencentBlueKing/bkmonitor-datalink/pkg/operator/client/clientset/versioned/fake"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/operator/configs"
)

const (
	testLogNamespace  = "logging"
	testBarrierDataID = 9999
)

func loadTestConfig(t *testing.T, content string) {
	prev := *configs.G()
	t.Cleanup(func() { *configs.G() = prev })

	path := filepath.Join(t.TempDir(), "operator.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	require.NoError(t, configs.Load(path))
}

// newTestLogConfig 生成采集全部命名空间、全部容器的 BkLogConfig，env 为 nil 时不带 bk_env 标签
func newTestLogConfig(name string, dataID int64, env *string) *loggingv1alpha1.BkLogConfig {
	obj := &loggingv1alpha1.BkLogConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       testLogNamespace,
			ResourceVersion: "1",
		},
		Spec: loggingv1alpha1.BkLogConfigSpec{
			DataId:            dataID,
			LogConfigType:     logConfigTypeStd,
			AllContainer:      true,
			NamespaceSelector: loggingv1alpha1.NamespaceSelector{Any: true},
			// allContainer 为 true 时不再使用 labelSelector
			LabelSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "not-exist"}},
		},
	}
	if env != nil {
		obj.Labels = map[string]string{"bk_env": *env}
	}
	return obj
}

func newTestNodeLogConfig(name string, dataID int64, env *string) *loggingv1alpha1.BkLogConfig {
	obj := newTestLogConfig(name, dataID, env)
	obj.Spec = loggingv1alpha1.BkLogConfigSpec{
		DataId:        dataID,
		LogConfigType: logConfigTypeNode,
	}
	return obj
}

type dataSourceRelationTester struct {
	t          *testing.T
	watcher    *watch.RaceFreeFakeWatcher
	controller *ObjectsController
	barrierEnv *string
	barriers   int
}

// newDataSourceRelationTester 列表阶段返回 objs，后续变更通过 watcher 下发，barrierEnv 须为当前配置允许的环境
func newDataSourceRelationTester(t *testing.T, barrierEnv *string, objs ...*loggingv1alpha1.BkLogConfig) *dataSourceRelationTester {
	items := make([]runtime.Object, 0, len(objs))
	for _, obj := range objs {
		items = append(items, obj)
	}

	client := bkfake.NewSimpleClientset(items...)
	watcher := watch.NewRaceFreeFake()
	client.PrependWatchReactor(resourceBkLogConfigs, clienttesting.DefaultWatchReactor(watcher, nil))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	resources := map[GVRK]struct{}{
		{Group: "bk.tencent.com", Version: "v1alpha1", Resource: resourceBkLogConfigs, Kind: kindBkLogConfig}: {},
	}
	bkLogConfigObjs, err := newBklogConfigObjects(ctx, client, resources)
	require.NoError(t, err)

	podObjs := NewPodMap()
	for _, id := range []ObjectID{{Namespace: "ns-a", Name: "pod-a"}, {Namespace: "ns-b", Name: "pod-b"}} {
		podObjs.Set(PodObject{ID: id, Containers: []ContainerKey{{Name: "main"}}})
	}
	nodeObjs := NewNodeMap()
	require.NoError(t, nodeObjs.Set(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "127.0.0.1"}},
		},
	}))

	return &dataSourceRelationTester{
		t:       t,
		watcher: watcher,
		controller: &ObjectsController{
			podObjs:         podObjs,
			nodeObjs:        nodeObjs,
			bkLogConfigObjs: bkLogConfigObjs,
		},
		barrierEnv: barrierEnv,
	}
}

func (r *dataSourceRelationTester) write() []string {
	buf := &bytes.Buffer{}
	r.controller.WriteDataSourceRelations(buf)
	return strings.Split(strings.TrimSpace(buf.String()), "\n")
}

// relations 返回当前输出的关系指标
// 事件按顺序处理，追加的 barrier 对象出现在输出中，说明此前的事件均已处理完成
func (r *dataSourceRelationTester) relations() []string {
	r.barriers++
	name := fmt.Sprintf("barrier-%d", r.barriers)
	r.watcher.Add(newTestLogConfig(name, testBarrierDataID, r.barrierEnv))

	var lines []string
	require.Eventually(r.t, func() bool {
		lines = r.write()
		return strings.Contains(strings.Join(lines, "\n"), fmt.Sprintf(`bklogconfig_name="%s"`, name))
	}, 10*time.Second, 10*time.Millisecond)

	ret := make([]string, 0, len(lines))
	for _, line := range lines {
		if !strings.Contains(line, fmt.Sprintf(`bk_data_id="%d"`, testBarrierDataID)) {
			ret = append(ret, line)
		}
	}
	return ret
}

func TestDataSourceRelationsFilterByLogBkEnv(t *testing.T) {
	envEmpty, envX, envY := "", "x", "y"

	expected := map[string][]string{
		"pod-none": {
			`bklogconfig_with_datasource_relation{bk_data_id="1001",bklogconfig_namespace="logging",bklogconfig_name="pod-none"} 1`,
			`datasource_with_pod_relation{bk_data_id="1001",namespace="ns-a",pod="pod-a"} 1`,
			`datasource_with_pod_relation{bk_data_id="1001",namespace="ns-b",pod="pod-b"} 1`,
		},
		"pod-empty": {
			`bklogconfig_with_datasource_relation{bk_data_id="1002",bklogconfig_namespace="logging",bklogconfig_name="pod-empty"} 1`,
			`datasource_with_pod_relation{bk_data_id="1002",namespace="ns-a",pod="pod-a"} 1`,
			`datasource_with_pod_relation{bk_data_id="1002",namespace="ns-b",pod="pod-b"} 1`,
		},
		"pod-x": {
			`bklogconfig_with_datasource_relation{bk_data_id="1003",bklogconfig_namespace="logging",bklogconfig_name="pod-x"} 1`,
			`datasource_with_pod_relation{bk_data_id="1003",namespace="ns-a",pod="pod-a"} 1`,
			`datasource_with_pod_relation{bk_data_id="1003",namespace="ns-b",pod="pod-b"} 1`,
		},
		"pod-y": {
			`bklogconfig_with_datasource_relation{bk_data_id="1004",bklogconfig_namespace="logging",bklogconfig_name="pod-y"} 1`,
			`datasource_with_pod_relation{bk_data_id="1004",namespace="ns-a",pod="pod-a"} 1`,
			`datasource_with_pod_relation{bk_data_id="1004",namespace="ns-b",pod="pod-b"} 1`,
		},
		"node-none": {
			`bklogconfig_with_datasource_relation{bk_data_id="2001",bklogconfig_namespace="logging",bklogconfig_name="node-none"} 1`,
			`datasource_with_node_relation{bk_data_id="2001",node="node-1"} 1`,
		},
		"node-x": {
			`bklogconfig_with_datasource_relation{bk_data_id="2002",bklogconfig_namespace="logging",bklogconfig_name="node-x"} 1`,
			`datasource_with_node_relation{bk_data_id="2002",node="node-1"} 1`,
		},
		"node-y": {
			`bklogconfig_with_datasource_relation{bk_data_id="2003",bklogconfig_namespace="logging",bklogconfig_name="node-y"} 1`,
			`datasource_with_node_relation{bk_data_id="2003",node="node-1"} 1`,
		},
	}

	noEnv := []string{"pod-none", "pod-empty", "node-none"}
	onlyX := []string{"pod-x", "node-x"}
	noEnvAndX := append(append([]string{}, noEnv...), onlyX...)

	cases := []struct {
		name       string
		config     string
		barrierEnv *string
		accepted   []string
	}{
		{name: "not configured", config: `dry_run: false`, accepted: noEnv},
		{name: "log_bk_env", config: `log_bk_env: x`, barrierEnv: &envX, accepted: onlyX},
		{name: "log_bk_envs with empty and x", config: `log_bk_envs: ["", "x"]`, barrierEnv: &envX, accepted: noEnvAndX},
		{name: "log_bk_envs with x", config: `log_bk_envs: ["x"]`, barrierEnv: &envX, accepted: onlyX},
		{name: "log_bk_envs with empty", config: "log_bk_env: x\nlog_bk_envs: [\"\"]", accepted: noEnv},
		{name: "log_bk_envs takes precedence", config: "log_bk_env: y\nlog_bk_envs: [\"\", \"x\"]", barrierEnv: &envX, accepted: noEnvAndX},
		{name: "empty log_bk_envs falls back", config: "log_bk_env: x\nlog_bk_envs: []", barrierEnv: &envX, accepted: onlyX},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			loadTestConfig(t, c.config)
			tester := newDataSourceRelationTester(
				t, c.barrierEnv,
				newTestLogConfig("pod-none", 1001, nil),
				newTestLogConfig("pod-empty", 1002, &envEmpty),
				newTestLogConfig("pod-x", 1003, &envX),
				newTestLogConfig("pod-y", 1004, &envY),
				newTestNodeLogConfig("node-none", 2001, nil),
				newTestNodeLogConfig("node-x", 2002, &envX),
				newTestNodeLogConfig("node-y", 2003, &envY),
			)

			var lines []string
			for _, name := range c.accepted {
				lines = append(lines, expected[name]...)
			}
			assert.ElementsMatch(t, lines, tester.relations())
		})
	}
}

func TestDataSourceRelationsOnLogConfigChanged(t *testing.T) {
	envX, envY := "x", "y"
	expected := []string{
		`bklogconfig_with_datasource_relation{bk_data_id="1001",bklogconfig_namespace="logging",bklogconfig_name="app"} 1`,
		`datasource_with_pod_relation{bk_data_id="1001",namespace="ns-a",pod="pod-a"} 1`,
		`datasource_with_pod_relation{bk_data_id="1001",namespace="ns-b",pod="pod-b"} 1`,
	}
	withVersion := func(obj *loggingv1alpha1.BkLogConfig, version string) *loggingv1alpha1.BkLogConfig {
		obj.ResourceVersion = version
		return obj
	}

	t.Run("label updated", func(t *testing.T) {
		loadTestConfig(t, `log_bk_envs: ["", "x"]`)
		tester := newDataSourceRelationTester(t, nil, newTestLogConfig("app", 1001, &envX))
		assert.ElementsMatch(t, expected, tester.relations())

		tester.watcher.Modify(withVersion(newTestLogConfig("app", 1001, &envY), "2"))
		assert.Empty(t, tester.relations())

		tester.watcher.Modify(withVersion(newTestLogConfig("app", 1001, nil), "3"))
		assert.ElementsMatch(t, expected, tester.relations())
	})

	t.Run("deleted", func(t *testing.T) {
		loadTestConfig(t, `log_bk_envs: ["", "x"]`)
		tester := newDataSourceRelationTester(t, nil, newTestLogConfig("app", 1001, &envX))
		assert.ElementsMatch(t, expected, tester.relations())

		tester.watcher.Delete(withVersion(newTestLogConfig("app", 1001, &envX), "2"))
		assert.Empty(t, tester.relations())
	})

	t.Run("deleted with unmatched label", func(t *testing.T) {
		loadTestConfig(t, `log_bk_envs: ["", "x"]`)
		tester := newDataSourceRelationTester(t, nil, newTestLogConfig("app", 1001, &envX))
		assert.ElementsMatch(t, expected, tester.relations())

		tester.watcher.Delete(withVersion(newTestLogConfig("app", 1001, &envY), "2"))
		assert.Empty(t, tester.relations())
	})
}
