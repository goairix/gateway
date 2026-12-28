package k8s

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/discovery"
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
type Config struct {
	Namespace     string        `mapstructure:"namespace"`      // 为空时监听全部命名空间（支持 service 或 service.namespace 查询）
	Kubeconfig    string        `mapstructure:"kubeconfig"`     // 为空时自动使用 InClusterConfig
	PortName      string        `mapstructure:"port_name"`      // 可选：仅选择指定端口名（如 "http"）
	LabelSelector string        `mapstructure:"label_selector"` // 可选：过滤 EndpointSlice 标签
	ResyncPeriod  time.Duration `mapstructure:"resync_period"`  // Informer Resync 间隔，默认 5m
	Timeout       time.Duration `mapstructure:"timeout"`        // 首次缓存同步超时，默认 10s
}

// Discovery 基于 Kubernetes EndpointSlice Informer 的实时服务发现实现。
type Discovery struct {
	client    kubernetes.Interface
	namespace string
	portName  string
	informer  cache.SharedIndexInformer
	cache     *discovery.Cache

	stopCh chan struct{}
	done   chan struct{}
	stopMu sync.Once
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
		client:    client,
		namespace: cfg.Namespace,
		portName:  cfg.PortName,
		informer:  informer,
		cache:     discovery.NewCache("k8s"),
		stopCh:    make(chan struct{}),
		done:      make(chan struct{}),
	}

	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { d.rebuild() },
		UpdateFunc: func(any, any) { d.rebuild() },
		DeleteFunc: func(any) { d.rebuild() },
	})
	if err != nil {
		return nil, fmt.Errorf("注册 EndpointSlice 事件处理器失败: %w", err)
	}

	go func() {
		defer close(d.done)
		informer.Run(d.stopCh)
	}()

	syncCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced) {
		_ = d.Stop()
		return nil, errors.New("等待 kubernetes EndpointSlice 缓存同步超时")
	}
	d.rebuild()
	return d, nil
}

func (d *Discovery) rebuild() {
	objs := d.informer.GetStore().List()
	grouped := make(map[string][]discovery.ServiceInstance)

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
				id := fmt.Sprintf("%s/%s:%d", slice.Namespace, addr, port)
				if ep.TargetRef != nil && ep.TargetRef.Name != "" {
					id = fmt.Sprintf("%s/%s:%d", slice.Namespace, ep.TargetRef.Name, port)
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

		// 单命名空间模式直接用 serviceName；全命名空间模式同时支持 serviceName 与 serviceName.namespace。
		grouped[serviceName] = append(grouped[serviceName], instances...)
		if d.namespace == "" && slice.Namespace != "" {
			fqn := serviceName + "." + slice.Namespace
			grouped[fqn] = append(grouped[fqn], instances...)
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

// Ping 检查 Kubernetes API Server 连通性。
func (d *Discovery) Ping(_ context.Context) error {
	if d.client == nil {
		return errors.New("kubernetes client not initialized")
	}
	_, err := d.client.Discovery().ServerVersion()
	return err
}

// Stop 停止 EndpointSlice Informer 并等待退出。
func (d *Discovery) Stop() error {
	d.stopMu.Do(func() {
		if d.stopCh != nil {
			close(d.stopCh)
		}
		if d.done != nil {
			<-d.done
		}
	})
	return nil
}
