package consul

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
	registryconsul "github.com/goairix/registry/backend/consul"
)

func init() {
	discovery.Register("consul", func(raw any) (discovery.Discovery, error) {
		cfg, ok := raw.(*Config)
		if !ok || cfg == nil {
			return nil, errors.New("缺少 consul 服务发现配置")
		}
		return New(cfg)
	})
}

// Config 描述 Consul 服务发现配置。
type Config = discovery.ConsulConfig

// Discovery 基于 github.com/goairix/registry/backend/consul 的 HTTP 服务发现适配器。
type Discovery struct {
	backend *registryconsul.Backend
	scope   registry.Scope
	sub     registry.Subscription
	done    chan struct{}
	stopMu  sync.Once

	cache     *discovery.Cache
	cacheOnce sync.Once
}

// New 创建 Consul 服务发现实例并完成首次全量同步。
func New(cfg *Config) (*Discovery, error) {
	if cfg == nil {
		return nil, errors.New("缺少 consul 服务发现配置")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	tlsCfg, err := cfg.TLS.BuildTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("构建 consul TLS 配置失败: %w", err)
	}
	b, err := registryconsul.New(registryconsul.Config{
		Address:         cfg.Address,
		Scheme:          cfg.Scheme,
		Token:           cfg.Token,
		Datacenter:      cfg.Datacenter,
		Namespace:       cfg.Namespace,
		Tag:             cfg.Tag,
		PassingOnly:     cfg.PassingOnly,
		Services:        cfg.Services,
		Timeout:         timeout,
		WaitTime:        cfg.WaitTime,
		RefreshInterval: cfg.RefreshInterval,
		TLS:             tlsCfg,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 consul 后端失败: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	scope := registry.Scope{Namespace: cfg.Namespace, Protocol: registry.HTTP}
	sub, err := b.Subscribe(ctx, scope)
	if err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("首次同步 consul 服务失败: %w", err)
	}

	d := &Discovery{
		backend: b,
		scope:   scope,
		sub:     sub,
		done:    make(chan struct{}),
		cache:   discovery.NewCache("consul"),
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
			d.cache = discovery.NewCache("consul")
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

// Inventory 返回管理面只读服务清单。
func (d *Discovery) Inventory() discovery.Inventory {
	return d.ensureCache().Inventory()
}

// Ping 检查 Consul 集群连通性。
func (d *Discovery) Ping(ctx context.Context) error {
	if d.backend == nil {
		return errors.New("consul backend not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return d.backend.PingScope(ctx, d.scope)
}

// Stop 释放订阅并关闭 Consul 后端。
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
