package k8s

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goairix/gateway/sdk"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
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

// Registry 基于 Kubernetes EndpointSlice Informer 实现 gateway SDK 的只读服务发现。
//
// 在 Kubernetes 环境中，Pod 的上下线与摘流由 kubelet readinessProbe 与 EndpointSlice Controller 托管，
// 因此 Register / Deregister / SetStatus 均返回 sdk.ErrRegistrationNotSupported。
type setEntry struct {
	set         *sdk.InstanceSet
	pinned      bool
	subscribers int
}

type Registry struct {
	namespace string
	portName  string
	informer  cache.SharedIndexInformer

	mu          sync.RWMutex
	sets        map[string]*setEntry
	latest      map[string][]sdk.ServiceInstance
	closed      bool
	synced      atomic.Bool
	stopCh      chan struct{}
	done        chan struct{}
	rebuildCh   chan struct{}
	rebuildDone chan struct{}
	stopOnce    sync.Once
}

// NewRegistry 创建 Kubernetes EndpointSlice 服务发现客户端。
func NewRegistry(opts ...Option) (*Registry, error) {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	var (
		restCfg *rest.Config
		err     error
	)
	if o.kubeconfig != "" {
		restCfg, err = clientcmd.BuildConfigFromFlags("", o.kubeconfig)
	} else {
		restCfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("加载 kubernetes 配置失败: %w", err)
	}
	client, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("创建 kubernetes 客户端失败: %w", err)
	}
	return NewWithClient(client, opts...)
}

// NewWithClient 使用外部提供的 kubernetes.Interface 创建服务发现客户端（便于测试与自定义配置）。
func NewWithClient(client kubernetes.Interface, opts ...Option) (*Registry, error) {
	if client == nil {
		return nil, errors.New("kubernetes client 不能为空")
	}
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}

	var infOpts []informers.SharedInformerOption
	if o.namespace != "" {
		infOpts = append(infOpts, informers.WithNamespace(o.namespace))
	}
	if o.labelSelector != "" {
		infOpts = append(infOpts, informers.WithTweakListOptions(func(lo *metav1.ListOptions) {
			lo.LabelSelector = o.labelSelector
		}))
	}

	factory := informers.NewSharedInformerFactoryWithOptions(client, o.resyncPeriod, infOpts...)
	informer := factory.Discovery().V1().EndpointSlices().Informer()

	r := &Registry{
		namespace: o.namespace,
		portName:  o.portName,
		informer:  informer,
		sets:        make(map[string]*setEntry),
		latest:      make(map[string][]sdk.ServiceInstance),
		stopCh:      make(chan struct{}),
		done:        make(chan struct{}),
		rebuildCh:   make(chan struct{}, 1),
		rebuildDone: make(chan struct{}),
	}

	signalRebuild := func() {
		if !r.synced.Load() {
			return
		}
		select {
		case r.rebuildCh <- struct{}{}:
		default:
		}
	}
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { signalRebuild() },
		UpdateFunc: func(oldObj, newObj any) {
			if oldSlice, ok1 := oldObj.(*discoveryv1.EndpointSlice); ok1 {
				if newSlice, ok2 := newObj.(*discoveryv1.EndpointSlice); ok2 &&
					oldSlice != nil && newSlice != nil &&
					oldSlice.ResourceVersion != "" && oldSlice.ResourceVersion == newSlice.ResourceVersion {
					return
				}
			}
			signalRebuild()
		},
		DeleteFunc: func(any) { signalRebuild() },
	})
	if err != nil {
		return nil, fmt.Errorf("注册 EndpointSlice 事件处理器失败: %w", err)
	}

	go func() {
		defer close(r.done)
		informer.Run(r.stopCh)
	}()

	go func() {
		defer close(r.rebuildDone)
		for {
			select {
			case <-r.stopCh:
				return
			case <-r.rebuildCh:
				r.rebuild()
			}
		}
	}()

	syncCtx, cancel := context.WithTimeout(context.Background(), o.timeout)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced) {
		_ = r.Close()
		return nil, errors.New("等待 kubernetes EndpointSlice 缓存同步超时")
	}
	r.synced.Store(true)
	r.rebuild()
	return r, nil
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
	set, _, err := r.acquireSet(ctx, serviceName, true)
	return set, err
}

// SubscribeInstances 返回动态实例集与释放回调；引用计数归零且未被 GetInstances 固定时释放内存。
func (r *Registry) SubscribeInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, func(), error) {
	return r.acquireSet(ctx, serviceName, false)
}

