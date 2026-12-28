package consul

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/goairix/registry"
	registryconsul "github.com/goairix/registry/backend/consul"
	"github.com/google/uuid"
)

// Option 配置选项。
type Option func(*options)

type options struct {
	scheme          string
	token           string
	datacenter      string
	namespace       string
	tag             string
	ttl             time.Duration
	dialTimeout     time.Duration
	waitTime        time.Duration
	refreshInterval time.Duration
	passingOnly     bool
	tlsConfig       *tls.Config

	healthChecker  sdk.HealthChecker
	healthInterval time.Duration
}

func defaultOptions() *options {
	return &options{
		scheme:          "http",
		ttl:             15 * time.Second,
		dialTimeout:     5 * time.Second,
		waitTime:        30 * time.Second,
		refreshInterval: 5 * time.Second,
		passingOnly:     true,
		healthInterval:  5 * time.Second,
	}
}

// WithScheme 设置协议（http 或 https）。
func WithScheme(scheme string) Option {
	return func(o *options) {
		if s := strings.TrimSpace(scheme); s != "" {
			o.scheme = s
		}
	}
}

// WithToken 设置 Consul ACL Token。
func WithToken(token string) Option {
	return func(o *options) { o.token = token }
}

// WithDatacenter 设置 Consul 数据中心。
func WithDatacenter(dc string) Option {
	return func(o *options) { o.datacenter = dc }
}

// WithNamespace 设置 Consul Enterprise 命名空间。
func WithNamespace(ns string) Option {
	return func(o *options) { o.namespace = ns }
}

// WithTag 设置注册与发现使用的服务标签（如 "http"）。
func WithTag(tag string) Option {
	return func(o *options) { o.tag = strings.TrimSpace(tag) }
}

// WithTTL 设置 Consul TTL 健康检查租约周期，默认 15s。
func WithTTL(ttl time.Duration) Option {
	return func(o *options) {
		if ttl > 0 {
			o.ttl = ttl
		}
	}
}

// WithDialTimeout 设置单次请求超时，默认 5s。
func WithDialTimeout(timeout time.Duration) Option {
	return func(o *options) {
		if timeout > 0 {
			o.dialTimeout = timeout
		}
	}
}

// WithWaitTime 设置 Blocking Query 等待时间，默认 30s。
func WithWaitTime(wait time.Duration) Option {
	return func(o *options) {
		if wait > 0 {
			o.waitTime = wait
		}
	}
}

// WithRefreshInterval 设置发现刷新间隔，默认 5s。
func WithRefreshInterval(interval time.Duration) Option {
	return func(o *options) {
		if interval > 0 {
			o.refreshInterval = interval
		}
	}
}

// WithPassingOnly 控制发现侧是否仅接受全部健康检查 passing 的实例，默认 true。
func WithPassingOnly(passingOnly bool) Option {
	return func(o *options) { o.passingOnly = passingOnly }
}

// WithTLS 设置连接 Consul 时的 TLS 配置。
func WithTLS(cfg *tls.Config) Option {
	return func(o *options) {
		if cfg != nil {
			o.tlsConfig = cfg.Clone()
			if o.scheme == "http" {
				o.scheme = "https"
			}
		}
	}
}

// WithHealthChecker 设置业务健康检查函数和检查间隔。
// 探活失败时自动将 Consul TTL 标记为 critical，恢复后重新标记为 passing。
func WithHealthChecker(checker sdk.HealthChecker, interval time.Duration) Option {
	return func(o *options) {
		o.healthChecker = checker
		if interval > 0 {
			o.healthInterval = interval
		}
	}
}

var (
	_ sdk.Registry      = (*Registry)(nil)
	_ sdk.StatusUpdater = (*Registry)(nil)
	_ sdk.Subscriber    = (*Registry)(nil)
)

type instanceKey struct{ name, id string }

type regEntry struct {
	mu     sync.Mutex
	handle registry.Registration
	inst   registry.Instance
}

type watchEntry struct {
	set         *sdk.InstanceSet
	sub         registry.Subscription
	done        chan struct{}
	pinned      bool
	subscribers int
}

// Registry 基于 github.com/goairix/registry/backend/consul 实现 gateway SDK 的服务注册与发现。
type Registry struct {
	backend *registryconsul.Backend
	opts    *options

	mu         sync.RWMutex
	registerMu sync.Mutex
	watchMu    sync.Mutex
	instances  map[instanceKey]*regEntry
	watches    map[string]*watchEntry
	closed     bool
	closeOnce  sync.Once
	closeErr   error
}

