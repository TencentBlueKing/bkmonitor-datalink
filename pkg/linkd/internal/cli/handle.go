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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/handle"
	handlestorage "linkd/internal/handle/storage"
	"linkd/internal/internaltoken"
	"linkd/internal/pipelinev2"
	"linkd/internal/policyv2"
	"linkd/internal/redisclient"
	"linkd/internal/store"
	repositoryassembly "linkd/internal/store/assembly"
	"linkd/internal/telemetry"
)

const (
	roleHandle                telemetry.Role = "handle"
	handleInitTimeout                        = 15 * time.Second
	handleHTTPShutdownTimeout                = 5 * time.Second
	handleHTTPReadHeaderTime                 = 5 * time.Second
	handleStorageMaxConns                    = 8
)

// HandleRunner 是 Linkd 2.0 独立告警处理进程的装配入口。
type HandleRunner = ProcessRunner

func newHandleCommand(options *commandOptions) *cobra.Command {
	command := newProcessCommand(options, processCommand{
		use:      "handle",
		short:    "启动 Linkd 2.0 告警处理编排进程",
		role:     roleHandle,
		validate: options.handleValidate,
		run: func(
			ctx context.Context,
			cfg config.Config,
			logger *slog.Logger,
			telemetryRuntime *telemetry.Runtime,
		) error {
			return options.handleRunner(ctx, cfg, logger, telemetryRuntime)
		},
	})
	command.Flags().StringVar(
		&options.handleListenAddress,
		"listen-address",
		"",
		"可选内部 HTTP 服务监听地址（暴露 /internal/handle/disposition-operation 与 /internal/handle/callbacks）",
	)
	return command
}

// validateHandleConfig 在建立外部连接前校验独立 handle 进程所需的最小静态配置。
func validateHandleConfig(cfg config.Config) error {
	if !cfg.HandleEnabled() {
		return fmt.Errorf("handle is disabled in configuration")
	}
	if err := cfg.Handle.Validate(); err != nil {
		return err
	}
	driver := cfg.Handle.Database.EffectiveDriver()
	if driver != config.DatabaseDriverMySQL {
		return fmt.Errorf("handle database driver %q is not yet supported by handle runtime", driver)
	}
	if cfg.Storage == nil || cfg.Storage.Redis == nil {
		return fmt.Errorf("storage.redis is required for handle process")
	}
	if err := cfg.Storage.Redis.Validate(); err != nil {
		return fmt.Errorf("storage.redis: %w", err)
	}
	return nil
}

