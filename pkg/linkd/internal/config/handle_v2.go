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
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	// ActionExecutorProviderKAC 表示本期外部原子动作执行由 KAC 承接。
	ActionExecutorProviderKAC = "kac"
	// ActionExecutorProviderAtomicService 表示后续独立原子动作执行服务。
	ActionExecutorProviderAtomicService = "atomic_service"

	defaultHandleStream                      = "linkd:handle:triggers"
	defaultHandleGroup                       = "linkd-handle"
	defaultHandleConsumerPrefix              = "linkd-handle"
	defaultHandleQueueConcurrency            = 32
	defaultHandleQueueReadBlockMilliseconds  = 1000
	defaultHandleQueueBatchSize              = 32
	defaultHandleQueueClaimMinIdleSeconds    = 300
	defaultHandleUpgradeIntervalSeconds      = 15
	defaultHandleReminderIntervalSeconds     = 15
	defaultHandleHealingPollIntervalSeconds  = 15
	defaultHandleTicketPollIntervalSeconds   = 30
	defaultHandleNotifyConcurrency           = 32
	defaultHandleAssetsTimeoutSeconds        = 10
	defaultHandleActionExecutorTimeoutSecond = 15
	defaultHandleActionExecutorMaxRespBytes  = 1 << 20
	maxHandleActionExecutorMaxRespBytes      = 64 << 20
	defaultConvergenceBatchSize              = 128
	defaultConvergenceConcurrency            = 8
)

// HandleConfig 定义 Linkd 2.0 独立告警处理进程（linkd run handle）的静态启动配置。
type HandleConfig struct {
	// Enabled 控制 handle 进程配置是否启用，省略时默认为 true。
	Enabled        *bool                      `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	OwnershipMode  string                     `yaml:"ownership_mode,omitempty" json:"ownership_mode,omitempty"`
	Database       HandleDatabaseConfig       `yaml:"database" json:"database"`
	Queue          HandleQueueConfig          `yaml:"queue" json:"queue"`
	Workers        HandleWorkersConfig        `yaml:"workers" json:"workers"`
	Assets         HandleAssetsConfig         `yaml:"assets" json:"assets"`
	ActionExecutor HandleActionExecutorConfig `yaml:"action_executor" json:"action_executor"`
}

// HandleDatabaseConfig 定义 handle 进程处置执行记录与运行库连接配置。
type HandleDatabaseConfig struct {
	// Driver 支持 mysql 与 dm，留空默认回退为 mysql。
	Driver string `yaml:"driver,omitempty" json:"driver,omitempty"`
	// DSN 由本地配置或环境变量注入，Redacted 时必须脱敏，禁止写入日志或展示接口。
	DSN string `yaml:"dsn" json:"-"`
}

// HandleQueueConfig 定义消费 Lifecycle 处置触发的 Redis Stream 参数与并发预算。
type HandleQueueConfig struct {
	Stream                string `yaml:"stream" json:"stream"`
	Group                 string `yaml:"group" json:"group"`
	ConsumerPrefix        string `yaml:"consumer_prefix" json:"consumer_prefix"`
	Concurrency           int    `yaml:"concurrency" json:"concurrency"`
	ReadBlockMilliseconds int    `yaml:"read_block_milliseconds,omitempty" json:"read_block_milliseconds,omitempty"`
	BatchSize             int    `yaml:"batch_size,omitempty" json:"batch_size,omitempty"`
	ClaimMinIdleSeconds   int    `yaml:"claim_min_idle_seconds,omitempty" json:"claim_min_idle_seconds,omitempty"`
}

// HandleWorkersConfig 定义五类异步后台 Worker 的轮询间隔与通知并发预算。
type HandleWorkersConfig struct {
	UpgradeIntervalSeconds     int `yaml:"upgrade_interval_seconds" json:"upgrade_interval_seconds"`
	ReminderIntervalSeconds    int `yaml:"reminder_interval_seconds" json:"reminder_interval_seconds"`
	HealingPollIntervalSeconds int `yaml:"healing_poll_interval_seconds" json:"healing_poll_interval_seconds"`
	TicketPollIntervalSeconds  int `yaml:"ticket_poll_interval_seconds" json:"ticket_poll_interval_seconds"`
	NotifyConcurrency          int `yaml:"notify_concurrency" json:"notify_concurrency"`
}

// HandleAssetsConfig 定义 handle 读取值班组、人员、组织、共享日历等只读资产的远程接口配置。
type HandleAssetsConfig struct {
	BaseURL        string    `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	TimeoutSeconds int       `yaml:"timeout_seconds" json:"timeout_seconds"`
	JWT            JWTConfig `yaml:"jwt,omitempty" json:"jwt,omitempty"`
}

