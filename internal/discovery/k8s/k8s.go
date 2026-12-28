package k8s

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/registry"
	registryk8s "github.com/goairix/registry/backend/k8s"
	"k8s.io/client-go/kubernetes"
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

// Discovery 基于 github.com/goairix/registry/backend/k8s 的只读服务发现适配器。
type Discovery struct {
	backend   *registryk8s.Backend
	namespace string
	sub       registry.Subscription
	done      chan struct{}
	stopMu    sync.Once

	cache     *discovery.Cache
	cacheOnce sync.Once
}

// New 创建 Kubernetes EndpointSlice 服务发现并等待初始缓存同步完成。
func New(cfg *Config) (*Discovery, error) {
	if cfg == nil {
		return nil, errors.New("缺少 k8s 服务发现配置")
	}
	b, err := registryk8s.New(toRegistryConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("初始化 kubernetes 后端失败: %w", err)
	}
	return startDiscovery(b, cfg)
}

// NewWithClient 使用外部提供的 kubernetes.Interface 创建服务发现（便于测试和自定义客户端）。
func NewWithClient(client kubernetes.Interface, cfg *Config) (*Discovery, error) {
	if cfg == nil {
		cfg = &Config{}
	}
	b, err := registryk8s.NewWithClient(client, toRegistryConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("初始化 kubernetes 后端失败: %w", err)
	}
	return startDiscovery(b, cfg)
}

func toRegistryConfig(cfg *Config) registryk8s.Config {
	return registryk8s.Config{
		Kubeconfig:    cfg.Kubeconfig,
		Namespace:     cfg.Namespace,
		PortName:      cfg.PortName,
		LabelSelector: cfg.LabelSelector,
		ResyncPeriod:  cfg.ResyncPeriod,
		Timeout:       cfg.Timeout,
	}
}

func startDiscovery(b *registryk8s.Backend, cfg *Config) (*Discovery, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	sub, err := b.Subscribe(ctx, registry.Scope{Namespace: cfg.Namespace, Protocol: registry.HTTP})
	if err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("订阅 kubernetes EndpointSlice 失败: %w", err)
	}
	d := &Discovery{
		backend:   b,
		namespace: cfg.Namespace,
		sub:       sub,
		done:      make(chan struct{}),
		cache:     discovery.NewCache("k8s"),
	}
	d.apply(sub.Initial())
	go func() {
		defer close(d.done)
		for s := range sub.Updates() {
			d.apply(s)
		}
	}()
	return d, nil
}

func (d *Discovery) ensureCache() *discovery.Cache {
	d.cacheOnce.Do(func() {
		if d.cache == nil {
			d.cache = discovery.NewCache("k8s")
		}
	})
	return d.cache
}

func (d *Discovery) apply(snapshot registry.Snapshot) {
	cache := d.ensureCache()
	if snapshot.Err != nil && snapshot.Instances == nil {
		cache.SetAvailable(false)
		return
	}

	grouped := make(map[string][]discovery.ServiceInstance)
	bareNamespaces := make(map[string]map[string]struct{})
	bareInstances := make(map[string][]discovery.ServiceInstance)

	for _, v := range snapshot.Instances {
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
		status := v.Status
		if status == "" {
			status = discovery.StatusUp
		}
		inst := discovery.ServiceInstance{
			ID:       v.ID,
			Name:     v.Name,
			Host:     host,
			Port:     port,
			Weight:   v.Weight,
			Version:  v.Version,
			Status:   status,
			Metadata: v.Metadata,
		}

		if d.namespace != "" || v.Namespace == "" {
			grouped[v.Name] = append(grouped[v.Name], inst)
			continue
		}
		// 全命名空间模式始终按 FQN（service.namespace）索引；仅当同名短服务在全集群唯一命名空间出现时才建立短名别名，防止跨租户流量劫持。
		fqn := v.Name + "." + v.Namespace
		grouped[fqn] = append(grouped[fqn], inst)
		if bareNamespaces[v.Name] == nil {
			bareNamespaces[v.Name] = make(map[string]struct{})
		}
		bareNamespaces[v.Name][v.Namespace] = struct{}{}
		bareInstances[v.Name] = append(bareInstances[v.Name], inst)
	}

	for svc, nsSet := range bareNamespaces {
		if len(nsSet) == 1 && (d.backend == nil || !d.backend.IsBareNameAmbiguous(svc)) {
			grouped[svc] = bareInstances[svc]
		}
	}
	cache.Replace(grouped, snapshot.Err == nil)
}

// GetSnapshot 获取当前可用实例快照。
func (d *Discovery) GetSnapshot(serviceName string) (discovery.InstanceSnapshot, error) {
	return d.ensureCache().GetSnapshot(serviceName)
}

// GetInstances 返回可用实例副本。
func (d *Discovery) GetInstances(serviceName string) ([]discovery.ServiceInstance, error) {
	return d.ensureCache().GetInstances(serviceName)
}

// Inventory 返回管理面只读清单。
func (d *Discovery) Inventory() discovery.Inventory {
	return d.ensureCache().Inventory()
}

// Ping 检查 Kubernetes API Server 连通性。
func (d *Discovery) Ping(ctx context.Context) error {
	if d.backend == nil {
		return errors.New("kubernetes backend not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return d.backend.Ping(ctx)
}

// Stop 释放订阅并停止 EndpointSlice Informer。
func (d *Discovery) Stop() error {
	var err error
	d.stopMu.Do(func() {
		if d.sub != nil {
			d.sub.Close()
		}
		if d.done != nil {
			<-d.done
		}
		if d.backend != nil {
			err = d.backend.Close()
		}
	})
	return err
}