func runHandleProcess(
	ctx context.Context,
	cfg config.Config,
	logger *slog.Logger,
	_ *telemetry.Runtime,
	listenAddress string,
) (runErr error) {
	if err := validateHandleConfig(cfg); err != nil {
		return err
	}
	if logger == nil {
		logger = slog.Default()
	}
	handleCfg := cfg.Handle.WithDefaults()

	initCtx, cancelInit := context.WithTimeout(ctx, handleInitTimeout)
	defer cancelInit()

	gormStore, err := handlestorage.OpenMySQL(initCtx, handleCfg.Database.DSN, handlestorage.MySQLOptions{})
	if err != nil {
		return fmt.Errorf("initialize handle mysql store: %w", err)
	}
	defer func() {
		if closeErr := gormStore.Close(); closeErr != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close handle mysql store: %w", closeErr))
		}
	}()

	redisClient, err := redisclient.New(cfg.Storage.Redis.ClientOptions())
	if err != nil {
		return fmt.Errorf("initialize handle redis client: %w", err)
	}
	defer func() {
		if closeErr := redisClient.Close(); closeErr != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close handle redis client: %w", closeErr))
		}
	}()
	if err := redisClient.Ping(initCtx).Err(); err != nil {
		return fmt.Errorf("ping handle redis: %w", err)
	}

	leases, err := handle.NewRedisLeaseManager(redisClient, "")
	if err != nil {
		return fmt.Errorf("initialize handle lease manager: %w", err)
	}

	var actionExecutor handle.ActionExecutor
	var notifier handle.Notifier
	var assignees handle.AssigneeResolver
	if strings.TrimSpace(handleCfg.ActionExecutor.Endpoint) != "" {
		if handleCfg.ActionExecutor.Provider == config.ActionExecutorProviderKAC && handleCfg.ActionExecutor.JWT.SecretKey == "" {
			handleCfg.ActionExecutor.JWT.SecretKey = cfg.Dispatch.JWT.SecretKey
			handleCfg.ActionExecutor.JWT.Username = "linkd-handle"
		}
		executor, err := handle.NewHTTPActionExecutor(handleCfg.ActionExecutor, nil)
		if err != nil {
			return fmt.Errorf("initialize handle action executor: %w", err)
		}
		actionExecutor = executor
		if handleCfg.ActionExecutor.Provider == config.ActionExecutorProviderKAC {
			notifier = executor
			assignees = executor
		}
	}

	var (
		alertReader  handle.AlertViewReader      = unavailableHandleAlertStore{}
		alertUpdater handle.AlertDisposalUpdater = unavailableHandleAlertStore{}
		repository   store.Repository
	)
	if cfg.Storage != nil && cfg.Storage.Repository != "" {
		repoRuntime, err := repositoryassembly.OpenExisting(initCtx, *cfg.Storage, handleStorageMaxConns)
		if err != nil {
			return fmt.Errorf("initialize handle alert repository: %w", err)
		}
		defer repositoryassembly.JoinCloseError(&runErr, repoRuntime)
		repository = repoRuntime.Repository
		adapter := newHandleStoreAlertAdapter(repository)
		alertReader = adapter
		alertUpdater = adapter
	}

	var closer handle.CloseAlertClient
	if strings.TrimSpace(cfg.Dispatch.JWT.SecretKey) != "" {
		closer, err = handle.NewLifecycleCloseClient(cfg.Dispatch)
		if err != nil {
			return fmt.Errorf("initialize handle lifecycle close client: %w", err)
		}
	}
	if strings.TrimSpace(listenAddress) != "" && closer == nil {
		return fmt.Errorf("dispatch.jwt.secret_key is required for handle HTTP")
	}

	var appendLog func(context.Context, domain.AlertLog) (store.AppendAlertLogResult, error)
	if repository != nil {
		appendLog = repository.AppendAlertLog
		if visible, ok := repository.(interface {
			AppendAlertLogVisible(context.Context, domain.AlertLog) (store.AppendAlertLogResult, error)
		}); ok {
			appendLog = visible.AppendAlertLogVisible
		}
	}
	var evaluator handle.PolicyEvaluator
	if cfg.Dispatch.HandleTriggerStream != "" {
		catalog, err := policyv2.NewConfiguredESStore(cfg.Storage)
		if err != nil {
			return err
		}
		defer func() { _ = catalog.Close() }()
		evaluator = pipelinev2.NewHandlePolicyEvaluator(policyv2.NewService(catalog), nil, nil)
	}
	orch, err := handle.NewOrchestrator(handle.OrchestratorDependencies{
		Store:              gormStore,
		Closer:             closer,
		Alerts:             alertReader,
		Updater:            alertUpdater,
		AlertLogAppender:   appendLog,
		Executor:           actionExecutor,
		Evaluator:          evaluator,
		Assignees:          assignees,
		Notifier:           notifier,
		Leases:             leases,
		OwnershipMode:      handle.OwnershipMode(handleCfg.OwnershipMode),
		Logger:             logger,
		TicketPollInterval: handleCfg.Workers.TicketPollInterval(),
		HealPollInterval:   handleCfg.Workers.HealingPollInterval(),
	})
	if err != nil {
		return fmt.Errorf("initialize handle orchestrator: %w", err)
	}

	if cfg.Dispatch.HandleTriggerStream != "" {
		handleCfg.Queue.Stream = cfg.Dispatch.HandleTriggerStream
	}
	consumerID := buildHandleConsumerID()
	consumer, err := handle.NewStreamConsumer(redisClient, handleCfg.Queue, consumerID, orch.HandleTrigger, logger)
	if err != nil {
		return fmt.Errorf("initialize handle stream consumer: %w", err)
	}
	if err := consumer.EnsureGroup(initCtx); err != nil {
		return fmt.Errorf("ensure handle stream group: %w", err)
	}

	workers := handle.NewWorkerSet(orch, handleCfg.Workers)

	var (
		httpServer   *http.Server
		httpListener net.Listener
	)
	if addr := strings.TrimSpace(listenAddress); addr != "" {
		var tokens *internaltoken.Toolkit
		if secret := strings.TrimSpace(cfg.Dispatch.JWT.SecretKey); secret != "" {
			tokens, err = internaltoken.New(secret, nil)
			if err != nil {
				return fmt.Errorf("initialize handle internal token verifier: %w", err)
			}
		}
		httpHandler, err := handle.NewHTTPHandler(orch, handle.HTTPHandlerOptions{
			InternalTokens: tokens,
		})
		if err != nil {
			return fmt.Errorf("initialize handle http handler: %w", err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
		})
		mux.Handle("/internal/handle/", httpHandler)
		httpListener, err = (&net.ListenConfig{}).Listen(initCtx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("listen handle http server %q: %w", addr, err)
		}
		httpServer = &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: handleHTTPReadHeaderTime,
		}
	}

	logger.InfoContext(
		ctx,
		"linkd handle started",
		"stream", handleCfg.Queue.Stream,
		"group", handleCfg.Queue.Group,
		"consumer_id", consumerID,
		"listen_address", listenAddress,
	)
	defer logger.InfoContext(context.Background(), "linkd handle stopped")

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	errCh := make(chan error, 3)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := consumer.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- fmt.Errorf("handle stream consumer: %w", err)
			cancelRun()
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := workers.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			errCh <- fmt.Errorf("handle workers: %w", err)
			cancelRun()
		}
	}()

	if httpServer != nil && httpListener != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := httpServer.Serve(httpListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("handle http server: %w", err)
				cancelRun()
			}
		}()
	}

	<-runCtx.Done()

	if httpServer != nil {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), handleHTTPShutdownTimeout)
		defer cancelShutdown()
		if err := httpServer.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			runErr = errors.Join(runErr, fmt.Errorf("shutdown handle http server: %w", err))
		}
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		runErr = errors.Join(runErr, err)
	}
	return runErr
}

