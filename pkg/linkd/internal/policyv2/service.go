// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package policyv2

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"linkd/internal/domain"
)

const (
	// DefaultPageSize 是列表分页查询的默认每页条数。
	DefaultPageSize = 50
	// MaxPageSize 是单页允许拉取的最大策略条数。
	MaxPageSize = 200
)

// Scope 固定策略的租户与策略类型，所有存储键与缓存均按租户隔离。
type Scope struct {
	TenantID string `json:"bk_tenant_id"`
	Kind     Kind   `json:"kind"`
}

// Validate 校验租户与策略类型均合法。
func (s Scope) Validate() error {
	if err := domain.ValidateIdentityPart("bk_tenant_id", s.TenantID, 64); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if !s.Kind.Valid() {
		return fmt.Errorf("%w: invalid policy kind %q", ErrInvalid, s.Kind)
	}
	return nil
}

func tenantPrefix(tenantID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(tenantID)) + ":"
}

func (s Scope) prefix() string {
	return tenantPrefix(s.TenantID) + string(s.Kind) + ":"
}

func (s Scope) recordKey(id string) string {
	return s.prefix() + id
}

func (s Scope) releaseKey(id string, version int64) string {
	return s.recordKey(id) + ":" + strconv.FormatInt(version, 10)
}

func (s Scope) opKey(id, operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return s.recordKey(id) + ":" + hex.EncodeToString(sum[:])
}

// Origin 记录外部管理面（如 KAC）与本次发布对应的来源快照与本地修订号。
type Origin struct {
	System         string `json:"system"`
	PolicyType     string `json:"policy_type"`
	PolicyID       string `json:"policy_id"`
	SnapshotID     string `json:"snapshot_id"`
	SourceRevision int64  `json:"source_revision,omitempty"`
}

func (o *Origin) validate() error {
	if o == nil {
		return nil
	}
	checks := []struct {
		name  string
		value string
		limit int
	}{
		{"origin.system", o.System, 32},
		{"origin.policy_type", o.PolicyType, 64},
		{"origin.policy_id", o.PolicyID, 80},
		{"origin.snapshot_id", o.SnapshotID, 128},
	}
	for _, c := range checks {
		if err := domain.ValidateIdentityPart(c.name, c.value, c.limit); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
	}
	if o.SourceRevision < 0 {
		return fmt.Errorf("%w: origin.source_revision must be >= 0", ErrInvalid)
	}
	return nil
}

func cloneOrigin(o *Origin) *Origin {
	if o == nil {
		return nil
	}
	cp := *o
	return &cp
}

// PublishSpec 是 PUT /api/v2/policies/{kind}/{id} 的 spec 载体，冻结 AST、修改时刻与字段绑定。
type PublishSpec struct {
	Policy         Policy         `json:"policy"`
	UpdatedAt      time.Time      `json:"updated_at"`
	FieldBindings  []FieldBinding `json:"field_bindings"`
	BindingsDigest string         `json:"bindings_digest"`
}

// PublishRequest 是控制面 v2 发布策略的完整请求结构。
type PublishRequest struct {
	SchemaVersion   int         `json:"schema_version"`
	TenantID        string      `json:"bk_tenant_id"`
	Kind            Kind        `json:"kind"`
	ID              string      `json:"id"`
	ExpectedVersion int64       `json:"expected_version"`
	OperationID     string      `json:"operation_id"`
	Origin          *Origin     `json:"origin,omitempty"`
	Spec            PublishSpec `json:"spec"`
}

// DeleteRequest 是控制面 v2 删除策略并生成 Tombstone Release 的请求结构（明确不带 spec）。
type DeleteRequest struct {
	SchemaVersion   int    `json:"schema_version"`
	TenantID        string `json:"bk_tenant_id"`
	Kind            Kind   `json:"kind"`
	ID              string `json:"id"`
	ExpectedVersion int64  `json:"expected_version"`
	OperationID     string `json:"operation_id"`
}

// Release 是不可变冻结的策略发布版本快照（包含常规版本与 deleted=true 的 Tombstone）。
type Release struct {
	SchemaVersion int              `json:"schema_version"`
	TenantID      string           `json:"bk_tenant_id"`
	Kind          Kind             `json:"kind"`
	ID            string           `json:"id"`
	Version       int64            `json:"version"`
	OperationID   string           `json:"operation_id"`
	RequestDigest string           `json:"request_digest"`
	Origin        *Origin          `json:"origin,omitempty"`
	Spec          *PublishSpec     `json:"spec,omitempty"`
	Compiled      *CompiledSummary `json:"compiled,omitempty"`
	Deleted       bool             `json:"deleted"`
	CreatedAt     time.Time        `json:"created_at"`
}

