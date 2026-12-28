package nacos

import (
	"context"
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
	registrynacos "github.com/goairix/registry/backend/nacos"
	"github.com/google/uuid"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
)

// Option 配置选项。
type Option func(*options)

type options struct {
	namespaceID string
	groupName   string
	clusterName string
	clusters    []string
	username    string
	password    string
	accessKey   string
	secretKey   string
	timeout     time.Duration
	logLevel    string
	logDir      string
	cacheDir    string

	healthChecker  sdk.HealthChecker
	healthInterval time.Duration
}

func defaultOptions() *options {
	return &options{
		groupName:      constant.DEFAULT_GROUP,
		clusterName:    "DEFAULT",
		timeout:        5 * time.Second,
		logLevel:       "warn",
		healthInterval: 5 * time.Second,
	}
}

// WithNamespaceID 设置 Nacos 命名空间 ID。
func WithNamespaceID(ns string) Option {
	return func(o *options) { o.namespaceID = ns }
}

// WithGroupName 设置 Nacos 分组名，默认 DEFAULT_GROUP。
func WithGroupName(group string) Option {
	return func(o *options) {
		if g := strings.TrimSpace(group); g != "" {
			o.groupName = g
		}
	}
}

// WithClusterName 设置实例注册及发现所属集群名，默认 DEFAULT。
func WithClusterName(cluster string) Option {
	return func(o *options) {
		if c := strings.TrimSpace(cluster); c != "" {
			o.clusterName = c
			o.clusters = []string{c}
		}
	}
}

// WithAuth 设置 Nacos 用户名密码认证。
func WithAuth(username, password string) Option {
	return func(o *options) {
		o.username = username
		o.password = password
	}
}

// WithAccessKey 设置阿里云 ACM/MSE AccessKey 认证。
func WithAccessKey(accessKey, secretKey string) Option {
	return func(o *options) {
		o.accessKey = accessKey
		o.secretKey = secretKey
	}
}

// WithTimeout 设置 Nacos RPC 超时，默认 5s。
func WithTimeout(timeout time.Duration) Option {
	return func(o *options) {
		if timeout > 0 {
			o.timeout = timeout
		}
	}
}

// WithLogLevel 设置 Nacos SDK 日志级别，默认 warn。
func WithLogLevel(level string) Option {
	return func(o *options) {
		if l := strings.TrimSpace(level); l != "" {
			o.logLevel = l
		}
	}
}

// WithDirs 自定义 Nacos SDK 的本地日志目录与缓存目录。
func WithDirs(logDir, cacheDir string) Option {
	return func(o *options) {
		if logDir != "" {
			o.logDir = logDir
		}
		if cacheDir != "" {
			o.cacheDir = cacheDir
		}
	}
}

// WithHealthChecker 设置业务健康检查函数和检查间隔。
// 探活失败时自动将实例 Enable 置为 false，恢复后重新启用。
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

// Registry 基于 github.com/goairix/registry/backend/nacos 实现 gateway SDK 的服务注册与发现（兼容 Nacos v2 / v3）。
type Registry struct {
	backend *registrynacos.Backend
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

// NewRegistry 创建 Nacos 服务注册与发现客户端。
// addresses 格式如 ["127.0.0.1:8848"] 或 ["https://nacos.internal:8848"]。
func NewRegistry(addresses []string, opts ...Option) (*Registry, error) {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	b, err := registrynacos.New(registrynacos.Config{
		Addresses:   addresses,
		NamespaceID: o.namespaceID,
		GroupName:   o.groupName,
		ClusterName: o.clusterName,
		Clusters:    o.clusters,
		Username:    o.username,
		Password:    o.password,
		AccessKey:   o.accessKey,
		SecretKey:   o.secretKey,
		Timeout:     o.timeout,
		LogLevel:    o.logLevel,
		LogDir:      o.logDir,
		CacheDir:    o.cacheDir,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 nacos 后端失败: %w", err)
	}
	return &Registry{
		backend:   b,
		opts:      o,
		instances: make(map[instanceKey]*regEntry),
		watches:   make(map[string]*watchEntry),
	}, nil
}

func newWithClient(client naming_client.INamingClient, o *options) *Registry {
	b, err := registrynacos.NewWithClient(client, registrynacos.Config{
		NamespaceID: o.namespaceID,
		GroupName:   o.groupName,
		ClusterName: o.clusterName,
		Clusters:    o.clusters,
		Timeout:     o.timeout,
	})
	if err != nil {
		panic(err)
	}
	return &Registry{
		backend:   b,
		opts:      o,
		instances: make(map[instanceKey]*regEntry),
		watches:   make(map[string]*watchEntry),
	}
}

// Register 向 Nacos 注册临时服务实例（ephemeral=true），支持自动心跳与可选健康检查。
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
		Scope:        registry.Scope{Namespace: r.opts.groupName, Protocol: registry.HTTP, Name: i.Name},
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
		return sdk.ServiceInstance{}, fmt.Errorf("注册 nacos 服务失败: %w", err)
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

// SetStatus 通过更新 Nacos 实例 Enable 与 Metadata["status"] 实现优雅摘流或恢复。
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
		return fmt.Errorf("更新 nacos 实例状态失败: %w", err)
	}
	entry.inst = updated
	return nil
}

// Deregister 停止探活并从 Nacos 注销服务实例。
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
		return fmt.Errorf("注销 nacos 服务失败: %w", err)
	}
	return nil
}

// GetInstances 懒加载并建立 Nacos 实时推送订阅，返回共享的动态实例集。
func (r *Registry) GetInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, error) {
	set, _, err := r.acquireWatch(ctx, serviceName, true)
	return set, err
}

// SubscribeInstances 订阅 Nacos 服务变更，调用返回的 release 释放订阅引用。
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
		Namespace: r.opts.groupName,
		Protocol:  registry.HTTP,
		Name:      serviceName,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("订阅 nacos 服务 %q 失败: %w", serviceName, err)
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

// Close 退订所有服务、注销所有本客户端已注册实例并关闭 Nacos 后端。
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