// HandleActionExecutorConfig 定义外部原子动作执行器（工单/自愈/辅助分析）的对接配置。
type HandleActionExecutorConfig struct {
	// Provider 取值为 kac 或 atomic_service，留空默认 kac。
	Provider         string    `yaml:"provider,omitempty" json:"provider,omitempty"`
	Endpoint         string    `yaml:"endpoint,omitempty" json:"endpoint,omitempty"`
	TimeoutSeconds   int       `yaml:"timeout_seconds" json:"timeout_seconds"`
	MaxResponseBytes int64     `yaml:"max_response_bytes" json:"max_response_bytes"`
	JWT              JWTConfig `yaml:"jwt,omitempty" json:"jwt,omitempty"`
}

// ConvergenceControlConfig 定义 Linkd 2.0 控制面收敛巡检与收尾批处理的预算参数。
type ConvergenceControlConfig struct {
	BatchSize   int `yaml:"batch_size" json:"batch_size"`
	Concurrency int `yaml:"concurrency" json:"concurrency"`
}

// DefaultHandleConfig 返回补齐所有默认值的 HandleConfig。
func DefaultHandleConfig() HandleConfig {
	return (HandleConfig{}).WithDefaults()
}

// IsEnabled 报告 handle 配置是否启用；省略 enabled 字段时默认为 true。
func (c HandleConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// WithDefaults 返回补齐默认值且不共享指针状态的 HandleConfig 副本。
func (c HandleConfig) WithDefaults() HandleConfig {
	enabled := c.IsEnabled()
	c.Enabled = &enabled
	c.Database = c.Database.WithDefaults()
	c.Queue = c.Queue.WithDefaults()
	c.Workers = c.Workers.WithDefaults()
	c.Assets = c.Assets.WithDefaults()
	c.ActionExecutor = c.ActionExecutor.WithDefaults()
	return c
}

// Validate 校验 HandleConfig 及其所有子段配置。
// 当 enabled=false 时仅校验各子段数值与枚举边界，不强制要求数据库 DSN 与远程地址非空。
func (c HandleConfig) Validate() error {
	c = c.WithDefaults()
	switch c.OwnershipMode {
	case "", "kac_only", "linkd_only", "dual":
	default:
		return fmt.Errorf("handle.ownership_mode: unsupported mode %q", c.OwnershipMode)
	}
	if err := c.Database.validate(c.IsEnabled()); err != nil {
		return fmt.Errorf("handle.database: %w", err)
	}
	if err := c.Queue.Validate(); err != nil {
		return fmt.Errorf("handle.queue: %w", err)
	}
	if err := c.Workers.Validate(); err != nil {
		return fmt.Errorf("handle.workers: %w", err)
	}
	if err := c.Assets.Validate(); err != nil {
		return fmt.Errorf("handle.assets: %w", err)
	}
	if err := c.ActionExecutor.Validate(); err != nil {
		return fmt.Errorf("handle.action_executor: %w", err)
	}
	return nil
}

// Redacted 返回隐藏数据库 DSN 与 JWT 密钥的安全副本。
func (c HandleConfig) Redacted() HandleConfig {
	redacted := c.WithDefaults()
	redacted.Database = redacted.Database.Redacted()
	redacted.Assets = redacted.Assets.Redacted()
	redacted.ActionExecutor = redacted.ActionExecutor.Redacted()
	return redacted
}

// EffectiveDriver 返回归一化后的数据库驱动名称，留空默认 mysql。
func (c HandleDatabaseConfig) EffectiveDriver() string {
	driver := strings.ToLower(strings.TrimSpace(c.Driver))
	if driver == "" {
		return DatabaseDriverMySQL
	}
	return driver
}

// WithDefaults 归一化数据库驱动名。
func (c HandleDatabaseConfig) WithDefaults() HandleDatabaseConfig {
	c.Driver = c.EffectiveDriver()
	c.DSN = strings.TrimSpace(c.DSN)
	return c
}

// Validate 校验数据库驱动和连接串；独立调用时要求 DSN 非空。
func (c HandleDatabaseConfig) Validate() error {
	return c.validate(true)
}

func (c HandleDatabaseConfig) validate(requireDSN bool) error {
	c = c.WithDefaults()
	switch c.Driver {
	case DatabaseDriverMySQL, DatabaseDriverDM:
	default:
		return fmt.Errorf("unsupported driver %q (expected %q or %q)", c.Driver, DatabaseDriverMySQL, DatabaseDriverDM)
	}
	if requireDSN && c.DSN == "" {
		return fmt.Errorf("dsn is required")
	}
	if strings.ContainsAny(c.DSN, "\r\n\x00") {
		return fmt.Errorf("dsn contains unsupported control characters")
	}
	return nil
}

// Redacted 返回脱敏后的数据库配置副本。
func (c HandleDatabaseConfig) Redacted() HandleDatabaseConfig {
	c = c.WithDefaults()
	if c.DSN != "" {
		c.DSN = redactedSecret
	}
	return c
}

// WithDefaults 补齐 Redis Stream 消费参数默认值。
func (c HandleQueueConfig) WithDefaults() HandleQueueConfig {
	if strings.TrimSpace(c.Stream) == "" {
		c.Stream = defaultHandleStream
	}
	if strings.TrimSpace(c.Group) == "" {
		c.Group = defaultHandleGroup
	}
	if strings.TrimSpace(c.ConsumerPrefix) == "" {
		c.ConsumerPrefix = defaultHandleConsumerPrefix
	}
	if c.Concurrency == 0 {
		c.Concurrency = defaultHandleQueueConcurrency
	}
	if c.ReadBlockMilliseconds == 0 {
		c.ReadBlockMilliseconds = defaultHandleQueueReadBlockMilliseconds
	}
	if c.BatchSize == 0 {
		c.BatchSize = defaultHandleQueueBatchSize
	}
	if c.ClaimMinIdleSeconds == 0 {
		c.ClaimMinIdleSeconds = defaultHandleQueueClaimMinIdleSeconds
	}
	return c
}

// Validate 校验 Stream 名称、消费组与并发预算。
func (c HandleQueueConfig) Validate() error {
	c = c.WithDefaults()
	if strings.TrimSpace(c.Stream) == "" || strings.ContainsAny(c.Stream, " \t\r\n") {
		return fmt.Errorf("stream must not be empty or contain whitespace")
	}
	if strings.TrimSpace(c.Group) == "" || strings.ContainsAny(c.Group, " \t\r\n") {
		return fmt.Errorf("group must not be empty or contain whitespace")
	}
	if strings.TrimSpace(c.ConsumerPrefix) == "" || strings.ContainsAny(c.ConsumerPrefix, " \t\r\n") {
		return fmt.Errorf("consumer_prefix must not be empty or contain whitespace")
	}
	if c.Concurrency < 1 || c.Concurrency > 1024 {
		return fmt.Errorf("concurrency must be between 1 and 1024")
	}
	if c.ReadBlockMilliseconds < 10 || c.ReadBlockMilliseconds > 60000 {
		return fmt.Errorf("read_block_milliseconds must be between 10 and 60000")
	}
	if c.BatchSize < 1 || c.BatchSize > 1024 {
		return fmt.Errorf("batch_size must be between 1 and 1024")
	}
	if c.ClaimMinIdleSeconds < 5 || c.ClaimMinIdleSeconds > 86400 {
		return fmt.Errorf("claim_min_idle_seconds must be between 5 and 86400")
	}
	return nil
}

// ReadBlock 返回 XREADGROUP 阻塞读取时长。
func (c HandleQueueConfig) ReadBlock() time.Duration {
	return time.Duration(c.WithDefaults().ReadBlockMilliseconds) * time.Millisecond
}

// ClaimMinIdle 返回 PEL 空闲消息接管阈值。
func (c HandleQueueConfig) ClaimMinIdle() time.Duration {
	return time.Duration(c.WithDefaults().ClaimMinIdleSeconds) * time.Second
}

// WithDefaults 补齐五类异步 Worker 的默认轮询间隔与通知并发。
func (c HandleWorkersConfig) WithDefaults() HandleWorkersConfig {
	if c.UpgradeIntervalSeconds == 0 {
		c.UpgradeIntervalSeconds = defaultHandleUpgradeIntervalSeconds
	}
	if c.ReminderIntervalSeconds == 0 {
		c.ReminderIntervalSeconds = defaultHandleReminderIntervalSeconds
	}
	if c.HealingPollIntervalSeconds == 0 {
		c.HealingPollIntervalSeconds = defaultHandleHealingPollIntervalSeconds
	}
	if c.TicketPollIntervalSeconds == 0 {
		c.TicketPollIntervalSeconds = defaultHandleTicketPollIntervalSeconds
	}
	if c.NotifyConcurrency == 0 {
		c.NotifyConcurrency = defaultHandleNotifyConcurrency
	}
	return c
}

// Validate 校验后台 Worker 轮询周期与并发预算边界。
func (c HandleWorkersConfig) Validate() error {
	c = c.WithDefaults()
	for name, value := range map[string]int{
		"upgrade_interval_seconds":      c.UpgradeIntervalSeconds,
		"reminder_interval_seconds":     c.ReminderIntervalSeconds,
		"healing_poll_interval_seconds": c.HealingPollIntervalSeconds,
		"ticket_poll_interval_seconds":  c.TicketPollIntervalSeconds,
	} {
		if value < 1 || value > 3600 {
			return fmt.Errorf("%s must be between 1 and 3600", name)
		}
	}
	if c.NotifyConcurrency < 1 || c.NotifyConcurrency > 1024 {
		return fmt.Errorf("notify_concurrency must be between 1 and 1024")
	}
	return nil
}

// UpgradeInterval 返回升级 Worker 轮询周期。
func (c HandleWorkersConfig) UpgradeInterval() time.Duration {
	return time.Duration(c.WithDefaults().UpgradeIntervalSeconds) * time.Second
}

// ReminderInterval 返回提醒 Worker 轮询周期。
func (c HandleWorkersConfig) ReminderInterval() time.Duration {
	return time.Duration(c.WithDefaults().ReminderIntervalSeconds) * time.Second
}

// HealingPollInterval 返回自愈状态轮询周期。
func (c HandleWorkersConfig) HealingPollInterval() time.Duration {
	return time.Duration(c.WithDefaults().HealingPollIntervalSeconds) * time.Second
}

// TicketPollInterval 返回工单状态轮询周期。
func (c HandleWorkersConfig) TicketPollInterval() time.Duration {
	return time.Duration(c.WithDefaults().TicketPollIntervalSeconds) * time.Second
}

// WithDefaults 补齐只读资产服务的默认超时与默认 JWT 用户名。
func (c HandleAssetsConfig) WithDefaults() HandleAssetsConfig {
	c.BaseURL = strings.TrimSpace(c.BaseURL)
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultHandleAssetsTimeoutSeconds
	}
	if strings.TrimSpace(c.JWT.Username) == "" {
		c.JWT.Username = "admin"
	}
	return c
}

