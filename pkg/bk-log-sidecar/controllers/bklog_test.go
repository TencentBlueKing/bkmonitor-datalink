// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 日志平台 (BlueKing - Log) available.
// Copyright (C) 2017-2021 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
//

package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

type bkLogSidecarSuite struct {
	suite.Suite
	bkLogSidecar *BkLogSidecar
}

func (s *bkLogSidecarSuite) SetupSuite() {
	s.bkLogSidecar = &BkLogSidecar{
		log: ctrl.Log.WithName("bkLogSidecar"),
	}
}

func (s *bkLogSidecarSuite) TestMatchWorkload() {

}

func (s *bkLogSidecarSuite) TestMatchWorkloadType() {

}

func (s *bkLogSidecarSuite) TestMatchWorkloadName() {

}

func (s *bkLogSidecarSuite) TestMatchContainerName() {
	containerNameTests := []struct {
		containerName        string
		containerNameMatch   []string
		containerNameExclude []string
		result               bool
	}{
		{
			"test",
			[]string{"test"},
			[]string{},
			true,
		},
		{
			"test",
			[]string{"test", "test1"},
			[]string{"test"},
			false,
		},
		{
			"test",
			[]string{},
			[]string{"test"},
			false,
		},
		{
			"test",
			[]string{},
			[]string{"test1"},
			true,
		},
		{
			"test",
			[]string{"", "tasdf", "test"},
			[]string{},
			true,
		},
		{
			"test",
			[]string{"tes"},
			[]string{},
			false,
		},
		{
			"test",
			[]string{"tes", "gdf"},
			[]string{},
			false,
		},
		{
			"test",
			[]string{"es", "gdf"},
			[]string{},
			false,
		},
	}
	for _, test := range containerNameTests {
		assert.Equal(s.T(), test.result, s.bkLogSidecar.matchContainerName(test.containerName, test.containerNameMatch, test.containerNameExclude))
	}
}

func TestBkLogSidecar(t *testing.T) {
	suite.Run(t, new(bkLogSidecarSuite))
}

func TestAnnotationSelector(t *testing.T) {
	sidecar := &BkLogSidecar{}
	annotations := map[string]string{"example.com/set": "blue.*", "empty": ""}
	for _, tc := range []struct {
		name, key string
		op        metav1.LabelSelectorOperator
		values    []string
		want      bool
	}{
		{"literal", "example.com/set", "In", []string{"green", "blue.*"}, true},
		{"different literal", "example.com/set", "In", []string{"blue.stable"}, false},
		{"not in", "example.com/set", "NotIn", []string{"blue.*"}, false},
		{"missing not in", "missing", "NotIn", []string{""}, true},
		{"missing in", "missing", "In", []string{""}, false},
		{"exists empty", "empty", "Exists", nil, true},
		{"absent", "missing", "DoesNotExist", nil, true},
		{"invalid key", "bad key", "NotIn", []string{"x"}, false},
		{"invalid arity", "empty", "Exists", []string{"x"}, false},
		{"empty set", "missing", "NotIn", nil, false},
		{"unknown operator", "missing", "Other", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: tc.key, Operator: tc.op, Values: tc.values}}, MatchLabels: map[string]string{"empty": ""}}
			assert.Equal(t, tc.want, sidecar.matchAnnotation(sel, annotations))
		})
	}
	sel := metav1.LabelSelector{MatchLabels: map[string]string{"example.com/set": "blue.*"}}
	assert.True(t, sidecar.matchAnnotation(sel, annotations))
	assert.False(t, sidecar.matchAnnotation(sel, map[string]string{"example.com/set": "blue.stable"}))
	assert.False(t, sidecar.matchLabel(sel, annotations))
}
