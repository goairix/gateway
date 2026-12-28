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

	"github.com/goairix/gateway/internal/discovery"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sdiscovery "k8s.io/client-go/discovery"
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

func init() {
	discovery.Register("k8s", func(raw any) (discovery.Discovery, error) {
		cfg, ok := raw.(*Config)
		if !ok || cfg == nil {
			return nil, errors.New("缺少 k8s 服务发现配置")
		}
		return New(cfg)
	})
}

// Config 描述 Kubernetes EndpointSlice 服务发现配置。
type Config = discovery.K8sConfig

// Discovery 基于 Kubernetes EndpointSlice Informer 的实时服务发现实现。
type Discovery struct {
	client    kubernetes.Interface
	namespace string
	portName  string
	informer  cache.SharedIndexInformer
	cache     *discovery.Cache

	stopCh      chan struct{}
	done        chan struct{}
	rebuildCh   chan struct{}
	rebuildDone chan struct{}
	synced      atomic.Bool
	stopMu      sync.Once
}

// New 创建 Kubernetes EndpointSlice 服务发现并等待初始缓存同步完成。
func New(cfg *Config) (*Discovery, error) {
	if cfg == nil {
		return nil, errors.New("缺少 k8s 服务发现配置")
	}
	var (
		restCfg *rest.Config
		err     error
	)
	if strings.TrimSpace(cfg.Kubeconfig) != "" {
		restCfg, err = clientcmd.BuildConfigFromFlags("", cfg.Kubeconfig)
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
	return NewWithClient(client, cfg)
}

// NewWithClient 使用外部提供的 kubernetes.Interface 创建服务发现（便于测试和自定义客户端）。
func NewWithClient(client kubernetes.Interface, cfg *Config) (*Discovery, error) {
	if client == nil {
		return nil, errors.New("kubernetes client 不能为空")
	}
	if cfg == nil {
		cfg = &Config{}
	}
	resync := cfg.ResyncPeriod
	if resync <= 0 {
		resync = 5 * time.Minute
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}

	var opts []informers.SharedInformerOption
	if cfg.Namespace != "" {
		opts = append(opts, informers.WithNamespace(cfg.Namespace))
	}
	if cfg.LabelSelector != "" {
		opts = append(opts, informers.WithTweakListOptions(func(lo *metav1.ListOptions) {
			lo.LabelSelector = cfg.LabelSelector
		}))
	}

	factory := informers.NewSharedInformerFactoryWithOptions(client, resync, opts...)
	informer := factory.Discovery().V1().EndpointSlices().Informer()

	d := &Discovery{
		client:      client,
		namespace:   cfg.Namespace,
		portName:    cfg.PortName,
		informer:    informer,
		cache:       discovery.NewCache("k8s"),
		stopCh:      make(chan struct{}),
		done:        make(chan struct{}),
		rebuildCh:   make(chan struct{}, 1),
		rebuildDone: make(chan struct{}),
	}

	signalRebuild := func() {
		// 初始同步完成前跳过；同步完成后通过 1-buffer 通道合并突发事件，避免阻塞 Informer 事件协程。
		if !d.synced.Load() {
			return
		}
		select {
		case d.rebuildCh <- struct{}{}:
		default:
		}
	}
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { signalRebuild() },
		UpdateFunc: func(oldObj, newObj any) {
			// 过滤 Resync 带来的无变更空更新，消除周期性全集群 O(N) 重建。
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
		defer close(d.done)
		informer.Run(d.stopCh)
	}()

	go func() {
		defer close(d.rebuildDone)
		for {
			select {
			case <-d.stopCh:
				return
			case <-d.rebuildCh:
				d.rebuild()
			}
		}
	}()

	syncCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced) {
		_ = d.Stop()
		return nil, errors.New("等待 kubernetes EndpointSlice 缓存同步超时")
	}
	d.synced.Store(true)
	d.rebuild()
	return d, nil
}

