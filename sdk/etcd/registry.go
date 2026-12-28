package etcd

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
	registryetcd "github.com/goairix/registry/backend/etcd"
	"github.com/google/uuid"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// Option 配置选项
type Option func(*options)

type options struct {
	prefix      string
	ttl         time.Duration
	dialTimeout time.Duration
	username    string
	password    string
	tlsConfig   *tls.Config

	// 健康检查配置
	healthChecker  sdk.HealthChecker
	healthInterval time.Duration
}

func defaultOptions() *options {
	return &options{
		prefix:         "/services/",
		ttl:            10 * time.Second,
		dialTimeout:    5 * time.Second,
		healthInterval: 5 * time.Second,
	}
}

// WithPrefix 设置 key 前缀，默认 "/services/"
func WithPrefix(prefix string) Option {
	// 旧 SDK 会给显式传入的空前缀追加 "/"；省略选项则使用 "/services/"。
	if prefix == "" {
		prefix = "/"
	}
	return func(o *options) { o.prefix = prefix }
}

// WithTTL 设置租约 TTL，默认 10s
func WithTTL(ttl time.Duration) Option {
	return func(o *options) { o.ttl = ttl }
}

// WithDialTimeout 设置连接超时，默认 5s
func WithDialTimeout(timeout time.Duration) Option {
	return func(o *options) { o.dialTimeout = timeout }
}

// WithAuth 设置 etcd 认证信息
func WithAuth(username, password string) Option {
	return func(o *options) {
		o.username = username
		o.password = password
	}
}

// WithTLS 设置连接 etcd 时的 TLS 配置（用于 HTTPS / mTLS 端点）。
func WithTLS(cfg *tls.Config) Option {
	return func(o *options) {
		if cfg != nil {
			o.tlsConfig = cfg.Clone()
		}
	}
}

// WithHealthChecker 设置健康检查函数和检查间隔
// 当健康检查失败时自动注销实例，恢复后自动重新注册
func WithHealthChecker(checker sdk.HealthChecker, interval time.Duration) Option {
	return func(o *options) {
		o.healthChecker = checker
		if interval > 0 {
			o.healthInterval = interval
		}
	}
}

type backend interface {
	registry.Registrar
	registry.Discovery
	Close() error
}

type instanceKey struct{ name, id string }

// 同一实例的并发操作等待上一次调用返回，其他实例可独立注册。
type registration struct {
	handle   registry.Registration
	baseMu   sync.RWMutex
	base     *registry.Instance // 最近确认提交或外部观察到的注册基线，供 SetStatus 克隆更新。
	last     *registry.Instance // 最近确认提交的 SDK 参数，独立于运维修改的实例状态。
	busy     chan struct{}
	retiring bool
}

func (reg *registration) setBase(v *registry.Instance) {
	reg.baseMu.Lock()
	if v == nil {
		reg.base = nil
	} else {
		cp := v.Clone()
		reg.base = &cp
	}
	reg.baseMu.Unlock()
}

func (reg *registration) cloneBase() *registry.Instance {
	reg.baseMu.RLock()
	defer reg.baseMu.RUnlock()
	if reg.base == nil {
		return nil
	}
	cp := reg.base.Clone()
	return &cp
}

// Registry 基于共享 etcd 后端实现 SDK 的注册与实例选择接口。
type Registry struct {
	backend             backend
	opts                *options
	ctx                 context.Context
	cancel              context.CancelFunc
	mu                  sync.RWMutex
	instances           map[instanceKey]*registration
	discovery           map[string]*serviceDiscovery
	closed              bool
	closeOnce           sync.Once
	closeErr            error
	wg                  sync.WaitGroup
	retryInitialBackoff time.Duration
	retryMaxBackoff     time.Duration
}

// NewRegistry 创建 etcd 服务注册器。
func NewRegistry(endpoints []string, opts ...Option) (*Registry, error) {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	b, err := registryetcd.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: o.dialTimeout,
		Username:    o.username,
		Password:    o.password,
		TLS:         o.tlsConfig,
	}, o.ttl)
	if err != nil {
		return nil, fmt.Errorf("连接 etcd 失败: %w", err)
	}
	return newRegistry(b, o), nil
}

