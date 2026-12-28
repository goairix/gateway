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
	opMu   sync.Mutex
	handle registry.Registration
	inst   registry.Instance
}

type watchEntry struct {
	name        string
	set         *sdk.InstanceSet
	ready       chan struct{}
	done        chan struct{}
	cancel      context.CancelFunc
	pinned      bool
	subscribers int

	mu     sync.RWMutex
	loaded bool
	err    error
}

// Registry 基于 github.com/goairix/registry/backend/nacos 实现 gateway SDK 的服务注册与发现（兼容 Nacos v2 / v3）。
type Registry struct {
	backend *registrynacos.Backend
	opts    *options

	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.RWMutex
	instances map[instanceKey]*regEntry
	watches   map[string]*watchEntry
	closed    bool
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup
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
	return newRegistry(b, o), nil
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
	return newRegistry(b, o)
}

func newRegistry(b *registrynacos.Backend, o *options) *Registry {
	ctx, cancel := context.WithCancel(context.Background())
	return &Registry{
		backend:   b,
		opts:      o,
		ctx:       ctx,
		cancel:    cancel,
		instances: make(map[instanceKey]*regEntry),
		watches:   make(map[string]*watchEntry),
	}
}

func (r *Registry) enterOp() bool {
	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return false
	}
	r.wg.Add(1)
	r.mu.RUnlock()
	return true
}

func (r *Registry) getOrCreateEntry(key instanceKey) (*regEntry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, false
	}
	e := r.instances[key]
	if e == nil {
		e = &regEntry{}
		r.instances[key] = e
	}
	return e, true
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

	if !r.enterOp() {
		return sdk.ServiceInstance{}, context.Canceled
	}
	defer r.wg.Done()

	key := instanceKey{i.Name, i.ID}
	entry, ok := r.getOrCreateEntry(key)
	if !ok {
		return sdk.ServiceInstance{}, context.Canceled
	}

	entry.opMu.Lock()
	defer entry.opMu.Unlock()

	if r.ctx.Err() != nil {
		return sdk.ServiceInstance{}, context.Canceled
	}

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

	if entry.handle != nil {
		if err := entry.handle.Update(ctx, regInst); err != nil {
			return sdk.ServiceInstance{}, fmt.Errorf("更新 nacos 服务失败: %w", err)
		}
		entry.inst = regInst
	} else {
		var regOpts []registry.RegisterOption
		if r.opts.healthChecker != nil {
			regOpts = append(regOpts, registry.WithHealthCheck(r.opts.healthChecker, r.opts.healthInterval))
		}
		handle, err := r.backend.Register(ctx, regInst, regOpts...)
		if err != nil {
			r.mu.Lock()
			if r.instances[key] == entry && entry.handle == nil {
				delete(r.instances, key)
			}
			r.mu.Unlock()
			return sdk.ServiceInstance{}, fmt.Errorf("注册 nacos 服务失败: %w", err)
		}
		entry.handle = handle
		entry.inst = regInst
	}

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

	if !r.enterOp() {
		return context.Canceled
	}
	defer r.wg.Done()

	r.mu.RLock()
	entry := r.instances[instanceKey{i.Name, i.ID}]
	r.mu.RUnlock()
	if entry == nil {
		return fmt.Errorf("实例 %s/%s 未注册", i.Name, i.ID)
	}

	entry.opMu.Lock()
	defer entry.opMu.Unlock()
	if entry.handle == nil {
		return fmt.Errorf("实例 %s/%s 未注册", i.Name, i.ID)
	}
	updated := entry.inst.Clone()
	updated.Status = status
	if err := entry.handle.Update(ctx, updated); err != nil {
		return fmt.Errorf("更新 nacos 实例状态失败: %w", err)
	}
	entry.inst = updated
	return nil
}

// Deregister 停止探活并从 Nacos 注销服务实例；仅在远端注销成功后移除本地记录，允许失败重试。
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

	if !r.enterOp() {
		return context.Canceled
	}
	defer r.wg.Done()

	key := instanceKey{i.Name, i.ID}
	r.mu.RLock()
	entry := r.instances[key]
	r.mu.RUnlock()
	if entry == nil {
		return nil
	}

	entry.opMu.Lock()
	defer entry.opMu.Unlock()
	if entry.handle == nil {
		return nil
	}
	if err := entry.handle.Revoke(ctx); err != nil {
		return fmt.Errorf("注销 nacos 服务失败: %w", err)
	}
	entry.handle = nil

	r.mu.Lock()
	if r.instances[key] == entry {
		delete(r.instances, key)
	}
	r.mu.Unlock()
	return nil
}