// NewRegistry 创建 Consul 服务注册与发现客户端。
func NewRegistry(address string, opts ...Option) (*Registry, error) {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	passingOnly := o.passingOnly
	b, err := registryconsul.New(registryconsul.Config{
		Address:         address,
		Scheme:          o.scheme,
		Token:           o.token,
		Datacenter:      o.datacenter,
		Namespace:       o.namespace,
		Tag:             o.tag,
		PassingOnly:     &passingOnly,
		TTL:             o.ttl,
		Timeout:         o.dialTimeout,
		WaitTime:        o.waitTime,
		RefreshInterval: o.refreshInterval,
		TLS:             o.tlsConfig,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 consul 后端失败: %w", err)
	}
	return &Registry{
		backend:   b,
		opts:      o,
		instances: make(map[instanceKey]*regEntry),
		watches:   make(map[string]*watchEntry),
	}, nil
}

// Register 向 Consul Agent 注册服务实例并启动 TTL 自动续期协程。
func (r *Registry) Register(ctx context.Context, i sdk.ServiceInstance) (sdk.ServiceInstance, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return sdk.ServiceInstance{}, err
	}
	if strings.TrimSpace(i.Name) == "" {
		return sdk.ServiceInstance{}, errors.New("服务名称不能为空")
	}
	if strings.TrimSpace(i.Host) == "" || i.Port <= 0 || i.Port > 65535 {
		return sdk.ServiceInstance{}, errors.New("实例地址或端口无效")
	}
	if i.ID == "" {
		i.ID = uuid.NewString()
	}
	if i.Weight <= 0 {
		i.Weight = 1
	}
	if i.Status == "" {
		i.Status = sdk.StatusUp
	}
	if err := sdk.ValidateStatus(i.Status); err != nil {
		return sdk.ServiceInstance{}, err
	}
	if i.RegisteredAt.IsZero() {
		i.RegisteredAt = time.Now().UTC()
	}

	r.registerMu.Lock()
	defer r.registerMu.Unlock()

	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return sdk.ServiceInstance{}, context.Canceled
	}
	r.mu.RUnlock()

	regInst := registry.Instance{
		Scope:        registry.Scope{Namespace: r.opts.namespace, Protocol: registry.HTTP, Name: i.Name},
		ID:           i.ID,
		Address:      net.JoinHostPort(strings.Trim(i.Host, "[]"), strconv.Itoa(i.Port)),
		HTTPHost:     i.Host,
		Version:      i.Version,
		Status:       i.Status,
		Weight:       i.Weight,
		RegisteredAt: i.RegisteredAt,
		Metadata:     maps.Clone(i.Metadata),
	}
	var regOpts []registry.RegisterOption
	if r.opts.healthChecker != nil {
		regOpts = append(regOpts, registry.WithHealthCheck(r.opts.healthChecker, r.opts.healthInterval))
	}

	handle, err := r.backend.Register(ctx, regInst, regOpts...)
	if err != nil {
		return sdk.ServiceInstance{}, fmt.Errorf("注册 consul 服务失败: %w", err)
	}

	key := instanceKey{i.Name, i.ID}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = handle.Revoke(context.Background())
		return sdk.ServiceInstance{}, context.Canceled
	}
	r.instances[key] = &regEntry{handle: handle, inst: regInst}
	r.mu.Unlock()

	cp := i
	cp.Metadata = maps.Clone(i.Metadata)
	return cp, nil
}

// SetStatus 在保留注册的前提下动态更新实例状态（draining/down 时立即摘流）。
func (r *Registry) SetStatus(ctx context.Context, i sdk.ServiceInstance, status string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if i.ID == "" {
		return errors.New("实例 ID 不能为空")
	}
	if err := sdk.ValidateStatus(status); err != nil {
		return err
	}

	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return context.Canceled
	}
	entry := r.instances[instanceKey{i.Name, i.ID}]
	r.mu.RUnlock()
	if entry == nil {
		return fmt.Errorf("实例 %s/%s 未注册", i.Name, i.ID)
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	updated := entry.inst.Clone()
	updated.Status = status
	if err := entry.handle.Update(ctx, updated); err != nil {
		return fmt.Errorf("更新 consul 实例状态失败: %w", err)
	}
	entry.inst = updated
	return nil
}

