package handle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"linkd/internal/config"
	"linkd/internal/domain"
	"linkd/internal/internaltoken"
)

// LifecycleCloseClient sends Handle close commands to the Lifecycle control plane.
type LifecycleCloseClient struct {
	baseURL  string
	username string
	tokens   *internaltoken.Toolkit
	client   http.Client
}

func NewLifecycleCloseClient(cfg config.DispatchConfig) (*LifecycleCloseClient, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	tokens, err := internaltoken.New(cfg.JWT.SecretKey, nil)
	if err != nil {
		return nil, err
	}
	return &LifecycleCloseClient{
		baseURL: strings.TrimRight(cfg.URL, "/"), username: cfg.JWT.Username, tokens: tokens,
		client: http.Client{Timeout: 10 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func (c *LifecycleCloseClient) CloseAlert(ctx context.Context, command CloseAlertCommand) error {
	source := map[string]string{
		"manual_close": "manual", "auto_close": "auto_policy", "ticket_close": "work_order", "heal_close": "self_heal",
	}[command.CloseSource]
	if source == "" || command.EffectiveAt.IsZero() {
		return fmt.Errorf("%w: close source and effective time are required", ErrInvalidInput)
	}
	operator := command.Operator
	if operator == "" && command.OperatorKind == "system" {
		operator = "handle"
	}
	body, err := json.Marshal(map[string]any{
		"bk_tenant_id": command.BKTenantID, "operation_id": command.OperationID,
		"operator_kind": command.OperatorKind, "operator_id": operator, "operation_source": source,
		"reason": command.Reason, "effective_at": command.EffectiveAt.UTC(),
	})
	if err != nil {
		return fmt.Errorf("encode lifecycle close command: %w", err)
	}
	token, err := c.tokens.Sign(c.username)
	if err != nil {
		return err
	}
	endpoint := c.baseURL + "/api/v1/alerts/" + url.PathEscape(command.AlertID) + "/close"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body)) //nolint:gosec // G704: origin comes from validated startup configuration; the alert ID is a single escaped path segment.
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(internaltoken.HeaderName, token)
	resp, err := c.client.Do(req) //nolint:gosec // G704: the origin is fixed by startup configuration and redirects are disabled.
	if err != nil {
		return fmt.Errorf("request lifecycle close: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusConflict:
		return ErrOperationConflict
	default:
		return fmt.Errorf("lifecycle close returned HTTP %d", resp.StatusCode)
	}
	const maxResponse = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(raw) > maxResponse {
		return fmt.Errorf("could not read lifecycle close receipt")
	}
	var receipt struct {
		Alert domain.Alert `json:"alert"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return fmt.Errorf("decode lifecycle close receipt: %w", err)
	}
	alert := receipt.Alert
	if alert.BKTenantID != command.BKTenantID || alert.AlertID != command.AlertID || alert.Status != domain.AlertStatusClosed ||
		alert.EndOperation == nil || alert.EndOperation.ID != command.OperationID {
		return fmt.Errorf("lifecycle close receipt did not confirm the requested operation")
	}
	return nil
}
