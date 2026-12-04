package etcd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/google/uuid"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// 服务实例状态常量，与网关 discovery 侧保持一致
const statusUp = "up"

// instanceValue etcd 中存储的服务实例 JSON 结构，与网关 discovery 侧 etcdInstance 保持一致
type instanceValue struct {
	ID           string            `json:"id"`
	ServiceName  string            `json:"service_name"`
	Host         string            `json:"host"`
	Port         int               `json:"port"`
	Weight       int               `json:"weight"`
	Version      string            `json:"version,omitempty"`
	Status       string            `json:"status"`
	RegisteredAt string            `json:"registered_at"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

// Option 配置选项
type Option func(*options)

type options struct {
	prefix      string
	ttl         time.Duration
	dialTimeout time.Duration
	username    string
	password    string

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

// 每个 key 由一个 goroutine 串行处理注册、健康状态变化和租约恢复。
type registeredInstance struct {
	r        *Registry
	key      string
	ctx      context.Context
	requests chan registrationRequest
	cancel   context.CancelFunc
	done     chan struct{}

	// 以下字段仅由 run 读写。
	registeredAt string
	value        string
	lease        registrationLease
	changed      <-chan struct{}
	watchers     sync.WaitGroup
}

type registrationRequest struct {
	ctx    context.Context
	value  *instanceValue // nil 表示注销
	result chan error
}

// Registry 基于 etcd 的服务注册与发现实现
type Registry struct {
	client *clientv3.Client
	opts   *options

	mu        sync.RWMutex
	instances map[string]*registeredInstance // instanceKey -> state
	closed    bool
	closeOnce sync.Once
	closeErr  error

	discovery   map[string]*serviceDiscovery
	discoveryWG sync.WaitGroup
}

// NewRegistry 创建 etcd 服务注册器
func NewRegistry(endpoints []string, opts ...Option) (*Registry, error) {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	// 确保 prefix 以 / 结尾
	if !strings.HasSuffix(o.prefix, "/") {
		o.prefix += "/"
	}

	client, err := clientv3.New(clientv3.Config{
		Endpoints:   endpoints,
		DialTimeout: o.dialTimeout,
		Username:    o.username,
		Password:    o.password,
	})
	if err != nil {
		return nil, fmt.Errorf("连接 etcd 失败: %w", err)
	}

	return &Registry{
		client:    client,
		opts:      o,
		instances: make(map[string]*registeredInstance),
	}, nil
}

// Register 注册服务实例到 etcd
// 内部自动维持心跳，KeepAlive 断开后自动重注册，配置了健康检查时不健康会自动摘除
func (r *Registry) Register(ctx context.Context, instance sdk.ServiceInstance) (sdk.ServiceInstance, error) {
	if instance.Weight <= 0 {
		instance.Weight = 1
	}
	if instance.ID == "" {
		instance.ID = uuid.New().String()
	}

	value := &instanceValue{
		ID: instance.ID, ServiceName: instance.Name, Host: instance.Host, Port: instance.Port,
		Weight: instance.Weight, Version: instance.Version, Status: statusUp, Metadata: maps.Clone(instance.Metadata),
	}
	if err := r.registration(ctx, r.instanceKey(instance), value); err != nil {
		return sdk.ServiceInstance{}, err
	}
	return instance, nil
}

func (r *Registry) Deregister(ctx context.Context, instance sdk.ServiceInstance) error {
	if instance.ID == "" {
		return fmt.Errorf("实例 ID 不能为空")
	}
	return r.registration(ctx, r.instanceKey(instance), nil)
}

func (r *Registry) registration(ctx context.Context, key string, value *instanceValue) error {
	req := registrationRequest{ctx: ctx, value: value, result: make(chan error)}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			if value == nil {
				return nil
			}
			return context.Canceled
		}
		ri := r.instances[key]
		if ri == nil {
			if value == nil {
				r.mu.Unlock()
				return nil
			}
			ownerCtx, cancel := context.WithCancel(r.client.Ctx())
			ri = &registeredInstance{
				r: r, key: key, ctx: ownerCtx, cancel: cancel, registeredAt: time.Now().Format(time.RFC3339),
				requests: make(chan registrationRequest), done: make(chan struct{}),
			}
			if r.instances == nil {
				r.instances = make(map[string]*registeredInstance)
			}
			r.instances[key] = ri
			go ri.run(req)
			r.mu.Unlock()
			return req.wait()
		}
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ri.done:
			continue
		case ri.requests <- req:
			return req.wait()
		}
	}
}

func (req registrationRequest) wait() error {
	select {
	case err := <-req.result:
		return err
	case <-req.ctx.Done():
		return req.ctx.Err()
	}
}

// 未领取的首次注册结果必须回收租约，否则自动生成的 ID 无法由调用方注销。
func (req registrationRequest) reply(err error) bool {
	select {
	case req.result <- err:
		return true
	case <-req.ctx.Done():
		return false
	}
}

func (r *Registry) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		for _, d := range r.discovery {
			d.cancel()
		}
		r.discovery = nil
		var owners []*registeredInstance
		for _, ri := range r.instances {
			ri.cancel()
			owners = append(owners, ri)
		}
		r.mu.Unlock()
		for _, ri := range owners {
			<-ri.done
		}
		r.discoveryWG.Wait()
		r.closeErr = r.client.Close()
	})
	return r.closeErr
}

type registrationLease struct {
	id     clientv3.LeaseID
	alive  <-chan *clientv3.LeaseKeepAliveResponse
	ctx    context.Context
	cancel context.CancelFunc
}

func (ri *registeredInstance) run(first registrationRequest) {
	defer func() {
		ri.cancel()
		if err := ri.stopLease(context.Background()); err != nil {
			slog.Warn("撤销租约失败", "key", ri.key, "error", err)
		}
		ri.watchers.Wait()
		ri.r.mu.Lock()
		delete(ri.r.instances, ri.key)
		close(ri.done)
		ri.r.mu.Unlock()
	}()
	err := ri.handle(first, true)
	if !first.reply(err) || err != nil {
		return
	}

	healthy := true
	var health <-chan bool
	if ri.r.opts.healthChecker != nil {
		updates := make(chan bool)
		health = updates
		// 探针可能调用 Close。关闭时取消探针上下文，只等待访问 etcd 的 Watch 退出。
		go ri.checkHealth(updates)
	}
	var retry <-chan time.Time
	delay := time.Second
	maxDelay := max(time.Second, min(ri.r.opts.ttl, 30*time.Second))
	schedule := func() {
		retry = time.After(delay)
		delay = min(delay*2, maxDelay)
	}

	for ri.ctx.Err() == nil {
		select {
		case <-ri.ctx.Done():
			return
		case req := <-ri.requests:
			err := ri.handle(req, healthy)
			if err == nil && ri.changed != nil {
				retry = nil
			}
			req.reply(err)
			if req.value == nil {
				return
			}
		case resp, ok := <-ri.lease.alive:
			if ok && resp != nil && resp.TTL > 0 {
				delay = time.Second
				continue
			}
			if err := ri.stopLease(ri.ctx); err != nil {
				slog.Warn("续租中断后撤销租约失败", "key", ri.key, "error", err)
			}
			schedule()
		case <-ri.changed:
			ri.changed = nil
			schedule()
		case <-retry:
			retry = nil
			if err := ri.publish(ri.ctx, ri.value); err != nil {
				slog.Warn("恢复服务注册失败", "key", ri.key, "error", err, "retry_after", delay)
				schedule()
			}
		case healthy = <-health:
			if healthy {
				delay = time.Second
				retry = time.After(0)
			} else {
				retry = nil
				if err := ri.stopLease(ri.ctx); err != nil {
					slog.Warn("摘除不健康实例失败", "key", ri.key, "error", err)
				}
			}
		}
	}
}

func (ri *registeredInstance) checkHealth(updates chan<- bool) {
	ticker := time.NewTicker(ri.r.opts.healthInterval)
	defer ticker.Stop()
	healthy := true
	for {
		select {
		case <-ri.ctx.Done():
			return
		case <-ticker.C:
			probe, cancel := context.WithTimeout(ri.ctx, ri.r.opts.healthInterval)
			err := ri.r.opts.healthChecker(probe)
			cancel()
			if healthy == (err == nil) {
				continue
			}
			healthy = err == nil
			select {
			case updates <- healthy:
			case <-ri.ctx.Done():
				return
			}
		}
	}
}

func (ri *registeredInstance) handle(req registrationRequest, healthy bool) error {
	opCtx, cancel := context.WithCancel(req.ctx)
	unlink := context.AfterFunc(ri.ctx, cancel)
	defer unlink()
	defer cancel()
	if err := ri.ctx.Err(); err != nil {
		return err
	}
	if req.value == nil {
		return ri.stopLease(opCtx)
	}
	req.value.RegisteredAt = ri.registeredAt
	data, err := json.Marshal(req.value)
	if err != nil {
		return err
	}
	next := string(data)
	if next == ri.value {
		return nil
	}
	if healthy {
		if err := ri.publish(opCtx, next); err != nil {
			return err
		}
	}
	ri.value = next
	return nil
}

func (ri *registeredInstance) publish(parent context.Context, data string) error {
	id := ri.lease.id
	if id == 0 {
		rpc, cancel := ri.r.rpcContext(parent)
		grant, err := ri.r.client.Grant(rpc, max(1, int64(ri.r.opts.ttl/time.Second)))
		cancel()
		if err != nil {
			return fmt.Errorf("创建 etcd 租约失败: %w", err)
		}
		id = grant.ID
	}
	rpc, cancel := ri.r.rpcContext(parent)
	resp, err := ri.r.client.Put(rpc, ri.key, data, clientv3.WithLease(id))
	cancel()
	if err != nil {
		if ri.lease.id == 0 {
			if revokeErr := ri.r.revoke(context.Background(), id); revokeErr != nil {
				slog.Warn("撤销未使用租约失败", "key", ri.key, "error", revokeErr)
			}
		}
		return fmt.Errorf("写入 etcd 失败: %w", err)
	}
	if ri.lease.id == 0 {
		streamCtx, cancel := context.WithCancel(ri.ctx)
		alive, err := ri.r.client.KeepAlive(streamCtx, id)
		ri.lease = registrationLease{id: id, ctx: streamCtx, cancel: cancel, alive: alive}
		if err != nil {
			if revokeErr := ri.stopLease(context.Background()); revokeErr != nil {
				slog.Warn("撤销未续租租约失败", "key", ri.key, "error", revokeErr)
			}
			return err
		}
	}
	if ri.changed == nil {
		// 从刚写入的修订号开始监听，覆盖 Put 和 Watch 之间的删除。
		done := make(chan struct{})
		ri.changed = done
		ctx := ri.lease.ctx
		revision := resp.Header.GetRevision() + 1
		ri.watchers.Go(func() { defer close(done); ri.watchUntilDeleted(ctx, revision) })
	}
	return nil
}

func (ri *registeredInstance) watchUntilDeleted(parent context.Context, revision int64) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	events := ri.r.client.Watch(ctx, ri.key, clientv3.WithRev(revision))
	for {
		select {
		case <-ctx.Done():
			return
		case resp, ok := <-events:
			if !ok || resp.Err() != nil {
				return
			}
			for _, ev := range resp.Events {
				if ev.Type == clientv3.EventTypeDelete {
					return
				}
			}
		}
	}
}

func (ri *registeredInstance) stopLease(parent context.Context) error {
	ri.changed = nil
	if ri.lease.id == 0 {
		return nil
	}
	ri.lease.cancel()
	id := ri.lease.id
	ri.lease = registrationLease{}
	return ri.r.revoke(parent, id)
}

func (r *Registry) rpcContext(parent context.Context) (context.Context, context.CancelFunc) {
	timeout := r.opts.dialTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return context.WithTimeout(parent, timeout)
}

func (r *Registry) revoke(parent context.Context, id clientv3.LeaseID) error {
	rpc, cancel := r.rpcContext(parent)
	defer cancel()
	_, err := r.client.Revoke(rpc, id)
	return err
}

// sleepOrDone 等待指定时间或 context 取消，返回 false 表示 context 已取消
func (r *Registry) sleepOrDone(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// instanceKey 生成 etcd key: {prefix}{serviceName}/{instanceID}
func (r *Registry) instanceKey(inst sdk.ServiceInstance) string {
	return r.opts.prefix + inst.Name + "/" + inst.ID
}
