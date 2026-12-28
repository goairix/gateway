package k8s

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/goairix/registry"
	registryk8s "github.com/goairix/registry/backend/k8s"
	"k8s.io/client-go/kubernetes"
)

const (
	annotationWeight  = "gateway.goairix.io/weight"
	annotationVersion = "gateway.goairix.io/version"
)

// Option 配置选项。
type Option func(*options)

type options struct {
	namespace     string
	kubeconfig    string
	portName      string
	labelSelector string
	resyncPeriod  time.Duration
	timeout       time.Duration
}

func defaultOptions() *options {
	return &options{
		resyncPeriod: 5 * time.Minute,
		timeout:      10 * time.Second,
	}
}

// WithNamespace 设置监听的 Kubernetes 命名空间；为空时监听全集群（支持 service 和 service.namespace 查询）。
func WithNamespace(ns string) Option {
	return func(o *options) { o.namespace = strings.TrimSpace(ns) }
}

// WithKubeconfig 指定 kubeconfig 文件路径；为空时自动使用 InClusterConfig。
func WithKubeconfig(path string) Option {
	return func(o *options) { o.kubeconfig = strings.TrimSpace(path) }
}

// WithPortName 按端口名筛选 EndpointSlice 端口（如 "http"）。
func WithPortName(portName string) Option {
	return func(o *options) { o.portName = strings.TrimSpace(portName) }
}

// WithLabelSelector 过滤 EndpointSlice 标签。
func WithLabelSelector(selector string) Option {
	return func(o *options) { o.labelSelector = strings.TrimSpace(selector) }
}

// WithResyncPeriod 设置 Informer 全量重同步周期，默认 5m。
func WithResyncPeriod(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.resyncPeriod = d
		}
	}
}

// WithTimeout 设置初始缓存同步超时，默认 10s。
func WithTimeout(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.timeout = d
		}
	}
}

var (
	_ sdk.Registry   = (*Registry)(nil)
	_ sdk.Subscriber = (*Registry)(nil)
)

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

// Registry 基于 github.com/goairix/registry/backend/k8s 实现 gateway SDK 的只读服务发现。
//
// 在 Kubernetes 环境中，Pod 的上下线与摘流由 kubelet readinessProbe 与 EndpointSlice Controller 托管，
// 因此 Register / Deregister / SetStatus 均返回 sdk.ErrRegistrationNotSupported。
type Registry struct {
	backend   *registryk8s.Backend
	namespace string

	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.RWMutex
	watches  map[string]*watchEntry
	closed   bool
	stopOnce sync.Once
	closeErr error
	wg       sync.WaitGroup
}

// NewRegistry 创建 Kubernetes EndpointSlice 服务发现客户端。
func NewRegistry(opts ...Option) (*Registry, error) {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	b, err := registryk8s.New(toRegistryConfig(o))
	if err != nil {
		return nil, fmt.Errorf("初始化 kubernetes 后端失败: %w", err)
	}
	return newRegistry(b, o.namespace), nil
}

// NewWithClient 使用外部提供的 kubernetes.Interface 创建服务发现客户端（便于测试与自定义配置）。
func NewWithClient(client kubernetes.Interface, opts ...Option) (*Registry, error) {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	b, err := registryk8s.NewWithClient(client, toRegistryConfig(o))
	if err != nil {
		return nil, fmt.Errorf("初始化 kubernetes 后端失败: %w", err)
	}
	return newRegistry(b, o.namespace), nil
}

func newRegistry(b *registryk8s.Backend, namespace string) *Registry {
	ctx, cancel := context.WithCancel(context.Background())
	return &Registry{
		backend:   b,
		namespace: namespace,
		ctx:       ctx,
		cancel:    cancel,
		watches:   make(map[string]*watchEntry),
	}
}

func toRegistryConfig(o *options) registryk8s.Config {
	return registryk8s.Config{
		Kubeconfig:    o.kubeconfig,
		Namespace:     o.namespace,
		PortName:      o.portName,
		LabelSelector: o.labelSelector,
		ResyncPeriod:  o.resyncPeriod,
		Timeout:       o.timeout,
	}
}

// Register 在 Kubernetes 中由 EndpointSlice Controller 托管，固定返回 sdk.ErrRegistrationNotSupported。
func (r *Registry) Register(context.Context, sdk.ServiceInstance) (sdk.ServiceInstance, error) {
	return sdk.ServiceInstance{}, sdk.ErrRegistrationNotSupported
}

// Deregister 在 Kubernetes 中由 EndpointSlice Controller 托管，固定返回 sdk.ErrRegistrationNotSupported。
func (r *Registry) Deregister(context.Context, sdk.ServiceInstance) error {
	return sdk.ErrRegistrationNotSupported
}

// SetStatus 在 Kubernetes 中通过 Pod readinessProbe 控制流量，固定返回 sdk.ErrRegistrationNotSupported。
func (r *Registry) SetStatus(context.Context, sdk.ServiceInstance, string) error {
	return sdk.ErrRegistrationNotSupported
}

// GetInstances 返回按服务名持续同步更新的动态实例集。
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

// SubscribeInstances 返回动态实例集与释放回调；引用计数归零且未被 GetInstances 固定时释放订阅。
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

	sub, err := r.backend.Subscribe(ctx, registry.Scope{
		Namespace: r.namespace,
		Protocol:  registry.HTTP,
		Name:      w.name,
	})
	if err != nil {
		w.mu.Lock()
		w.err = fmt.Errorf("订阅 kubernetes 服务 %q 失败: %w", w.name, err)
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
			Name:     v.Name,
			ID:       v.ID,
			Host:     host,
			Port:     port,
			Weight:   v.Weight,
			Version:  v.Version,
			Status:   sdk.StatusUp,
			Metadata: v.Metadata,
		})
	}
	return result
}

// Close 停止 Informer，等待所有订阅协程退出后释放资源。
func (r *Registry) Close() error {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.cancel()
		r.watches = nil
		r.mu.Unlock()

		r.wg.Wait()
		r.closeErr = r.backend.Close()
	})
	return r.closeErr
}