// Record 保存某条策略的最新修订指针与当前已确认发布的版本快照摘要。
// Pending 用于在不可变 Release 落盘前预留版本号，支持崩溃或网络超时后的幂等续办。
type Record struct {
	SchemaVersion int              `json:"schema_version"`
	TenantID      string           `json:"bk_tenant_id"`
	Kind          Kind             `json:"kind"`
	ID            string           `json:"id"`
	Revision      int64            `json:"revision"`
	Published     int64            `json:"published"`
	Origin        *Origin          `json:"origin,omitempty"`
	Spec          *PublishSpec     `json:"spec,omitempty"`
	Compiled      *CompiledSummary `json:"compiled,omitempty"`
	Deleted       bool             `json:"deleted"`
	Pending       *Release         `json:"pending,omitempty"`
	UpdatedAt     time.Time        `json:"updated_at"`
}

// ListResult 返回单页策略记录及下一页游标。
type ListResult struct {
	Items []Record `json:"items"`
	Next  string   `json:"next"`
}

// CatalogSnapshot 表示某租户当前所有生效（已发布且未删除）Release 的热目录视图。
type CatalogSnapshot struct {
	TenantID string    `json:"bk_tenant_id"`
	Digest   string    `json:"digest"`
	Releases []Release `json:"releases"`
}

type opRecord struct {
	OperationID   string    `json:"operation_id"`
	RequestDigest string    `json:"request_digest"`
	Version       int64     `json:"version"`
	Deleted       bool      `json:"deleted"`
	CreatedAt     time.Time `json:"created_at"`
}

// Service 管理五类策略的静态校验、CAS 乐观锁发布、幂等去重、Tombstone 删除与热目录读取。
type Service struct {
	store DocumentStore
	now   func() time.Time
}

// NewService 使用注入的 DocumentStore 构造策略发布服务。
func NewService(store DocumentStore) *Service {
	return &Service{
		store: store,
		now:   func() time.Time { return time.Now().UTC() },
	}
}

// WithClock 允许测试注入确定性时钟。
func (s *Service) WithClock(now func() time.Time) *Service {
	if now != nil {
		s.now = now
	}
	return s
}

// Publish 执行严格校验、幂等去重与 CAS 乐观锁发布，产出不可变 Release。
func (s *Service) Publish(ctx context.Context, req PublishRequest) (Release, error) {
	if err := ctx.Err(); err != nil {
		return Release{}, err
	}
	scope := Scope{TenantID: req.TenantID, Kind: req.Kind}
	if err := validateCommonOpFields(req.SchemaVersion, scope, req.ID, req.ExpectedVersion, req.OperationID); err != nil {
		return Release{}, err
	}
	if err := req.Origin.validate(); err != nil {
		return Release{}, err
	}
	if req.Spec.Policy.Kind != req.Kind {
		return Release{}, fmt.Errorf("%w: spec.policy.kind %q does not match path kind %q", ErrInvalid, req.Spec.Policy.Kind, req.Kind)
	}
	if req.Spec.Policy.Metadata.ID != req.ID {
		return Release{}, fmt.Errorf("%w: spec.policy.metadata.id %q does not match path id %q", ErrInvalid, req.Spec.Policy.Metadata.ID, req.ID)
	}

	compiled, err := Compile(req.Spec.Policy, CompileOptions{
		FieldBindings:         req.Spec.FieldBindings,
		BindingsDigest:        req.Spec.BindingsDigest,
		RequireFieldBindings:  len(req.Spec.FieldBindings) > 0,
		RequireBindingsDigest: len(req.Spec.FieldBindings) > 0,
	})
	if err != nil {
		return Release{}, err
	}

	specCopy := req.Spec
	specCopy.Policy = compiled.Policy
	if specCopy.BindingsDigest == "" {
		specCopy.BindingsDigest = compiled.BindingsDigest
	}
	if specCopy.UpdatedAt.IsZero() {
		specCopy.UpdatedAt = s.now().UTC()
	} else {
		specCopy.UpdatedAt = specCopy.UpdatedAt.UTC()
	}

	digest, err := computePublishRequestDigest(req.SchemaVersion, scope, req.ID, req.ExpectedVersion, req.Origin, &specCopy, false)
	if err != nil {
		return Release{}, err
	}
	summaryCopy := compiled.Summary

	return s.commitMutation(ctx, scope, req.ID, req.ExpectedVersion, req.OperationID, digest, cloneOrigin(req.Origin), &specCopy, &summaryCopy, false)
}

