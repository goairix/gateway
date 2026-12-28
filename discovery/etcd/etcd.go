package etcd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/goairix/gateway/discovery"
	"github.com/goairix/registry"
	registryetcd "github.com/goairix/registry/backend/etcd"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func init() {
	discovery.Register("etcd", func(raw any) (discovery.Discovery, error) {
		cfg, ok := raw.(*Config)
		if !ok || cfg == nil {
			return nil, errors.New("缺少 etcd 服务发现配置")
		}
		return New(cfg)
	})
}

// Config 描述 etcd 服务发现配置。
type Config struct {
	Endpoints []string             `mapstructure:"endpoints"`
	Prefix    string               `mapstructure:"prefix"`
	Timeout   time.Duration        `mapstructure:"timeout"`
	Username  string               `mapstructure:"username"`
	Password  string               `mapstructure:"password"`
	TLS       *discovery.TLSConfig `mapstructure:"tls,omitempty"`
}

// Discovery 保存 etcd HTTP 实例清单及转发使用的可用实例快照。
type Discovery struct {
	backend *registryetcd.Backend
	scope   registry.Scope // 订阅和健康探针共用同一权限范围。
	sub     registry.Subscription
	done    chan struct{}
	stopMu  sync.Once

	cache *discovery.Cache
}

// New 订阅整个 HTTP 命名空间，首次加载失败时返回错误。
func New(cfg *Config) (*Discovery, error) {
	if cfg == nil || len(cfg.Endpoints) == 0 {
		return nil, errors.New("etcd endpoints 不能为空")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	tlsCfg, err := cfg.TLS.BuildTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("构建 etcd TLS 配置失败: %w", err)
	}
	b, err := registryetcd.New(clientv3.Config{
		Endpoints:   cfg.Endpoints,
		DialTimeout: timeout,
		Username:    cfg.Username,
		Password:    cfg.Password,
		TLS:         tlsCfg,
	}, 0)
	if err != nil {
		return nil, fmt.Errorf("连接 etcd 失败: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	scope := registry.Scope{Namespace: cfg.Prefix, Protocol: registry.HTTP}
	sub, err := b.Subscribe(ctx, scope)
	if err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("加载 etcd 服务实例失败: %w", err)
	}
	d := &Discovery{
		backend: b,
		scope:   scope,
		sub:     sub,
		done:    make(chan struct{}),
		cache:   discovery.NewCache("etcd"),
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
	if d.cache == nil {
		d.cache = discovery.NewCache("etcd")
	}
	return d.cache
}

func (d *Discovery) apply(snapshot registry.Snapshot) {
	cache := d.ensureCache()
	// Watch 更新可合并，故障快照中可能携带本节点尚未收到的最近一次成功结果。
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
			Name:         v.Name,
			ID:           v.ID,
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

// GetSnapshot 获取当前可用实例，注册信息变动时发布新快照。
func (d *Discovery) GetSnapshot(serviceName string) (discovery.InstanceSnapshot, error) {
	return d.ensureCache().GetSnapshot(serviceName)
}

// GetInstances 返回可用实例及其元数据的独立副本。
func (d *Discovery) GetInstances(serviceName string) ([]discovery.ServiceInstance, error) {
	return d.ensureCache().GetInstances(serviceName)
}

// Inventory 返回用于管理面的只读排序清单。
func (d *Discovery) Inventory() discovery.Inventory {
	return d.ensureCache().Inventory()
}

// Stop 释放订阅并关闭后端（幂等且对零值安全）。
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

// Ping 检测 etcd 连接是否可用。
func (d *Discovery) Ping(ctx context.Context) error {
	if d.backend == nil {
		return errors.New("etcd backend not initialized")
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return d.backend.PingScope(ctx, d.scope)
}
