package consul

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/google/uuid"
	consulapi "github.com/hashicorp/consul/api"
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
// 探活失败时自动将 Consul TTL 标记为 fail，恢复后重新标记为 pass。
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

type registeredEntry struct {
	mu       sync.Mutex
	inst     sdk.ServiceInstance
	checkID  string
	cancel   context.CancelFunc
	done     chan struct{}
	desired  string
	unhealth bool
}

type serviceWatch struct {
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

// Registry 基于 Consul Agent/Health API 实现 gateway SDK 的服务注册与发现。
type Registry struct {
	client *consulapi.Client
	opts   *options

	ctx       context.Context
	cancel    context.CancelFunc
	mu         sync.RWMutex
	registerMu sync.Mutex // 串行化 Register，避免并发同 key 注册孤立 keepaliveLoop
	transport  *http.Transport
	instances  map[instanceKey]*registeredEntry
	watches    map[string]*serviceWatch
	closed     bool
	closeOnce  sync.Once
	closeErr   error
	wg         sync.WaitGroup
}

// NewRegistry 创建 Consul 服务注册与发现客户端。
func NewRegistry(address string, opts ...Option) (*Registry, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		address = "127.0.0.1:8500"
	}
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}

	apiCfg := consulapi.DefaultConfig()
	apiCfg.Address = address
	apiCfg.Scheme = o.scheme
	apiCfg.Token = o.token
	apiCfg.Datacenter = o.datacenter
	apiCfg.Namespace = o.namespace
	apiCfg.WaitTime = o.waitTime
	var tr *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		tr = base.Clone()
	} else {
		tr = &http.Transport{}
	}
	if o.tlsConfig != nil {
		tr.TLSClientConfig = o.tlsConfig
	}
	apiCfg.Transport = tr
	// 为 Consul Agent/Health HTTP 请求设定明确总超时，防止半开 TCP 导致 Register/Deregister/Close 无限阻塞。
	clientTimeout := max(o.waitTime+o.dialTimeout, 15*time.Second)
	apiCfg.HttpClient = &http.Client{
		Transport: tr,
		Timeout:   clientTimeout,
	}

	client, err := consulapi.NewClient(apiCfg)
	if err != nil {
		tr.CloseIdleConnections()
		return nil, fmt.Errorf("初始化 consul 客户端失败: %w", err)
	}
	reg := newWithClient(client, o)
	reg.transport = tr
	return reg, nil
}

func newWithClient(client *consulapi.Client, o *options) *Registry {
	ctx, cancel := context.WithCancel(context.Background())
	return &Registry{
		client:    client,
		opts:      o,
		ctx:       ctx,
		cancel:    cancel,
		instances: make(map[instanceKey]*registeredEntry),
		watches:   make(map[string]*serviceWatch),
	}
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

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return sdk.ServiceInstance{}, context.Canceled
	}
	key := instanceKey{i.Name, i.ID}
	prev := r.instances[key]
	if prev != nil {
		delete(r.instances, key)
	}
	r.mu.Unlock()

	if prev != nil {
		prev.cancel()
		<-prev.done
	}

	reg := r.buildRegistration(i)
	if err := r.client.Agent().ServiceRegister(reg); err != nil {
		return sdk.ServiceInstance{}, fmt.Errorf("注册 consul 服务失败: %w", err)
	}

	checkID := "service:" + i.ID
	if err := r.updateTTLStatus(checkID, i.Status, "registered"); err != nil {
		_ = r.client.Agent().ServiceDeregister(i.ID)
		return sdk.ServiceInstance{}, fmt.Errorf("初始化 consul TTL 状态失败: %w", err)
	}

	loopCtx, loopCancel := context.WithCancel(r.ctx)
	entry := &registeredEntry{
		inst:    cloneInstance(i),
		checkID: checkID,
		cancel:  loopCancel,
		done:    make(chan struct{}),
		desired: i.Status,
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		loopCancel()
		close(entry.done)
		_ = r.client.Agent().ServiceDeregister(i.ID)
		return sdk.ServiceInstance{}, context.Canceled
	}
	r.instances[key] = entry
	r.wg.Add(1)
	r.mu.Unlock()

	go r.keepaliveLoop(loopCtx, entry)
	return cloneInstance(i), nil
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
	entry.desired = status
	entry.inst.Status = status
	instCopy := cloneInstance(entry.inst)
	checkID := entry.checkID
	entry.mu.Unlock()

	// 更新服务元数据并立即同步 TTL 检查状态，使网关及时摘流或恢复。
	if err := r.client.Agent().ServiceRegister(r.buildRegistration(instCopy)); err != nil {
		return fmt.Errorf("更新 consul 实例状态失败: %w", err)
	}
	if err := r.updateTTLStatus(checkID, status, "status changed to "+status); err != nil {
		return fmt.Errorf("更新 consul TTL 状态失败: %w", err)
	}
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

	if entry != nil {
		entry.cancel()
		<-entry.done
	}
	if err := r.client.Agent().ServiceDeregister(i.ID); err != nil {
		return fmt.Errorf("注销 consul 服务失败: %w", err)
	}
	return nil
}