// Validate 校验只读资产服务地址与超时边界。
func (c HandleAssetsConfig) Validate() error {
	c = c.WithDefaults()
	if c.BaseURL != "" {
		if err := validateHTTPURL(c.BaseURL); err != nil {
			return fmt.Errorf("base_url: %w", err)
		}
	}
	if c.TimeoutSeconds < 1 || c.TimeoutSeconds > 300 {
		return fmt.Errorf("timeout_seconds must be between 1 and 300")
	}
	if strings.TrimSpace(c.JWT.Username) == "" {
		return fmt.Errorf("jwt.username must not be blank")
	}
	return nil
}

// Timeout 返回只读资产接口请求超时。
func (c HandleAssetsConfig) Timeout() time.Duration {
	return time.Duration(c.WithDefaults().TimeoutSeconds) * time.Second
}

// Redacted 返回隐藏 JWT 密钥的副本。
func (c HandleAssetsConfig) Redacted() HandleAssetsConfig {
	c = c.WithDefaults()
	if c.JWT.SecretKey != "" {
		c.JWT.SecretKey = redactedSecret
	}
	return c
}

// EffectiveProvider 返回归一化后的外部原子动作执行器类型，留空默认 kac。
func (c HandleActionExecutorConfig) EffectiveProvider() string {
	provider := strings.ToLower(strings.TrimSpace(c.Provider))
	if provider == "" {
		return ActionExecutorProviderKAC
	}
	return provider
}