func buildHandleConsumerID() string {
	hostname, err := os.Hostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		hostname = "handle"
	}
	return fmt.Sprintf("%s-%d", hostname, os.Getpid())
}

// unavailableHandleAlertStore 在未配置告警主仓储时提供显式错误返回，避免空指针异常。
type unavailableHandleAlertStore struct{}

func (unavailableHandleAlertStore) GetAlertView(_ context.Context, _, _ string) (handle.AlertView, error) {
	return handle.AlertView{}, handle.ErrNotFound
}

func (unavailableHandleAlertStore) UpdateAlertDisposal(_ context.Context, _, _ string, _ handle.AlertDisposal) error {
	return fmt.Errorf("handle alert repository is not configured")
}

// handleStoreAlertAdapter 将统一告警仓储适配为 handle.AlertViewReader 与 handle.AlertDisposalUpdater。
type handleStoreAlertAdapter struct {
	repo    store.Repository
	v2Store store.V2Store
}

func newHandleStoreAlertAdapter(repo store.Repository) *handleStoreAlertAdapter {
	adapter := &handleStoreAlertAdapter{repo: repo}
	if v2, ok := repo.(store.V2Store); ok {
		adapter.v2Store = v2
	}
	return adapter
}

func (a *handleStoreAlertAdapter) GetAlertView(ctx context.Context, tenantID, alertID string) (handle.AlertView, error) {
	stored, err := a.repo.GetAlert(ctx, tenantID, alertID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return handle.AlertView{}, handle.ErrNotFound
		}
		return handle.AlertView{}, err
	}
	alert := stored.Alert
	view := handle.AlertView{
		BKTenantID:    alert.BKTenantID,
		AlertID:       alert.AlertID,
		Space:         strconv.FormatInt(alert.BKBizID, 10),
		BKBizID:       alert.BKBizID,
		Status:        string(alert.Status),
		ResponseState: string(alert.ResponseState),
		Severity:      alert.Severity,
		Title:         alert.Title,
		Content:       alert.Content,
		Object:        alert.Object,
		ModelID:       alert.ModelID,
		ModelInstID:   alert.ModelInstID,
		SourceName:    alert.SourceName,
		EventSourceID: alert.EventSourceID,
		Dimensions:    dimensionMapToAny(alert.Dimensions),
		Labels:        dimensionMapToAny(alert.Labels),
		ExtraData:     jsonObjectToMap(alert.ExtraData),
		UpdatedAt:     alert.UpdateAt,
	}
	if alert.EndOperation != nil {
		view.EndOperationID = alert.EndOperation.ID
	}
	if alert.LastShieldOperation != nil {
		view.LastShieldOperationID = alert.LastShieldOperation.ID
	}
	if alert.Disposal != nil {
		disposal := &handle.AlertDisposal{
			Status:       handle.DisposalStatus(alert.Disposal.Status),
			Action:       handle.ActionType(alert.Disposal.Action),
			PolicyID:     alert.Disposal.PolicyID,
			Assignees:    append([]string(nil), alert.Disposal.Assignees...),
			Responder:    alert.Disposal.Responder,
			TicketID:     alert.Disposal.TicketID,
			HealTaskID:   alert.Disposal.HealTaskID,
			NotifyStatus: alert.Disposal.NotifyStatus,
			UpdatedAt:    alert.Disposal.UpdatedAt,
		}
		for key, target := range map[string]*string{
			"message": &disposal.Summary, "approval_record_id": &disposal.ApprovalRecordID,
			"ticket_url": &disposal.TicketURL, "heal_task_url": &disposal.HealTaskURL,
			"operation_id": &disposal.OperationID,
		} {
			if raw, ok := alert.Disposal.Summary[key]; ok {
				_ = json.Unmarshal(raw, target)
			}
		}
		view.Disposal = disposal
	}
	return view, nil
}

