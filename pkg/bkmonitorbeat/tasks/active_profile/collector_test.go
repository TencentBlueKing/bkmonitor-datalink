// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License");

package active_profile

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/bkmonitorbeat/configs"
)

// 配置清洗接受的每种采集方式都必须注册了 collector，否则通过清洗的任务进入 collect 时
// 找不到入口。
func TestCollectorsCoverSupportedMethods(t *testing.T) {
	for _, method := range []string{
		configs.ActiveProfileMethodPerf, configs.ActiveProfileMethodGolang, configs.ActiveProfileMethodJava,
	} {
		if collectors[method] == nil {
			t.Errorf("collection_method %q has no collector", method)
		}
	}
}
