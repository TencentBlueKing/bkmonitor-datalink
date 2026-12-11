// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/handle"
	"linkd/internal/store/memory"
	"linkd/internal/telemetry"
)

func TestRunHandleCommandRegisteredAndCustomRunner(t *testing.T) {
	t.Parallel()

	path := writeCLIConfig(t, `storage:
  redis:
    address: 127.0.0.1:6379
    database: 15
control_plane:
  convergence:
    batch_size: 200
    concurrency: 12
handle:
  enabled: true
  database:
    driver: mysql
    dsn: "root:@tcp(127.0.0.1:3306)/linkd_v2_test?parseTime=true"
  queue:
    stream: linkd:handle:triggers
    group: linkd-handle
    consumer_prefix: linkd-handle
    concurrency: 16
`)

	var (
		called bool
		gotCfg config.Config
		gotRT  *telemetry.Runtime
	)
	cmd := NewRootCommand("2.0.0-test", "abc1234", Dependencies{
		HandleRunner: func(_ context.Context, cfg config.Config, logger *slog.Logger, rt *telemetry.Runtime) error {
			if logger == nil {
				return errors.New("logger is nil")
			}
			called = true
			gotCfg = cfg
			gotRT = rt
			return nil
		},
	})
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"run", "handle", "--config", path, "--listen-address", "127.0.0.1:18081"})

	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("ExecuteContext() error = %v", err)
	}
	if !called {
		t.Fatal("expected HandleRunner to be invoked")
	}
	if gotRT == nil {
		t.Fatal("expected telemetry runtime to be initialized")
	}
	if !gotCfg.HandleEnabled() || gotCfg.Handle.Queue.Concurrency != 16 {
		t.Fatalf("unexpected handle config passed to runner: %#v", gotCfg.Handle)
	}
	if gotCfg.ControlPlane == nil || gotCfg.ControlPlane.Convergence.BatchSize != 200 || gotCfg.ControlPlane.Convergence.Concurrency != 12 {
		t.Fatalf("unexpected convergence config passed to runner: %#v", gotCfg.ControlPlane)
	}
}

func TestRunHandleCommandDefaultValidationRejectsDisabledConfig(t *testing.T) {
	t.Parallel()

	path := writeCLIConfig(t, `handle:
  enabled: false
`)
	cmd := NewRootCommand("2.0.0-test", "abc1234", Dependencies{})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"run", "handle", "--config", path})

	err := cmd.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "handle is disabled") {
		t.Fatalf("ExecuteContext() error = %v, want disabled handle error", err)
	}
}

func TestValidateHandleConfig(t *testing.T) {
	t.Parallel()

	enabledTrue := true
	enabledFalse := false
	validRedis := &config.StorageConfig{
		Redis: &config.RedisConfig{Address: "127.0.0.1:6379"},
	}

	cases := []struct {
		name    string
		cfg     config.Config
		wantErr string
	}{
		{
			name:    "omitted handle section rejected",
			cfg:     config.Default(),
			wantErr: "handle is disabled",
		},
		{
			name: "explicitly disabled handle rejected",
			cfg: config.Config{
				Handle:  config.HandleConfig{Enabled: &enabledFalse},
				Storage: validRedis,
			},
			wantErr: "handle is disabled",
		},
		{
			name: "missing redis rejected",
			cfg: config.Config{
				Handle: config.HandleConfig{
					Enabled: &enabledTrue,
					Database: config.HandleDatabaseConfig{
						Driver: config.DatabaseDriverMySQL,
						DSN:    "root:@tcp(127.0.0.1:3306)/linkd?parseTime=true",
					},
				},
			},
			wantErr: "storage.redis is required",
		},
		{
			name: "unsupported dm driver rejected by current handle runtime",
			cfg: config.Config{
				Handle: config.HandleConfig{
					Enabled: &enabledTrue,
					Database: config.HandleDatabaseConfig{
						Driver: config.DatabaseDriverDM,
						DSN:    "dm://user:pass@127.0.0.1:5236",
					},
				},
				Storage: validRedis,
			},
			wantErr: "not yet supported",
		},
		{
			name: "valid mysql and redis accepted",
			cfg: config.Config{
				Handle: config.HandleConfig{
					Enabled: &enabledTrue,
					Database: config.HandleDatabaseConfig{
						Driver: config.DatabaseDriverMySQL,
						DSN:    "root:@tcp(127.0.0.1:3306)/linkd?parseTime=true",
					},
				},
				Storage: validRedis,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateHandleConfig(tc.cfg)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("validateHandleConfig() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateHandleConfig() unexpected error = %v", err)
			}
		})
	}
}

func TestHandleStoreAlertAdapterRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repo := memory.New()
	adapter := newHandleStoreAlertAdapter(repo)

	if _, err := adapter.GetAlertView(ctx, "tenant-a", "missing"); !errors.Is(err, handle.ErrNotFound) {
		t.Fatalf("GetAlertView missing error = %v, want handle.ErrNotFound", err)
	}

	now := time.Date(2026, 12, 9, 12, 30, 0, 0, time.UTC)
	_, err := repo.CreateAlert(ctx, domain.Alert{
		Revision:           1,
		EventSourceVersion: 1,
		AlertID:            "alert-adapter-1",
		BKTenantID:         "tenant-a",
		BKBizID:            7,
		EventSourceID:      "src_demo",
		SourceName:         "Zabbix",
		Fingerprint:        "fp-adapter-1",
		Title:              "Disk Full",
		Content:            "/var usage 95%",
		Object:             "10.0.0.21",
		Severity:           "critical",
		Status:             domain.AlertStatusActive,
		ResponseState:      domain.AlertResponseStateActive,
		TriggerEventID:     "evt-1",
		LatestEventID:      "evt-1",
		LastOccurredAt:     now,
		BeginAt:            now,
		CreateAt:           now,
		UpdateAt:           now,
		SubjectSystem:      "cmdb",
		SubjectType:        "host",
		SubjectID:          "host-21",
		SubjectName:        "node-21",
		Dimensions:         domain.DimensionMap{"mount": domain.NewStringScalar("/var")},
		Labels:             domain.DimensionMap{"tier": domain.NewStringScalar("db")},
		ExtraData:          domain.JSONObject{"region": json.RawMessage(`"ap-guangzhou"`)},
		EnrichStatus:       domain.EnrichStatusSucceeded,
		Enrich:             domain.JSONObject{"processors": json.RawMessage(`[]`)},
		SourceEventID:      "src-evt-1",
		SourceAlertID:      "src-alert-1",
	})
	if err != nil {
		t.Fatalf("CreateAlert: %v", err)
	}

	err = adapter.UpdateAlertDisposal(ctx, "tenant-a", "alert-adapter-1", handle.AlertDisposal{
		Status:    handle.DisposalStatusManual,
		Action:    handle.ActionDispatch,
		PolicyID:  "pol-dispatch",
		Assignees: []string{"bob", "alice"},
		Responder: "alice",
		UpdatedAt: now.Add(time.Minute),
		Summary:   "dispatched to oncall",
	})
	if err != nil {
		t.Fatalf("UpdateAlertDisposal: %v", err)
	}

	view, err := adapter.GetAlertView(ctx, "tenant-a", "alert-adapter-1")
	if err != nil {
		t.Fatalf("GetAlertView: %v", err)
	}
	if view.Space != "7" || view.BKBizID != 7 || view.Object != "10.0.0.21" {
		t.Fatalf("unexpected view basic fields: %#v", view)
	}
	if got, ok := view.ExtraData["region"].(string); !ok || got != "ap-guangzhou" {
		t.Fatalf("unexpected view extra_data: %#v", view.ExtraData)
	}
	if view.Disposal == nil || view.Disposal.Status != handle.DisposalStatusManual || view.Disposal.Summary != "dispatched to oncall" {
		t.Fatalf("unexpected view disposal: %#v", view.Disposal)
	}
}