func (a *handleStoreAlertAdapter) UpdateAlertDisposal(ctx context.Context, tenantID, alertID string, disposal handle.AlertDisposal) error {
	if a.v2Store == nil {
		return fmt.Errorf("alert repository does not implement store.V2Store")
	}
	domainDisposal := domain.AlertDisposal{
		Status:       domain.AlertDisposalStatus(disposal.Status),
		Action:       string(disposal.Action),
		PolicyID:     disposal.PolicyID,
		Assignees:    append([]string(nil), disposal.Assignees...),
		Responder:    disposal.Responder,
		TicketID:     disposal.TicketID,
		HealTaskID:   disposal.HealTaskID,
		NotifyStatus: disposal.NotifyStatus,
		UpdatedAt:    disposal.UpdatedAt,
	}
	for key, value := range map[string]string{
		"message": disposal.Summary, "approval_record_id": disposal.ApprovalRecordID,
		"ticket_url": disposal.TicketURL, "heal_task_url": disposal.HealTaskURL,
		"operation_id": disposal.OperationID,
	} {
		if value != "" {
			if domainDisposal.Summary == nil {
				domainDisposal.Summary = make(domain.JSONObject)
			}
			encoded, _ := json.Marshal(value)
			domainDisposal.Summary[key] = encoded
		}
	}
	if visible, ok := a.v2Store.(interface {
		UpdateAlertDisposalVisible(context.Context, string, string, domain.AlertDisposal) error
	}); ok && disposal.OperationID != "" {
		return visible.UpdateAlertDisposalVisible(ctx, tenantID, alertID, domainDisposal)
	}
	return a.v2Store.UpdateAlertDisposal(ctx, tenantID, alertID, domainDisposal)
}

func jsonObjectToMap(values domain.JSONObject) map[string]any {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]any, len(values))
	for k, raw := range values {
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			out[k] = decoded
		}
	}
	return out
}

func dimensionMapToAny(values domain.DimensionMap) map[string]any {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]any, len(values))
	for k, v := range values {
		if decoded, err := v.JSONValue(); err == nil {
			out[k] = decoded
		}
	}
	return out
}
