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
	"strings"
	"testing"
	"time"
)

func TestLoadHandleConfigEnabledAndRedacted(t *testing.T) {
	t.Parallel()

	path := writeConfig(t, `handle:
  enabled: true
  database:
    driver: mysql
    dsn: "root:handle-db-secret@tcp(127.0.0.1:3306)/linkd?parseTime=true"
  queue:
    stream: linkd:handle:triggers
    group: linkd-handle
    consumer_prefix: linkd-handle
    concurrency: 16
  workers:
    upgrade_interval_seconds: 10
    reminder_interval_seconds: 20
    healing_poll_interval_seconds: 15
    ticket_poll_interval_seconds: 30
    notify_concurrency: 8
  assets:
    base_url: "http://127.0.0.1:8000"
    timeout_seconds: 10
    jwt:
      secret_key: "handle-asset-secret"
      username: "admin"
  action_executor:
    provider: kac
    endpoint: "http://127.0.0.1:8000/kac/internal/linkd/action-execute/"
    timeout_seconds: 15
    max_response_bytes: 1048576
    jwt:
      secret_key: "handle-exec-secret"
      username: "admin"
`)
	cfg, err := load(path, Overrides{}, mapLookup(nil))
	if err != nil {
		t.Fatalf("load() error = %v", err)
	}
	if !cfg.HandleConfigured() || !cfg.HandleEnabled() {
		t.Fatalf("expected handle configured and enabled, got configured=%v enabled=%v", cfg.HandleConfigured(), cfg.HandleEnabled())
	}
	if cfg.Handle.Queue.Concurrency != 16 || cfg.Handle.Queue.ReadBlock() != time.Second {
		t.Fatalf("unexpected handle queue config: %#v", cfg.Handle.Queue)
	}
	if cfg.Handle.Workers.UpgradeInterval() != 10*time.Second || cfg.Handle.Workers.NotifyConcurrency != 8 {
		t.Fatalf("unexpected handle workers config: %#v", cfg.Handle.Workers)
	}
	if cfg.Handle.ActionExecutor.Provider != ActionExecutorProviderKAC {
		t.Fatalf("unexpected action executor provider: %q", cfg.Handle.ActionExecutor.Provider)
	}

	printed, err := MarshalRedacted(cfg)
	if err != nil {
		t.Fatalf("MarshalRedacted() error = %v", err)
	}
	output := string(printed)
	for _, secret := range []string{"handle-db-secret", "handle-asset-secret", "handle-exec-secret"} {
		if strings.Contains(output, secret) {
			t.Fatalf("MarshalRedacted() leaked %q:\n%s", secret, output)
		}
	}
	if !strings.Contains(cfg.Handle.Database.DSN, "handle-db-secret") {
		t.Fatal("MarshalRedacted() mutated original handle DSN")
	}
}

func TestLoadHandleConfigDisabledAndOmitted(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		content        string
		wantConfigured bool
		wantEnabled    bool
		wantErr        string
	}{
		{
			name:           "omitted handle preserves existing configs",
			content:        "{}\n",
			wantConfigured: false,
			wantEnabled:    false,
		},
		{
			name: "disabled handle allows empty dsn",
			content: `handle:
  enabled: false
`,
			wantConfigured: true,
			wantEnabled:    false,
		},
		{
			name: "enabled handle omitted enabled flag defaults true and requires dsn",
			content: `handle:
  database:
    driver: mysql
`,
			wantErr: "handle.database: dsn is required",
		},
		{
			name: "disabled handle still validates numeric bounds",
			content: `handle:
  enabled: false
  workers:
    notify_concurrency: -1
`,
			wantErr: "handle.workers: notify_concurrency",
		},
		{
			name: "invalid action executor provider rejected",
			content: `handle:
  enabled: false
  action_executor:
    provider: unknown
`,
			wantErr: "handle.action_executor: unsupported provider",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := load(writeConfig(t, tc.content), Overrides{}, mapLookup(nil))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("load() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("load() unexpected error = %v", err)
			}
			if cfg.HandleConfigured() != tc.wantConfigured || cfg.HandleEnabled() != tc.wantEnabled {
				t.Fatalf("handle flags got configured=%v enabled=%v, want %v/%v",
					cfg.HandleConfigured(), cfg.HandleEnabled(), tc.wantConfigured, tc.wantEnabled)
			}
		})
	}
}

func TestLoadControlPlaneConvergenceConfig(t *testing.T) {
	t.Parallel()

	t.Run("empty convergence section applies defaults", func(t *testing.T) {
		t.Parallel()
		cfg, err := load(writeConfig(t, `control_plane:
  convergence: {}
`), Overrides{}, mapLookup(nil))
		if err != nil {
			t.Fatalf("load() error = %v", err)
		}
		if cfg.ControlPlane == nil {
			t.Fatal("expected ControlPlane to be non-nil")
		}
		if cfg.ControlPlane.Convergence.BatchSize != 128 || cfg.ControlPlane.Convergence.Concurrency != 8 {
			t.Fatalf("unexpected convergence defaults: %#v", cfg.ControlPlane.Convergence)
		}
		settings := cfg.ConvergenceControlSettings()
		if settings.BatchSize != 128 || settings.Concurrency != 8 {
			t.Fatalf("unexpected ConvergenceControlSettings: %#v", settings)
		}
	})

	t.Run("custom convergence overrides preserved", func(t *testing.T) {
		t.Parallel()
		cfg, err := load(writeConfig(t, `control_plane:
  convergence:
    batch_size: 256
    concurrency: 16
`), Overrides{}, mapLookup(nil))
		if err != nil {
			t.Fatalf("load() error = %v", err)
		}
		settings := cfg.ConvergenceControlSettings()
		if settings.BatchSize != 256 || settings.Concurrency != 16 {
			t.Fatalf("unexpected ConvergenceControlSettings: %#v", settings)
		}
	})

	t.Run("omitted control plane returns default convergence settings", func(t *testing.T) {
		t.Parallel()
		settings := Default().ConvergenceControlSettings()
		if settings.BatchSize != 128 || settings.Concurrency != 8 {
			t.Fatalf("unexpected default ConvergenceControlSettings: %#v", settings)
		}
	})

	t.Run("invalid convergence rejected", func(t *testing.T) {
		t.Parallel()
		_, err := load(writeConfig(t, `control_plane:
  convergence:
    batch_size: -1
    concurrency: 8
`), Overrides{}, mapLookup(nil))
		if err == nil || !strings.Contains(err.Error(), "control_plane.convergence.batch_size") {
			t.Fatalf("expected convergence batch_size validation error, got %v", err)
		}
	})
}