// WithDefaults 补齐外部原子动作执行器的默认提供商、超时、响应字节硬上限与 JWT 用户名。
func (c HandleActionExecutorConfig) WithDefaults() HandleActionExecutorConfig {
	c.Provider = c.EffectiveProvider()
	c.Endpoint = strings.TrimSpace(c.Endpoint)
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultHandleActionExecutorTimeoutSecond
	}
	if c.MaxResponseBytes == 0 {
		c.MaxResponseBytes = defaultHandleActionExecutorMaxRespBytes
	}
	if strings.TrimSpace(c.JWT.Username) == "" {
		c.JWT.Username = "admin"
	}
	return c
}

// Validate 校验外部原子动作执行器提供商、地址、超时与响应字节硬上限。
func (c HandleActionExecutorConfig) Validate() error {
	c = c.WithDefaults()
	switch c.Provider {
	case ActionExecutorProviderKAC, ActionExecutorProviderAtomicService:
	default:
		return fmt.Errorf("unsupported provider %q (expected %q or %q)", c.Provider, ActionExecutorProviderKAC, ActionExecutorProviderAtomicService)
	}
	if c.Endpoint != "" {
		if err := validateHTTPURL(c.Endpoint); err != nil {
			return fmt.Errorf("endpoint: %w", err)
		}
	}
	if c.TimeoutSeconds < 1 || c.TimeoutSeconds > 300 {
		return fmt.Errorf("timeout_seconds must be between 1 and 300")
	}
	if c.MaxResponseBytes < 1024 || c.MaxResponseBytes > maxHandleActionExecutorMaxRespBytes {
		return fmt.Errorf("max_response_bytes must be between 1024 and %d", maxHandleActionExecutorMaxRespBytes)
	}
	if strings.TrimSpace(c.JWT.Username) == "" {
		return fmt.Errorf("jwt.username must not be blank")
	}
	return nil
}

