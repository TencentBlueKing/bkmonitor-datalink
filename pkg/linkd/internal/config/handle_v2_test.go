// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package config

import (
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestHandleConfigDefaultsAndYAML(t *testing.T) {
	raw := `
enabled: true
database:
  driver: mysql
  dsn: "user:pass@tcp(127.0.0.1:3306)/linkd?parseTime=true"
queue:
  stream: linkd:handle:triggers
  group: linkd-handle
  consumer_prefix: linkd-handle
  concurrency: 32
workers:
  upgrade_interval_seconds: 15
  reminder_interval_seconds: 15
  healing_poll_interval_seconds: 15
  ticket_poll_interval_seconds: 30
  notify_concurrency: 32
assets:
  base_url: "http://127.0.0.1:8000"
  timeout_seconds: 10
  jwt:
    secret_key: "asset-secret"
    username: "admin"
action_executor:
  provider: kac
  endpoint: "http://127.0.0.1:8000/kac/internal/linkd/action-execute/"
  timeout_seconds: 15
  max_response_bytes: 1048576
  jwt:
    secret_key: "exec-secret"
    username: "admin"
`
	var cfg HandleConfig
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal handle config: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate handle config: %v", err)
	}

	d := cfg.WithDefaults()
	if !d.IsEnabled() {
		t.Fatalf("expected handle config to be enabled")
	}
	if d.Queue.ReadBlock() != time.Second {
		t.Fatalf("unexpected default read block: %v", d.Queue.ReadBlock())
	}
	if d.Workers.UpgradeInterval() != 15*time.Second || d.Workers.TicketPollInterval() != 30*time.Second {
		t.Fatalf("unexpected worker intervals: upgrade=%v ticket=%v", d.Workers.UpgradeInterval(), d.Workers.TicketPollInterval())
	}
	if d.Assets.Timeout() != 10*time.Second || d.ActionExecutor.Timeout() != 15*time.Second {
		t.Fatalf("unexpected timeouts: assets=%v executor=%v", d.Assets.Timeout(), d.ActionExecutor.Timeout())
	}

	redacted := d.Redacted()
	if redacted.Database.DSN != redactedSecret {
		t.Fatalf("expected DSN to be redacted, got %q", redacted.Database.DSN)
	}
	if redacted.Assets.JWT.SecretKey != redactedSecret {
		t.Fatalf("expected assets JWT secret to be redacted, got %q", redacted.Assets.JWT.SecretKey)
	}
	if redacted.ActionExecutor.JWT.SecretKey != redactedSecret {
		t.Fatalf("expected action_executor JWT secret to be redacted, got %q", redacted.ActionExecutor.JWT.SecretKey)
	}
}

func TestHandleConfigValidation(t *testing.T) {
	disabled := false
	validBase := func() HandleConfig {
		return HandleConfig{
			Database: HandleDatabaseConfig{
				Driver: "mysql",
				DSN:    "root@tcp(127.0.0.1:3306)/linkd?parseTime=true",
			},
		}
	}

	cases := []struct {
		name    string
		mutate  func(*HandleConfig)
		wantErr bool
	}{
		{
			name:    "valid minimal enabled with defaults",
			mutate:  func(_ *HandleConfig) {},
			wantErr: false,
		},
		{
			name: "disabled allows empty dsn",
			mutate: func(c *HandleConfig) {
				c.Enabled = &disabled
				c.Database.DSN = ""
			},
			wantErr: false,
		},
		{
			name: "enabled requires dsn",
			mutate: func(c *HandleConfig) {
				c.Database.DSN = ""
			},
			wantErr: true,
		},
		{
			name: "unsupported database driver",
			mutate: func(c *HandleConfig) {
				c.Database.Driver = "postgres"
			},
			wantErr: true,
		},
		{
			name: "dm database driver accepted",
			mutate: func(c *HandleConfig) {
				c.Database.Driver = "dm"
			},
			wantErr: false,
		},
		{
			name: "invalid queue concurrency",
			mutate: func(c *HandleConfig) {
				c.Queue.Concurrency = -1
			},
			wantErr: true,
		},
		{
			name: "invalid worker interval",
			mutate: func(c *HandleConfig) {
				c.Workers.ReminderIntervalSeconds = 7200
			},
			wantErr: true,
		},
		{
			name: "invalid assets base url",
			mutate: func(c *HandleConfig) {
				c.Assets.BaseURL = "ftp://example.com"
			},
			wantErr: true,
		},
		{
			name: "invalid action executor provider",
			mutate: func(c *HandleConfig) {
				c.ActionExecutor.Provider = "unknown"
			},
			wantErr: true,
		},
		{
			name: "atomic_service provider accepted",
			mutate: func(c *HandleConfig) {
				c.ActionExecutor.Provider = ActionExecutorProviderAtomicService
				c.ActionExecutor.Endpoint = "https://atomic.internal/execute"
			},
			wantErr: false,
		},
		{
			name: "max_response_bytes too small",
			mutate: func(c *HandleConfig) {
				c.ActionExecutor.MaxResponseBytes = 512
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validBase()
			tc.mutate(&cfg)
			err := cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("expected validation error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
		})
	}
}

func TestConvergenceControlConfig(t *testing.T) {
	cfg := (ConvergenceControlConfig{}).WithDefaults()
	if cfg.BatchSize != 128 || cfg.Concurrency != 8 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected validate error: %v", err)
	}

	badBatch := ConvergenceControlConfig{BatchSize: -5, Concurrency: 4}
	if err := badBatch.Validate(); err == nil {
		t.Fatalf("expected error for negative batch_size")
	}
	badConc := ConvergenceControlConfig{BatchSize: 64, Concurrency: 999}
	if err := badConc.Validate(); err == nil {
		t.Fatalf("expected error for excessive concurrency")
	}
}