// Delete 执行 CAS 乐观锁删除，生成 deleted=true 的不可变 Tombstone Release。
// 不允许为从未发布的策略创建活动版本。
func (s *Service) Delete(ctx context.Context, req DeleteRequest) (Release, error) {
	if err := ctx.Err(); err != nil {
		return Release{}, err
	}
	scope := Scope{TenantID: req.TenantID, Kind: req.Kind}
	if err := validateCommonOpFields(req.SchemaVersion, scope, req.ID, req.ExpectedVersion, req.OperationID); err != nil {
		return Release{}, err
	}
	if req.ExpectedVersion < 1 {
		return Release{}, fmt.Errorf("%w: delete requires expected_version >= 1", ErrInvalid)
	}
	digest, err := computePublishRequestDigest(req.SchemaVersion, scope, req.ID, req.ExpectedVersion, nil, nil, true)
	if err != nil {
		return Release{}, err
	}
	return s.commitMutation(ctx, scope, req.ID, req.ExpectedVersion, req.OperationID, digest, nil, nil, nil, true)
}

// commitMutation 实现三步持久化：记录 op -> 预留 Record.Pending -> 落盘不可变 Release -> 推进 Record.Published。
// 任意中间失败后使用相同 operation_id 与等价请求重试均安全幂等。
func (s *Service) commitMutation(
	ctx context.Context,
	scope Scope,
	id string,
	expectedVersion int64,
	operationID string,
	requestDigest string,
	origin *Origin,
	spec *PublishSpec,
	compiled *CompiledSummary,
	deleted bool,
) (Release, error) {
	opKey := scope.opKey(id, operationID)

	// 1. 先检查幂等操作表：若 operation_id 已存在则核对请求摘要，防止复用 operation_id 篡改载荷。
	if existingOp, ok, err := s.getOp(ctx, opKey); err != nil {
		return Release{}, err
	} else if ok {
		if existingOp.RequestDigest != requestDigest {
			return Release{}, fmt.Errorf("%w: operation_id %q already used with different payload", ErrConflict, operationID)
		}
		return s.completeIdempotentOp(ctx, scope, id, existingOp)
	}

	// 2. 读取当前 Record 并校验 expected_version CAS 前置条件。
	recKey := scope.recordKey(id)
	rec, casToken, exists, err := s.getRecordWithToken(ctx, recKey)
	if err != nil {
		return Release{}, err
	}
	if !exists {
		if deleted {
			return Release{}, ErrNotFound
		}
		if expectedVersion != 0 {
			return Release{}, fmt.Errorf("%w: expected version %d but record does not exist", ErrConflict, expectedVersion)
		}
	} else {
		// 若已有未完成 Pending，先检查是否为同一次操作；否则尝试推进旧 Pending 再比对版本。
		if rec.Pending != nil {
			if rec.Pending.OperationID == operationID {
				if rec.Pending.RequestDigest != requestDigest {
					return Release{}, fmt.Errorf("%w: pending operation_id %q digest mismatch", ErrConflict, operationID)
				}
				return s.finishPending(ctx, scope, id, rec, casToken)
			}
			if _, finishErr := s.finishPending(ctx, scope, id, rec, casToken); finishErr != nil {
				return Release{}, finishErr
			}
			rec, casToken, exists, err = s.getRecordWithToken(ctx, recKey)
			if err != nil {
				return Release{}, err
			}
		}
		if !exists || rec.Revision != expectedVersion {
			return Release{}, fmt.Errorf("%w: expected version %d, current revision %d", ErrConflict, expectedVersion, rec.Revision)
		}
	}

	nextVersion := expectedVersion + 1
	createdAt := s.now().UTC()
	if spec != nil && !spec.UpdatedAt.IsZero() && createdAt.IsZero() {
		createdAt = spec.UpdatedAt.UTC()
	}

	// 3. 写入幂等操作记录（create-only）。并发同 operation_id 竞争时重新读取并核对摘要。
	op := opRecord{
		OperationID:   operationID,
		RequestDigest: requestDigest,
		Version:       nextVersion,
		Deleted:       deleted,
		CreatedAt:     createdAt,
	}
	opBytes, err := json.Marshal(op)
	if err != nil {
		return Release{}, err
	}
	if err := s.store.Put(ctx, CollectionOps, opKey, "", opBytes); err != nil {
		if errors.Is(err, ErrConflict) {
			existingOp, ok, gerr := s.getOp(ctx, opKey)
			if gerr != nil {
				return Release{}, gerr
			}
			if !ok || existingOp.RequestDigest != requestDigest {
				return Release{}, fmt.Errorf("%w: concurrent operation_id conflict", ErrConflict)
			}
			return s.completeIdempotentOp(ctx, scope, id, existingOp)
		}
		return Release{}, err
	}

	rel := Release{
		SchemaVersion: SchemaVersion,
		TenantID:      scope.TenantID,
		Kind:          scope.Kind,
		ID:            id,
		Version:       nextVersion,
		OperationID:   operationID,
		RequestDigest: requestDigest,
		Origin:        cloneOrigin(origin),
		Spec:          spec,
		Compiled:      compiled,
		Deleted:       deleted,
		CreatedAt:     createdAt,
	}

	// 4. 在 Record 上通过 CAS 预留 nextVersion 与 Pending，避免并发写推进同一版本。
	nextRec := rec
	if !exists {
		nextRec = Record{
			SchemaVersion: SchemaVersion,
			TenantID:      scope.TenantID,
			Kind:          scope.Kind,
			ID:            id,
		}
	}
	nextRec.Revision = nextVersion
	nextRec.Pending = &rel
	nextRec.UpdatedAt = createdAt

	recBytes, err := json.Marshal(nextRec)
	if err != nil {
		return Release{}, err
	}
	if err := s.store.Put(ctx, CollectionRecords, recKey, casToken, recBytes); err != nil {
		return Release{}, err
	}

	// 重新获取更新后的 CAS token 并完成 Release 落盘与 Published 推进。
	updatedRec, newToken, ok, err := s.getRecordWithToken(ctx, recKey)
	if err != nil {
		return Release{}, err
	}
	if !ok {
		return Release{}, ErrNotFound
	}
	return s.finishPending(ctx, scope, id, updatedRec, newToken)
}