// GetInstances 获取指定服务的动态实例集，首次加载后持续同步，断线保留本地缓存。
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

// SubscribeInstances 订阅指定服务的实例变更，调用返回的 release 释放引用。
func (r *Registry) SubscribeInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return r.acquireWatch(ctx, serviceName, false)
}

func (r *Registry) acquireWatch(ctx context.Context, serviceName string, pin bool) (*sdk.InstanceSet, func(), error) {
	r.mu.Lock()
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return nil, nil, err
	}
	if r.closed {
		r.mu.Unlock()
		return nil, nil, context.Canceled
	}
	if serviceName == "" {
		r.mu.Unlock()
		return sdk.NewInstanceSet(nil), func() {}, nil
	}
	w := r.watches[serviceName]
	if w == nil {
		wCtx, wCancel := context.WithCancel(r.ctx)
		w = &serviceWatch{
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
		if w.subscribers == 0 && !w.pinned && r.watches[serviceName] == w {
			delete(r.watches, serviceName)
			w.cancel()
			r.mu.Unlock()
			<-w.done
			return
		}
		r.mu.Unlock()
	})
	set, err := w.wait(ctx)
	if err != nil {
		release()
		return nil, nil, err
	}
	return set, release, nil
}

func (w *serviceWatch) wait(ctx context.Context) (*sdk.InstanceSet, error) {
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

func (r *Registry) watchLoop(ctx context.Context, w *serviceWatch) {
	defer r.wg.Done()
	defer close(w.done)

	var lastIndex uint64
	first := true
	backoff := 500 * time.Millisecond
	const maxBackoff = 15 * time.Second

	for {
		if ctx.Err() != nil {
			if first {
				w.mu.Lock()
				w.err = ctx.Err()
				w.mu.Unlock()
				close(w.ready)
			}
			return
		}
		q := &consulapi.QueryOptions{
			WaitIndex: lastIndex,
			WaitTime:  r.opts.waitTime,
		}
		reqCtx := ctx
		var cancel context.CancelFunc
		if first {
			reqCtx, cancel = context.WithTimeout(ctx, r.opts.dialTimeout)
		}
		q = q.WithContext(reqCtx)
		entries, meta, err := r.client.Health().Service(w.name, r.opts.tag, false, q)
		if cancel != nil {
			cancel()
		}

		if err == nil {
			if meta != nil {
				lastIndex = meta.LastIndex
			}
			w.set.Update(convertEntries(w.name, entries, r.opts.passingOnly))
			w.mu.Lock()
			w.loaded = true
			w.err = nil
			w.mu.Unlock()
			backoff = 500 * time.Millisecond
		} else {
			w.mu.Lock()
			if !w.loaded {
				w.err = err
			}
			w.mu.Unlock()
		}
		if first {
			close(w.ready)
			first = false
		}
		if err != nil {
			jitter := time.Duration(rand.Int64N(int64(backoff/2 + 1)))
			if !sleepContext(ctx, backoff+jitter) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		if !sleepContext(ctx, r.opts.refreshInterval) {
			return
		}
	}
}

func (r *Registry) keepaliveLoop(ctx context.Context, entry *registeredEntry) {
	defer r.wg.Done()
	defer close(entry.done)

	ttlInterval := max(r.opts.ttl/3, time.Second)
	ttlTicker := time.NewTicker(ttlInterval)
	defer ttlTicker.Stop()

	var healthC <-chan time.Time
	var healthTicker *time.Ticker
	if r.opts.healthChecker != nil {
		healthTicker = time.NewTicker(r.opts.healthInterval)
		defer healthTicker.Stop()
		healthC = healthTicker.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-healthC:
			probeCtx, cancel := context.WithTimeout(ctx, r.opts.dialTimeout)
			err := r.opts.healthChecker(probeCtx)
			cancel()
			entry.mu.Lock()
			entry.unhealth = err != nil
			desired := entry.desired
			checkID := entry.checkID
			entry.mu.Unlock()
			if err != nil {
				_ = r.client.Agent().UpdateTTL(checkID, "health check failed: "+err.Error(), consulapi.HealthCritical)
			} else {
				_ = r.updateTTLStatus(checkID, desired, "health check passed")
			}
		case <-ttlTicker.C:
			entry.mu.Lock()
			desired := entry.desired
			unhealthy := entry.unhealth
			checkID := entry.checkID
			entry.mu.Unlock()
			if unhealthy {
				_ = r.client.Agent().UpdateTTL(checkID, "unhealthy", consulapi.HealthCritical)
			} else {
				_ = r.updateTTLStatus(checkID, desired, "ttl heartbeat")
			}
		}
	}
}

func (r *Registry) buildRegistration(i sdk.ServiceInstance) *consulapi.AgentServiceRegistration {
	meta := maps.Clone(i.Metadata)
	if meta == nil {
		meta = make(map[string]string)
	}
	meta["status"] = i.Status
	meta["weight"] = strconv.Itoa(i.Weight)
	if i.Version != "" {
		meta["version"] = i.Version
	}
	if !i.RegisteredAt.IsZero() {
		meta["registered_at"] = i.RegisteredAt.Format(time.RFC3339Nano)
	}
	var tags []string
	if r.opts.tag != "" {
		tags = []string{r.opts.tag}
	}
	deregisterAfter := max(r.opts.ttl*3, 30*time.Second)
	return &consulapi.AgentServiceRegistration{
		ID:      i.ID,
		Name:    i.Name,
		Address: i.Host,
		Port:    i.Port,
		Tags:    tags,
		Meta:    meta,
		Weights: &consulapi.AgentWeights{Passing: i.Weight, Warning: 1},
		Check: &consulapi.AgentServiceCheck{
			CheckID:                        "service:" + i.ID,
			TTL:                            r.opts.ttl.String(),
			DeregisterCriticalServiceAfter: deregisterAfter.String(),
		},
	}
}

func (r *Registry) updateTTLStatus(checkID, status, note string) error {
	consulStatus := consulapi.HealthPassing
	if status != sdk.StatusUp {
		consulStatus = consulapi.HealthCritical
	}
	return r.client.Agent().UpdateTTL(checkID, note, consulStatus)
}

func convertEntries(serviceName string, entries []*consulapi.ServiceEntry, passingOnly bool) []sdk.ServiceInstance {
	result := make([]sdk.ServiceInstance, 0, len(entries))
	for _, entry := range entries {
		if entry == nil || entry.Service == nil {
			continue
		}
		agg := entry.Checks.AggregatedStatus()
		if passingOnly {
			if agg != consulapi.HealthPassing {
				continue
			}
		} else if agg == consulapi.HealthCritical || agg == consulapi.HealthMaint {
			continue
		}
		if st := entry.Service.Meta["status"]; st != "" && st != sdk.StatusUp {
			continue
		}
		host := strings.TrimSpace(entry.Service.Address)
		if host == "" && entry.Node != nil {
			host = strings.TrimSpace(entry.Node.Address)
		}
		port := entry.Service.Port
		if host == "" || port <= 0 || port > 65535 {
			continue
		}
		weight := 1
		if entry.Service.Weights.Passing > 0 {
			weight = entry.Service.Weights.Passing
		}
		if wStr := entry.Service.Meta["weight"]; wStr != "" {
			if w, err := strconv.Atoi(wStr); err == nil && w > 0 {
				weight = w
			}
		}
		var regAt time.Time
		if ts := entry.Service.Meta["registered_at"]; ts != "" {
			regAt, _ = time.Parse(time.RFC3339Nano, ts)
		}
		id := entry.Service.ID
		if id == "" {
			id = fmt.Sprintf("%s-%s-%d", serviceName, host, port)
		}
		result = append(result, sdk.ServiceInstance{
			Name:         serviceName,
			ID:           id,
			Host:         host,
			Port:         port,
			Weight:       weight,
			Version:      entry.Service.Meta["version"],
			Status:       sdk.StatusUp,
			RegisteredAt: regAt,
			Metadata:     maps.Clone(entry.Service.Meta),
		})
	}
	return result
}

func cloneInstance(i sdk.ServiceInstance) sdk.ServiceInstance {
	i.Metadata = maps.Clone(i.Metadata)
	return i
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Close 停止所有监听与心跳协程，并注销所有本客户端已注册的实例。
func (r *Registry) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.cancel()
		entries := make([]*registeredEntry, 0, len(r.instances))
		for _, e := range r.instances {
			entries = append(entries, e)
		}
		r.instances = nil
		r.watches = nil
		r.mu.Unlock()

		r.wg.Wait()
		var errs []error
		for _, e := range entries {
			if err := r.client.Agent().ServiceDeregister(e.inst.ID); err != nil {
				errs = append(errs, err)
			}
		}
		if r.transport != nil {
			r.transport.CloseIdleConnections()
		}
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}