// Timeout 返回单次外部原子动作执行的请求超时。
func (c HandleActionExecutorConfig) Timeout() time.Duration {
	return time.Duration(c.WithDefaults().TimeoutSeconds) * time.Second
}

// Redacted 返回隐藏 JWT 密钥的副本。
func (c HandleActionExecutorConfig) Redacted() HandleActionExecutorConfig {
	c = c.WithDefaults()
	if c.JWT.SecretKey != "" {
		c.JWT.SecretKey = redactedSecret
	}
	return c
}

// WithDefaults 返回补齐控制面收敛批大小与并发默认值的配置副本。
func (c ConvergenceControlConfig) WithDefaults() ConvergenceControlConfig {
	if c.BatchSize == 0 {
		c.BatchSize = defaultConvergenceBatchSize
	}
	if c.Concurrency == 0 {
		c.Concurrency = defaultConvergenceConcurrency
	}
	return c
}

// Validate 校验控制面收敛批大小与并发上限。
func (c ConvergenceControlConfig) Validate() error {
	c = c.WithDefaults()
	if c.BatchSize < 1 || c.BatchSize > 10000 {
		return fmt.Errorf("control_plane.convergence.batch_size must be between 1 and 10000")
	}
	if c.Concurrency < 1 || c.Concurrency > 256 {
		return fmt.Errorf("control_plane.convergence.concurrency must be between 1 and 256")
	}
	return nil
}

func validateHTTPURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return fmt.Errorf("must be a valid http or https URL")
	}
	return nil
}