func (s *Service) completeIdempotentOp(ctx context.Context, scope Scope, id string, op opRecord) (Release, error) {
	// 优先读取已落盘的不可变 Release。
	rel, err := s.GetRelease(ctx, scope, id, op.Version)
	if err == nil {
		// 若 Record 仍停留在 Pending，顺带推进 Published。
		rec, token, ok, gerr := s.getRecordWithToken(ctx, scope.recordKey(id))
		if gerr == nil && ok && rec.Pending != nil && rec.Pending.Version == op.Version {
			_, _ = s.finishPending(ctx, scope, id, rec, token)
		}
		return rel, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return Release{}, err
	}
	rec, token, ok, gerr := s.getRecordWithToken(ctx, scope.recordKey(id))
	if gerr != nil {
		return Release{}, gerr
	}
	if ok && rec.Pending != nil && rec.Pending.OperationID == op.OperationID {
		return s.finishPending(ctx, scope, id, rec, token)
	}
	return Release{}, fmt.Errorf("%w: idempotent operation %q version %d not finalized", ErrConflict, op.OperationID, op.Version)
}

func (s *Service) finishPending(ctx context.Context, scope Scope, id string, rec Record, casToken string) (Release, error) {
	if rec.Pending == nil {
		return s.GetRelease(ctx, scope, id, rec.Published)
	}
	rel := *rec.Pending
	relKey := scope.releaseKey(id, rel.Version)
	relBytes, err := json.Marshal(rel)
	if err != nil {
		return Release{}, err
	}
	if err := s.store.Put(ctx, CollectionReleases, relKey, "", relBytes); err != nil && !errors.Is(err, ErrConflict) {
		return Release{}, err
	}
	// 若 Release 已由其他并发重试创建，则以已持久化的不可变 Release 为准核对摘要。
	persisted, err := s.GetRelease(ctx, scope, id, rel.Version)
	if err != nil {
		return Release{}, err
	}
	if persisted.RequestDigest != rel.RequestDigest {
		return Release{}, fmt.Errorf("%w: immutable release version %d digest mismatch", ErrConflict, rel.Version)
	}

	finalRec := rec
	finalRec.Published = persisted.Version
	finalRec.Origin = cloneOrigin(persisted.Origin)
	finalRec.Spec = persisted.Spec
	finalRec.Compiled = persisted.Compiled
	finalRec.Deleted = persisted.Deleted
	finalRec.Pending = nil
	finalRec.UpdatedAt = persisted.CreatedAt

	finalBytes, err := json.Marshal(finalRec)
	if err != nil {
		return Release{}, err
	}
	if err := s.store.Put(ctx, CollectionRecords, scope.recordKey(id), casToken, finalBytes); err != nil {
		if errors.Is(err, ErrConflict) {
			// 若已被并发重试推进至同一或更高发布版本，不可变 Release 已安全落盘，直接返回。
			return persisted, nil
		}
		return Release{}, err
	}
	return persisted, nil
}