// GetInstances 懒加载并建立 Nacos 实时推送订阅，返回共享的动态实例集。
func (r *Registry) GetInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.RLock()
	w := r.watches[serviceName]
	pinned := !r.closed && w != nil && w.pinned
	r.mu.RUnlock()
	if pinned {
		return w.wait(ctx)
	}
	set, _, err := r.acquireWatch(ctx, serviceName, true)
	return set, err
}

// SubscribeInstances 订阅 Nacos 服务变更，调用返回的 release 释放订阅引用。
func (r *Registry) SubscribeInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return r.acquireWatch(ctx, serviceName, false)
}

func (r *Registry) acquireWatch(ctx context.Context, serviceName string, pin bool) (*sdk.InstanceSet, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if serviceName == "" {
		return sdk.NewInstanceSet(nil), func() {}, nil
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, context.Canceled
	}
	w := r.watches[serviceName]
	if w == nil {
		wCtx, wCancel := context.WithCancel(r.ctx)
		w = &watchEntry{
			name:   serviceName,
			set:    sdk.NewInstanceSet(nil),
			ready:  make(chan struct{}),
			done:   make(chan struct{}),
			cancel: wCancel,
		}
		r.watches[serviceName] = w
		r.wg.Add(1)
		go r.watchLoop(wCtx, w)
	}
	if pin {
		w.pinned = true
		r.mu.Unlock()
		set, err := w.wait(ctx)
		return set, nil, err
	}
	w.subscribers++
	r.mu.Unlock()

	release := sync.OnceFunc(func() {
		r.mu.Lock()
		w.subscribers--
		shouldStop := w.subscribers == 0 && !w.pinned && r.watches[serviceName] == w
		if shouldStop {
			delete(r.watches, serviceName)
			w.cancel()
		}
		r.mu.Unlock()
		if shouldStop {
			<-w.done
		}
	})
	set, err := w.wait(ctx)
	if err != nil {
		release()
		return nil, nil, err
	}
	return set, release, nil
}

func (w *watchEntry) wait(ctx context.Context) (*sdk.InstanceSet, error) {
	select {
	case <-w.ready:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.loaded && w.err != nil {
		return nil, w.err
	}
	return w.set, nil
}

func (r *Registry) watchLoop(ctx context.Context, w *watchEntry) {
	defer r.wg.Done()
	defer close(w.done)

	scope := registry.Scope{
		Namespace: r.opts.groupName,
		Protocol:  registry.HTTP,
		Name:      w.name,
	}
	subCtx, cancel := context.WithTimeout(ctx, r.opts.timeout)
	sub, err := r.backend.Subscribe(subCtx, scope)
	cancel()
	if err != nil {
		w.mu.Lock()
		w.err = fmt.Errorf("订阅 nacos 服务 %q 失败: %w", w.name, err)
		w.mu.Unlock()
		close(w.ready)
		r.mu.Lock()
		if r.watches[w.name] == w {
			delete(r.watches, w.name)
		}
		r.mu.Unlock()
		return
	}
	defer sub.Close()

	w.set.Update(convertSnapshot(sub.Initial()))
	w.mu.Lock()
	w.loaded = true
	w.mu.Unlock()
	close(w.ready)

	for {
		select {
		case <-ctx.Done():
			return
		case snap, ok := <-sub.Updates():
			if !ok {
				return
			}
			if snap.Err != nil && snap.Instances == nil {
				continue
			}
			w.set.Update(convertSnapshot(snap))
		}
	}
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
			Metadata:     v.Metadata,
		})
	}
	return result
}

// Close 退订所有服务、等待在途操作退出后注销实例并关闭 Nacos 后端。
func (r *Registry) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.cancel()
		r.watches = nil
		r.instances = nil
		r.mu.Unlock()

		r.wg.Wait()
		r.closeErr = r.backend.Close()
	})
	return r.closeErr
}