// Deregister 停止心跳并从 Consul 注销服务实例。
func (r *Registry) Deregister(ctx context.Context, i sdk.ServiceInstance) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if i.ID == "" {
		return errors.New("实例 ID 不能为空")
	}
	key := instanceKey{i.Name, i.ID}
	r.mu.Lock()
	entry := r.instances[key]
	delete(r.instances, key)
	r.mu.Unlock()
	if entry == nil {
		return nil
	}
	if err := entry.handle.Revoke(ctx); err != nil {
		return fmt.Errorf("注销 consul 服务失败: %w", err)
	}
	return nil
}

// GetInstances 获取指定服务的动态实例集，首次加载后持续同步，断线保留本地缓存。
func (r *Registry) GetInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, error) {
	set, _, err := r.acquireWatch(ctx, serviceName, true)
	return set, err
}

// SubscribeInstances 订阅指定服务的实例变更，调用返回的 release 释放引用。
func (r *Registry) SubscribeInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, func(), error) {
	return r.acquireWatch(ctx, serviceName, false)
}

func (r *Registry) acquireWatch(ctx context.Context, serviceName string, pin bool) (*sdk.InstanceSet, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if serviceName == "" {
		return sdk.NewInstanceSet(nil), func() {}, nil
	}

	r.watchMu.Lock()
	defer r.watchMu.Unlock()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, context.Canceled
	}
	if w := r.watches[serviceName]; w != nil {
		if pin {
			w.pinned = true
			r.mu.Unlock()
			return w.set, nil, nil
		}
		w.subscribers++
		r.mu.Unlock()
		return w.set, r.makeRelease(serviceName, w), nil
	}
	r.mu.Unlock()

	sub, err := r.backend.Subscribe(ctx, registry.Scope{
		Namespace: r.opts.namespace,
		Protocol:  registry.HTTP,
		Name:      serviceName,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("订阅 consul 服务 %q 失败: %w", serviceName, err)
	}

	set := sdk.NewInstanceSet(convertSnapshot(sub.Initial()))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for snap := range sub.Updates() {
			if snap.Err != nil && snap.Instances == nil {
				continue
			}
			set.Update(convertSnapshot(snap))
		}
	}()

	w := &watchEntry{set: set, sub: sub, done: done, pinned: pin}
	if !pin {
		w.subscribers = 1
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		sub.Close()
		<-done
		return nil, nil, context.Canceled
	}
	r.watches[serviceName] = w
	r.mu.Unlock()

	if pin {
		return set, nil, nil
	}
	return set, r.makeRelease(serviceName, w), nil
}

func (r *Registry) makeRelease(serviceName string, w *watchEntry) func() {
	return sync.OnceFunc(func() {
		r.watchMu.Lock()
		defer r.watchMu.Unlock()

		r.mu.Lock()
		w.subscribers--
		shouldClose := w.subscribers == 0 && !w.pinned && r.watches[serviceName] == w
		if shouldClose {
			delete(r.watches, serviceName)
		}
		r.mu.Unlock()

		if shouldClose {
			w.sub.Close()
			<-w.done
		}
	})
}

func convertSnapshot(s registry.Snapshot) []sdk.ServiceInstance {
	result := make([]sdk.ServiceInstance, 0, len(s.Instances))
	for _, v := range s.Instances {
		if v.Status != "" && v.Status != sdk.StatusUp {
			continue
		}
		host, raw, err := net.SplitHostPort(v.Address)
		if err != nil {
			continue
		}
		if v.HTTPHost != "" {
			host = v.HTTPHost
		}
		port, err := strconv.Atoi(raw)
		if err != nil {
			continue
		}
		result = append(result, sdk.ServiceInstance{
			Name:         v.Name,
			ID:           v.ID,
			Host:         host,
			Port:         port,
			Weight:       v.Weight,
			Version:      v.Version,
			Status:       sdk.StatusUp,
			RegisteredAt: v.RegisteredAt,
			Metadata:     maps.Clone(v.Metadata),
		})
	}
	return result
}

// Close 停止所有监听与心跳协程，并注销所有本客户端已注册的实例。
func (r *Registry) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		watches := make([]*watchEntry, 0, len(r.watches))
		for _, w := range r.watches {
			watches = append(watches, w)
		}
		r.watches = nil
		r.instances = nil
		r.mu.Unlock()

		for _, w := range watches {
			w.sub.Close()
			<-w.done
		}
		r.closeErr = r.backend.Close()
	})
	return r.closeErr
}
