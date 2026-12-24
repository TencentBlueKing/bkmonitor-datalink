#!/usr/bin/env python3
# Tencent is pleased to support the open source community by making
# 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
# Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
# Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
# You may obtain a copy of the License at http://opensource.org/licenses/MIT
# Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
# an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
# specific language governing permissions and limitations under the License.

# /// script
# dependencies = ["jinja2>=3.1", "pyyaml>=6"]
# ///

import unittest
from pathlib import Path

import yaml
from jinja2.sandbox import SandboxedEnvironment


ROOT = Path(__file__).resolve().parents[2] / "pkg/collector/support-files"
TEMPLATES = (
    ROOT / "templates/linux/x86_64/etc/bk-collector-application.conf.tpl",
    ROOT / "v3/plugins_linux_x86_64/templates/bk-collector-application.conf.template",
)


class ApplicationTemplateTest(unittest.TestCase):
    def test_no_sdk_config_preserves_whitespace_and_quotes(self):
        service = {
            "unique_key": "order.server",
            "sampler_config": {
                "name": "sampler/random",
                "type": "random",
                "sampling_percentage": 10,
            },
        }
        for path in TEMPLATES:
            with self.subTest(template=path.name):
                template = SandboxedEnvironment().from_string(path.read_text())
                text = template.render(service_configs=[service])
                self.assertNotIn("sdk_remote_config", text)
                self.assertIn("\ndefault:\n  processor:\n", text)
                self.assertIn("\nservice:\n  - id: 'order.server'\n    processor:\n", text)
                self.assertEqual(
                    text, template.render(sdk_remote_config={}, service_configs=[{**service, "sdk_remote_config": {}}])
                )

    def test_service_clear_keeps_empty_list_without_null_processor(self):
        rule = {"scope_name": "default", "metric_name": "rpc_server_handled_seconds", "buckets": [1, 2]}
        default = {"rpc": {"histogram_buckets": [rule]}}
        clear = {"rpc": {"histogram_buckets": []}}
        for path in TEMPLATES:
            with self.subTest(template=path.name):
                template = SandboxedEnvironment().from_string(path.read_text())
                text = template.render(
                    bk_biz_id=1,
                    bk_app_name="example",
                    bk_data_token="example",
                    sdk_remote_config=default,
                    service_configs=[{"unique_key": "order.server", "sdk_remote_config": clear}],
                )
                config = yaml.safe_load(text)
                self.assertEqual(default, config["default"]["sdk_remote_config"])
                self.assertEqual([{"id": "order.server", "sdk_remote_config": clear}], config["service"])


if __name__ == "__main__":
    unittest.main()
