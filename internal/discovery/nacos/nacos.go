package nacos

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
	registrynacos "github.com/goairix/registry/backend/nacos"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
)

func init() {
	discovery.Register("nacos", func(raw any) (discovery.Discovery, error) {
		cfg, ok := raw.(*Config)
		if !ok || cfg == nil {
			return nil, errors.New("缺少 nacos 服务发现配置")
		}
		return New(cfg)
	})
}

// Config 描述 Nacos 服务发现配置（兼容 Nacos v2 / v3 gRPC 协议）。
type Config = discovery.NacosConfig

// Discovery 基于 github.com/goairix/registry/backend/nacos 的 HTTP 服务发现适配器。
type Discovery struct {
	backend *registrynacos.Backend
	scope   registry.Scope
	sub     registry.Subscription
	done    chan struct{}
	stopMu  sync.Once

	cache     *discovery.Cache
	cacheOnce sync.Once
}

// New 创建 Nacos 服务发现实例并完成首次同步与订阅。
func New(cfg *Config) (*Discovery, error) {
	if cfg == nil || len(cfg.Addresses) == 0 {
		return nil, errors.New("nacos addresses 不能为空")
	}
	b, err := registrynacos.New(toRegistryConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("初始化 nacos 后端失败: %w", err)
	}
	return startDiscovery(b, cfg)
}

func newWithClient(client naming_client.INamingClient, cfg *Config) (*Discovery, error) {
	if cfg == nil {
		cfg = &Config{}
	}
	b, err := registrynacos.NewWithClient(client, toRegistryConfig(cfg))
	if err != nil {
		return nil, fmt.Errorf("初始化 nacos 后端失败: %w", err)
	}
	return startDiscovery(b, cfg)
}

func toRegistryConfig(cfg *Config) registrynacos.Config {
	return registrynacos.Config{
		Addresses:       cfg.Addresses,
		NamespaceID:     cfg.NamespaceID,
		GroupName:       cfg.GroupName,
		Clusters:        cfg.Clusters,
		Services:        cfg.Services,
		Username:        cfg.Username,
		Password:        cfg.Password,
		AccessKey:       cfg.AccessKey,
		SecretKey:       cfg.SecretKey,
		Timeout:         cfg.Timeout,
		RefreshInterval: cfg.RefreshInterval,
		LogLevel:        cfg.LogLevel,
		LogDir:          cfg.LogDir,
		CacheDir:        cfg.CacheDir,
	}
}

func startDiscovery(b *registrynacos.Backend, cfg *Config) (*Discovery, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	scope := registry.Scope{Namespace: cfg.GroupName, Protocol: registry.HTTP}
	sub, err := b.Subscribe(ctx, scope)
	if err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("首次同步 nacos 服务失败: %w", err)
	}
	d := &Discovery{
		backend: b,
		scope:   scope,
		sub:     sub,
		done:    make(chan struct{}),
		cache:   discovery.NewCache("nacos"),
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
			d.cache = discovery.NewCache("nacos")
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
		registeredAt := ""
		if !v.RegisteredAt.IsZero() {
			registeredAt = v.RegisteredAt.Format(time.RFC3339Nano)
		}
		status := v.Status
		if status == "" {
			status = discovery.StatusUp
		}
		grouped[v.Name] = append(grouped[v.Name], discovery.ServiceInstance{
			ID:           v.ID,
			Name:         v.Name,
			Host:         host,
			Port:         port,
			Weight:       v.Weight,
			Version:      v.Version,
			Status:       status,
			RegisteredAt: registeredAt,
			Metadata:     v.Metadata,
		})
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

// Ping 检查 Nacos 服务列表查询是否可达。
func (d *Discovery) Ping(ctx context.Context) error {
	if d.backend == nil {
		return errors.New("nacos backend not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return d.backend.PingScope(ctx, d.scope)
}

// Stop 释放订阅并关闭 Nacos 后端。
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