// Get 读取策略最新 Record（含 revision、published、pending）。
func (s *Service) Get(ctx context.Context, scope Scope, id string) (Record, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	if err := scope.Validate(); err != nil {
		return Record{}, err
	}
	if err := domain.ValidateIdentityPart("policy id", id, 80); err != nil {
		return Record{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	rec, _, exists, err := s.getRecordWithToken(ctx, scope.recordKey(id))
	if err != nil {
		return Record{}, err
	}
	if !exists {
		return Record{}, ErrNotFound
	}
	return rec, nil
}

// GetRelease 精确读取指定版本的不可变 Release 快照。
func (s *Service) GetRelease(ctx context.Context, scope Scope, id string, version int64) (Release, error) {
	if err := ctx.Err(); err != nil {
		return Release{}, err
	}
	if err := scope.Validate(); err != nil {
		return Release{}, err
	}
	if err := domain.ValidateIdentityPart("policy id", id, 80); err != nil {
		return Release{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if version < 1 {
		return Release{}, fmt.Errorf("%w: version must be >= 1", ErrInvalid)
	}
	raw, _, err := s.store.Get(ctx, CollectionReleases, scope.releaseKey(id, version))
	if err != nil {
		return Release{}, err
	}
	var rel Release
	if err := json.Unmarshal(raw, &rel); err != nil {
		return Release{}, fmt.Errorf("decode release: %w", err)
	}
	if rel.TenantID != scope.TenantID || rel.Kind != scope.Kind || rel.ID != id || rel.Version != version {
		return Release{}, fmt.Errorf("%w: release identity mismatch", ErrAccess)
	}
	return rel, nil
}

// List 按租户（及可选策略 kind）执行游标分页查询。
// 当 scope.Kind 非空时游标为 policy id；当 scope.Kind 为空时游标为 "<kind>:<id>"。
func (s *Service) List(ctx context.Context, scope Scope, after string, limit int) (ListResult, error) {
	if err := ctx.Err(); err != nil {
		return ListResult{}, err
	}
	if err := domain.ValidateIdentityPart("bk_tenant_id", scope.TenantID, 64); err != nil {
		return ListResult{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if scope.Kind != "" && !scope.Kind.Valid() {
		return ListResult{}, fmt.Errorf("%w: invalid policy kind %q", ErrInvalid, scope.Kind)
	}
	if limit == 0 {
		limit = DefaultPageSize
	}
	if limit < 1 || limit > MaxPageSize {
		return ListResult{}, fmt.Errorf("%w: limit must be 1..%d", ErrInvalid, MaxPageSize)
	}

	var prefix, afterKey string
	if scope.Kind != "" {
		prefix = scope.prefix()
		if after != "" {
			afterKey = prefix + after
		}
	} else {
		prefix = tenantPrefix(scope.TenantID)
		if after != "" {
			afterKey = prefix + after
		}
	}

	rawItems, err := s.store.List(ctx, CollectionRecords, prefix, afterKey, limit)
	if err != nil {
		return ListResult{}, err
	}
	items := make([]Record, 0, len(rawItems))
	for _, raw := range rawItems {
		var rec Record
		if err := json.Unmarshal(raw, &rec); err != nil {
			return ListResult{}, fmt.Errorf("decode record: %w", err)
		}
		if rec.TenantID != scope.TenantID {
			continue
		}
		if scope.Kind != "" && rec.Kind != scope.Kind {
			continue
		}
		items = append(items, rec)
	}
	next := ""
	if len(rawItems) == limit && len(items) > 0 {
		last := items[len(items)-1]
		if scope.Kind != "" {
			next = last.ID
		} else {
			next = string(last.Kind) + ":" + last.ID
		}
	}
	return ListResult{Items: items, Next: next}, nil
}

// ListActiveReleases 拉取指定租户全部已发布且未删除的生效 Release 热目录，供 Lifecycle / Handle Worker 消费。
func (s *Service) ListActiveReleases(ctx context.Context, tenantID string, kinds ...Kind) (CatalogSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return CatalogSnapshot{}, err
	}
	if err := domain.ValidateIdentityPart("bk_tenant_id", tenantID, 64); err != nil {
		return CatalogSnapshot{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	targetKinds := kinds
	if len(targetKinds) == 0 {
		targetKinds = AllKinds()
	} else {
		for _, k := range targetKinds {
			if !k.Valid() {
				return CatalogSnapshot{}, fmt.Errorf("%w: invalid policy kind %q", ErrInvalid, k)
			}
		}
	}

	releases := make([]Release, 0)
	for _, k := range targetKinds {
		scope := Scope{TenantID: tenantID, Kind: k}
		after := ""
		for {
			page, err := s.List(ctx, scope, after, MaxPageSize)
			if err != nil {
				return CatalogSnapshot{}, err
			}
			for _, rec := range page.Items {
				if rec.Published < 1 || rec.Deleted {
					continue
				}
				rel, err := s.GetRelease(ctx, scope, rec.ID, rec.Published)
				if err != nil {
					return CatalogSnapshot{}, err
				}
				if rel.Deleted {
					continue
				}
				releases = append(releases, rel)
			}
			if page.Next == "" {
				break
			}
			after = page.Next
		}
	}

	// 按 (kind, id) 稳定排序，生成确定性热目录摘要供 Worker 增量检测变化。
	slices.SortFunc(releases, func(a, b Release) int {
		if a.Kind != b.Kind {
			return strings.Compare(string(a.Kind), string(b.Kind))
		}
		return strings.Compare(a.ID, b.ID)
	})
	digest := computeCatalogDigest(tenantID, releases)
	return CatalogSnapshot{
		TenantID: tenantID,
		Digest:   digest,
		Releases: releases,
	}, nil
}

func (s *Service) getRecordWithToken(ctx context.Context, key string) (Record, string, bool, error) {
	raw, token, err := s.store.Get(ctx, CollectionRecords, key)
	if errors.Is(err, ErrNotFound) {
		return Record{}, "", false, nil
	}
	if err != nil {
		return Record{}, "", false, err
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Record{}, "", false, fmt.Errorf("decode record: %w", err)
	}
	return rec, token, true, nil
}

func (s *Service) getOp(ctx context.Context, key string) (opRecord, bool, error) {
	raw, _, err := s.store.Get(ctx, CollectionOps, key)
	if errors.Is(err, ErrNotFound) {
		return opRecord{}, false, nil
	}
	if err != nil {
		return opRecord{}, false, err
	}
	var op opRecord
	if err := json.Unmarshal(raw, &op); err != nil {
		return opRecord{}, false, fmt.Errorf("decode operation: %w", err)
	}
	return op, true, nil
}

func validateCommonOpFields(schemaVersion int, scope Scope, id string, expected int64, operationID string) error {
	if schemaVersion != SchemaVersion {
		return fmt.Errorf("%w: schema_version must be %d, got %d", ErrInvalid, SchemaVersion, schemaVersion)
	}
	if err := scope.Validate(); err != nil {
		return err
	}
	if err := domain.ValidateIdentityPart("policy id", id, 80); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if expected < 0 || expected >= 1<<53 {
		return fmt.Errorf("%w: invalid expected_version %d", ErrInvalid, expected)
	}
	if err := domain.ValidateIdentityPart("operation_id", operationID, 128); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

func computePublishRequestDigest(
	schemaVersion int,
	scope Scope,
	id string,
	expected int64,
	origin *Origin,
	spec *PublishSpec,
	deleted bool,
) (string, error) {
	payload := map[string]any{
		"schema_version":   schemaVersion,
		"bk_tenant_id":     scope.TenantID,
		"kind":             scope.Kind,
		"id":               id,
		"expected_version": expected,
		"origin":           origin,
		"spec":             spec,
		"deleted":          deleted,
	}
	raw, err := marshalCanonicalJSON(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func computeCatalogDigest(tenantID string, releases []Release) string {
	items := make([]map[string]any, 0, len(releases))
	for _, r := range releases {
		items = append(items, map[string]any{
			"kind":           r.Kind,
			"id":             r.ID,
			"version":        r.Version,
			"request_digest": r.RequestDigest,
		})
	}
	raw, _ := marshalCanonicalJSON(map[string]any{
		"bk_tenant_id": tenantID,
		"releases":     items,
	})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}
