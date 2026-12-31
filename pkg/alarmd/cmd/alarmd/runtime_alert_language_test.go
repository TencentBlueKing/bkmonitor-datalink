// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package main

import (
	"testing"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/config"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/i18n"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/platformsettings"
)

// The language alarmd writes its alert texts in is the platform settings copy's where the process keeps one - which
// resolves KAC's system setting over the rendered default - and the rendered default alone where it keeps none (an
// isolated Control role); Chinese where nothing says.
func TestTheAlertLanguageIsTheSettingsCopysOrElseTheRenderedDefault(t *testing.T) {
	rendered := config.Default()
	english := "en"
	rendered.PhaseTwo.PlatformSettings.DefaultLanguage = &english
	if got := alertLanguage(rendered, nil).Current(); got != i18n.English {
		t.Fatalf("no copy, rendered en: %s, want English", got)
	}
	if got := alertLanguage(config.Default(), nil).Current(); got != i18n.Chinese {
		t.Fatalf("no copy, nothing rendered: %s, want Chinese", got)
	}
	chinese := "zh_hans"
	copied, err := platformsettings.New(platformsettings.Options{Deployment: platformsettings.Layer{DefaultLanguage: &chinese}})
	if err != nil {
		t.Fatal(err)
	}
	if got := alertLanguage(rendered, copied).Current(); got != i18n.Chinese {
		t.Fatalf("a copy resolving Chinese beside a rendered en: %s, want the copy's", got)
	}
}