func (r *Registry) acquireSet(ctx context.Context, serviceName string, pin bool) (*sdk.InstanceSet, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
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
	entry := r.sets[serviceName]
	if entry == nil {
		entry = &setEntry{set: sdk.NewInstanceSet(r.latest[serviceName])}
		r.sets[serviceName] = entry
	}
	if pin {
		entry.pinned = true
		r.mu.Unlock()
		return entry.set, nil, nil
	}
	entry.subscribers++
	r.mu.Unlock()

	release := sync.OnceFunc(func() {
		r.mu.Lock()
		entry.subscribers--
		if entry.subscribers == 0 && !entry.pinned && r.sets[serviceName] == entry {
			delete(r.sets, serviceName)
		}
		r.mu.Unlock()
	})
	return entry.set, release, nil
}

func (r *Registry) rebuild() {
	objs := r.informer.GetStore().List()
	grouped := make(map[string][]sdk.ServiceInstance)
	bareNamespaces := make(map[string]map[string]struct{})
	bareInstances := make(map[string][]sdk.ServiceInstance)

	for _, obj := range objs {
		slice, ok := obj.(*discoveryv1.EndpointSlice)
		if !ok || slice == nil {
			continue
		}
		serviceName := slice.Labels[discoveryv1.LabelServiceName]
		if serviceName == "" {
			continue
		}
		port := resolvePort(slice.Ports, r.portName)
		if port <= 0 {
			continue
		}
		weight := parseAnnotationInt(slice.Annotations, annotationWeight, 1)
		version := slice.Annotations[annotationVersion]

		var readyInstances []sdk.ServiceInstance
		for _, ep := range slice.Endpoints {
			ready := ep.Conditions.Ready == nil || *ep.Conditions.Ready
			terminating := ep.Conditions.Terminating != nil && *ep.Conditions.Terminating
			if !ready || terminating {
				continue
			}
			zone := ""
			if ep.Zone != nil {
				zone = *ep.Zone
			}
			for _, addr := range ep.Addresses {
				if addr == "" {
					continue
				}
				id := fmt.Sprintf("%s/%s:%d", slice.Namespace, addr, port)
				if ep.TargetRef != nil && ep.TargetRef.Name != "" {
					id = fmt.Sprintf("%s/%s/%s:%d", slice.Namespace, ep.TargetRef.Name, addr, port)
				}
				meta := map[string]string{"namespace": slice.Namespace}
				if zone != "" {
					meta["zone"] = zone
				}
				if version != "" {
					meta["version"] = version
				}
				readyInstances = append(readyInstances, sdk.ServiceInstance{
					Name:     serviceName,
					ID:       id,
					Host:     addr,
					Port:     port,
					Weight:   weight,
					Version:  version,
					Status:   sdk.StatusUp,
					Metadata: meta,
				})
			}
		}

		if r.namespace != "" || slice.Namespace == "" {
			grouped[serviceName] = append(grouped[serviceName], readyInstances...)
			continue
		}
		fqn := serviceName + "." + slice.Namespace
		grouped[fqn] = append(grouped[fqn], readyInstances...)
		if bareNamespaces[serviceName] == nil {
			bareNamespaces[serviceName] = make(map[string]struct{})
		}
		bareNamespaces[serviceName][slice.Namespace] = struct{}{}
		bareInstances[serviceName] = append(bareInstances[serviceName], readyInstances...)
	}

	for svc, nsSet := range bareNamespaces {
		if len(nsSet) == 1 {
			grouped[svc] = bareInstances[svc]
		}
	}

	r.mu.Lock()
	r.latest = grouped
	for name, entry := range r.sets {
		entry.set.Update(grouped[name])
	}
	r.mu.Unlock()
}

func resolvePort(ports []discoveryv1.EndpointPort, portName string) int {
	for _, p := range ports {
		if p.Port == nil || *p.Port <= 0 || *p.Port > 65535 {
			continue
		}
		if portName != "" {
			if p.Name != nil && *p.Name == portName {
				return int(*p.Port)
			}
			continue
		}
		return int(*p.Port)
	}
	return 0
}

func parseAnnotationInt(ann map[string]string, key string, fallback int) int {
	if ann == nil {
		return fallback
	}
	if raw := strings.TrimSpace(ann[key]); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return v
		}
	}
	return fallback
}

// Close 停止 Informer 与合并重建协程并释放资源。
func (r *Registry) Close() error {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		close(r.stopCh)
		<-r.done
		<-r.rebuildDone
	})
	return nil
}