func (d *Discovery) rebuild() {
	objs := d.informer.GetStore().List()
	grouped := make(map[string][]discovery.ServiceInstance)
	bareNamespaces := make(map[string]map[string]struct{})
	bareInstances := make(map[string][]discovery.ServiceInstance)

	for _, obj := range objs {
		slice, ok := obj.(*discoveryv1.EndpointSlice)
		if !ok || slice == nil {
			continue
		}
		serviceName := slice.Labels[discoveryv1.LabelServiceName]
		if serviceName == "" {
			continue
		}
		port := resolvePort(slice.Ports, d.portName)
		if port <= 0 {
			continue
		}
		weight := parseAnnotationInt(slice.Annotations, annotationWeight, 1)
		version := slice.Annotations[annotationVersion]

		var instances []discovery.ServiceInstance
		for _, ep := range slice.Endpoints {
			status := endpointStatus(ep.Conditions)
			zone := ""
			if ep.Zone != nil {
				zone = *ep.Zone
			}
			for _, addr := range ep.Addresses {
				if addr == "" {
					continue
				}
				// 包含 addr 避免双栈（IPv4+IPv6）Pod 生成重复实例 ID。
				id := fmt.Sprintf("%s/%s:%d", slice.Namespace, addr, port)
				if ep.TargetRef != nil && ep.TargetRef.Name != "" {
					id = fmt.Sprintf("%s/%s/%s:%d", slice.Namespace, ep.TargetRef.Name, addr, port)
				}
				meta := map[string]string{
					"namespace": slice.Namespace,
				}
				if zone != "" {
					meta["zone"] = zone
				}
				if version != "" {
					meta["version"] = version
				}
				instances = append(instances, discovery.ServiceInstance{
					ID:       id,
					Name:     serviceName,
					Host:     addr,
					Port:     port,
					Weight:   weight,
					Version:  version,
					Status:   status,
					Metadata: meta,
				})
			}
		}

		if d.namespace != "" || slice.Namespace == "" {
			grouped[serviceName] = append(grouped[serviceName], instances...)
			continue
		}
		// 全命名空间模式始终按 FQN（service.namespace）索引；仅当同名短服务在全集群唯一命名空间出现时才建立短名别名，防止跨租户流量劫持。
		fqn := serviceName + "." + slice.Namespace
		grouped[fqn] = append(grouped[fqn], instances...)
		if bareNamespaces[serviceName] == nil {
			bareNamespaces[serviceName] = make(map[string]struct{})
		}
		bareNamespaces[serviceName][slice.Namespace] = struct{}{}
		bareInstances[serviceName] = append(bareInstances[serviceName], instances...)
	}

	for svc, nsSet := range bareNamespaces {
		if len(nsSet) == 1 {
			grouped[svc] = bareInstances[svc]
		}
	}

	d.cache.Replace(grouped, true)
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

func endpointStatus(cond discoveryv1.EndpointConditions) string {
	ready := cond.Ready == nil || *cond.Ready
	terminating := cond.Terminating != nil && *cond.Terminating
	serving := cond.Serving != nil && *cond.Serving
	if ready && !terminating {
		return discovery.StatusUp
	}
	if terminating && serving {
		return discovery.StatusDraining
	}
	return discovery.StatusDown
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

// GetSnapshot 获取当前可用实例快照。
func (d *Discovery) GetSnapshot(serviceName string) (discovery.InstanceSnapshot, error) {
	return d.cache.GetSnapshot(serviceName)
}

// GetInstances 返回可用实例副本。
func (d *Discovery) GetInstances(serviceName string) ([]discovery.ServiceInstance, error) {
	return d.cache.GetInstances(serviceName)
}

// Inventory 返回管理面只读清单。
func (d *Discovery) Inventory() discovery.Inventory {
	return d.cache.Inventory()
}

// Ping 检查 Kubernetes API Server 连通性（受 ctx 与 3s 超时约束，避免 API 挂起导致探针协程泄漏）。
func (d *Discovery) Ping(ctx context.Context) error {
	if d.client == nil {
		return errors.New("kubernetes client not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := k8sdiscovery.ToServerVersionInterfaceWithContext(d.client.Discovery()).ServerVersionWithContext(pingCtx)
	return err
}

// Stop 停止 EndpointSlice Informer 与合并重建协程并等待退出。
func (d *Discovery) Stop() error {
	d.stopMu.Do(func() {
		if d.stopCh != nil {
			close(d.stopCh)
		}
		if d.done != nil {
			<-d.done
		}
		if d.rebuildDone != nil {
			<-d.rebuildDone
		}
	})
	return nil
}
