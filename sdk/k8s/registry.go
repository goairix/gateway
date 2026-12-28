package k8s

import (
	"context"
	"fmt"
	"maps"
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
	set         *sdk.InstanceSet
	sub         registry.Subscription
	done        chan struct{}
	pinned      bool
	subscribers int
}

// Registry 基于 github.com/goairix/registry/backend/k8s 实现 gateway SDK 的只读服务发现。
//
// 在 Kubernetes 环境中，Pod 的上下线与摘流由 kubelet readinessProbe 与 EndpointSlice Controller 托管，
// 因此 Register / Deregister / SetStatus 均返回 sdk.ErrRegistrationNotSupported。
type Registry struct {
	backend   *registryk8s.Backend
	namespace string

	mu       sync.RWMutex
	watchMu  sync.Mutex
	watches  map[string]*watchEntry
	closed   bool
	stopOnce sync.Once
	closeErr error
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
	return &Registry{
		backend:   b,
		namespace: o.namespace,
		watches:   make(map[string]*watchEntry),
	}, nil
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
	return &Registry{
		backend:   b,
		namespace: o.namespace,
		watches:   make(map[string]*watchEntry),
	}, nil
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
	set, _, err := r.acquireWatch(ctx, serviceName, true)
	return set, err
}

// SubscribeInstances 返回动态实例集与释放回调；引用计数归零且未被 GetInstances 固定时释放订阅。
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
		Namespace: r.namespace,
		Protocol:  registry.HTTP,
		Name:      serviceName,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("订阅 kubernetes 服务 %q 失败: %w", serviceName, err)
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
			Name:     v.Name,
			ID:       v.ID,
			Host:     host,
			Port:     port,
			Weight:   v.Weight,
			Version:  v.Version,
			Status:   sdk.StatusUp,
			Metadata: maps.Clone(v.Metadata),
		})
	}
	return result
}

// Close 停止 Informer 并释放所有订阅资源。
func (r *Registry) Close() error {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		watches := make([]*watchEntry, 0, len(r.watches))
		for _, w := range r.watches {
			watches = append(watches, w)
		}
		r.watches = nil
		r.mu.Unlock()

		for _, w := range watches {
			w.sub.Close()
			<-w.done
		}
		r.closeErr = r.backend.Close()
	})
	return r.closeErr
}