func newRegistry(b backend, o *options) *Registry {
	if o.dialTimeout <= 0 {
		o.dialTimeout = 5 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Registry{
		backend:             b,
		opts:                o,
		ctx:                 ctx,
		cancel:              cancel,
		instances:           make(map[instanceKey]*registration),
		discovery:           make(map[string]*serviceDiscovery),
		retryInitialBackoff: defaultRetryInitialBackoff,
		retryMaxBackoff:     defaultRetryMaxBackoff,
	}
}

func validateStatus(status string) error {
	switch status {
	case sdk.StatusUp, sdk.StatusDraining, sdk.StatusDown:
		return nil
	default:
		return fmt.Errorf("无效的实例状态 %q（仅支持 up/draining/down）", status)
	}
}

// Register 保留实例 ID，相同服务和 ID 的后续调用更新既有注册。
func (r *Registry) Register(ctx context.Context, i sdk.ServiceInstance) (sdk.ServiceInstance, error) {
	if ctx == nil {
		ctx = context.Background()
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
	if err := validateStatus(i.Status); err != nil {
		return sdk.ServiceInstance{}, err
	}
	host := i.Host
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") && strings.Contains(host, ":") {
		host = host[1 : len(host)-1]
	}
	v := registry.Instance{
		Scope:    registry.Scope{Namespace: r.opts.prefix, Protocol: registry.HTTP, Name: i.Name},
		ID:       i.ID,
		Address:  net.JoinHostPort(host, strconv.Itoa(i.Port)),
		Weight:   i.Weight,
		Version:  i.Version,
		Status:   i.Status,
		Metadata: maps.Clone(i.Metadata),
	}
	if err := r.changeRegistration(ctx, instanceKey{i.Name, i.ID}, &v); err != nil {
		return sdk.ServiceInstance{}, err
	}
	return i, nil
}

// SetStatus 在保留租约的前提下动态更新已注册实例状态（如切为 StatusDraining 通知网关摘流）。
func (r *Registry) SetStatus(ctx context.Context, i sdk.ServiceInstance, status string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if i.ID == "" {
		return fmt.Errorf("实例 ID 不能为空")
	}
	if status == "" {
		return fmt.Errorf("实例状态不能为空")
	}
	if err := validateStatus(status); err != nil {
		return err
	}
	key := instanceKey{i.Name, i.ID}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return context.Canceled
		}
		entry := r.instances[key]
		if entry == nil {
			r.mu.Unlock()
			return fmt.Errorf("实例 %s/%s 未注册", i.Name, i.ID)
		}
		if wait := entry.busy; wait != nil {
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-r.ctx.Done():
				continue
			case <-wait:
				continue
			}
		}
		base := entry.cloneBase()
		if entry.handle == nil || entry.retiring || base == nil {
			r.mu.Unlock()
			return fmt.Errorf("实例 %s/%s 未注册", i.Name, i.ID)
		}
		entry.busy = make(chan struct{})
		r.wg.Add(1)
		r.mu.Unlock()

		updated := base.Clone()
		updated.Status = status

		op, cancel := context.WithTimeout(ctx, r.opts.dialTimeout)
		unlink := context.AfterFunc(r.ctx, cancel)
		err := r.applyRegistration(op, entry, &updated)
		unlink()
		cancel()

		r.mu.Lock()
		if entry.handle == nil {
			delete(r.instances, key)
		}
		close(entry.busy)
		entry.busy = nil
		r.mu.Unlock()
		r.wg.Done()
		return err
	}
}

// Deregister 停止续租并撤销该实例的租约。
func (r *Registry) Deregister(ctx context.Context, i sdk.ServiceInstance) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if i.ID == "" {
		return fmt.Errorf("实例 ID 不能为空")
	}
	return r.changeRegistration(ctx, instanceKey{i.Name, i.ID}, nil)
}

func (r *Registry) changeRegistration(ctx context.Context, key instanceKey, v *registry.Instance) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			if v == nil {
				return nil
			}
			return context.Canceled
		}
		entry := r.instances[key]
		if entry == nil {
			if v == nil {
				r.mu.Unlock()
				return nil
			}
			entry = &registration{}
			r.instances[key] = entry
		}
		if wait := entry.busy; wait != nil {
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-r.ctx.Done():
				continue
			case <-wait:
				continue
			}
		}
		entry.busy = make(chan struct{})
		r.wg.Add(1)
		r.mu.Unlock()

		op, cancel := context.WithTimeout(ctx, r.opts.dialTimeout)
		unlink := context.AfterFunc(r.ctx, cancel)
		err := r.applyRegistration(op, entry, v)
		unlink()
		cancel()

		r.mu.Lock()
		if entry.handle == nil {
			delete(r.instances, key)
		}
		close(entry.busy)
		entry.busy = nil
		r.mu.Unlock()
		r.wg.Done()
		return err
	}
}

// 撤销超时后保留原句柄，后续注销或重新发布可以再次确认撤销结果。
func (r *Registry) applyRegistration(ctx context.Context, entry *registration, v *registry.Instance) error {
	if v == nil || entry.retiring {
		entry.retiring = true
		if err := entry.handle.Revoke(ctx); err != nil {
			return err
		}
		entry.handle = nil
		entry.setBase(nil)
		entry.last = nil
		entry.retiring = false
		if v == nil {
			return nil
		}
	}
	if entry.handle != nil {
		last := entry.last
		if last != nil && last.Address == v.Address && last.Version == v.Version &&
			last.Weight == v.Weight && last.Status == v.Status && maps.Equal(last.Metadata, v.Metadata) {
			return nil
		}
		if err := entry.handle.Update(ctx, *v); err != nil {
			// 若调用方 ctx 未取消但后端句柄已因租约所有权丢失（errOwnerLost）退出并返回 context.Canceled，
			// 清除失效句柄并走下方重新注册逻辑，避免服务静默失联。
			if errors.Is(err, context.Canceled) && ctx.Err() == nil && !r.isClosed() {
				entry.handle = nil
				entry.setBase(nil)
				entry.last = nil
			} else {
				// 更新可能已写入但响应丢失，下一次请求需要交给后端确认。
				entry.last = nil
				return err
			}
		} else {
			entry.setBase(v)
			entry.last = v
			return nil
		}
	}
	opts := []registry.RegisterOption{
		registry.WithOnChange(func(observed registry.Instance) {
			// 同步外部运维变更（如权重调整）到基线，避免后续 SetStatus 覆盖外部配置。
			entry.setBase(&observed)
		}),
	}
	if r.opts.healthChecker != nil {
		opts = append(opts, registry.WithHealthCheck(r.opts.healthChecker, r.opts.healthInterval))
	}
	handle, err := r.backend.Register(ctx, *v, opts...)
	if err != nil {
		return err
	}
	entry.handle = handle
	entry.setBase(v)
	entry.last = v
	return nil
}

func (r *Registry) isClosed() bool {
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	return closed
}

// Close 停止所有订阅，撤销本注册器拥有的实例并关闭后端。
func (r *Registry) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.cancel()
		r.discovery = nil
		r.mu.Unlock()
		r.wg.Wait()
		r.closeErr = r.backend.Close()
		r.mu.Lock()
		r.instances = nil
		r.mu.Unlock()
	})
	return r.closeErr
}
