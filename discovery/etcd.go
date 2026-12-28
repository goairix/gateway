package discovery

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/registry"
	registryetcd "github.com/goairix/registry/backend/etcd"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type serviceInstances struct {
	all []ServiceInstance
	up  InstanceSnapshot
}

func newServiceInstances(all []ServiceInstance) serviceInstances {
	up := make([]ServiceInstance, 0, len(all))
	for _, inst := range all {
		if inst.IsAvailable() {
			up = append(up, inst)
		}
	}
	return serviceInstances{all: all, up: InstanceSnapshot{instances: up, immutable: true}}
}

// EtcdDiscovery 保存 HTTP 实例清单及转发使用的可用实例快照。
type EtcdDiscovery struct {
	backend *registryetcd.Backend
	scope   registry.Scope // 订阅和健康探针共用同一权限范围。
	sub     registry.Subscription
	done    chan struct{}

	mu        sync.RWMutex
	instances map[string]serviceInstances
	available bool
}

// NewEtcdDiscovery 订阅整个 HTTP 命名空间，首次加载失败时返回错误。
func NewEtcdDiscovery(cfg *config.EtcdConfig) (*EtcdDiscovery, error) {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	b, err := registryetcd.New(clientv3.Config{Endpoints: cfg.Endpoints, DialTimeout: timeout, Username: cfg.Username, Password: cfg.Password}, 0)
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
	d := &EtcdDiscovery{backend: b, scope: scope, sub: sub, done: make(chan struct{})}
	d.apply(sub.Initial())
	go func() {
		defer close(d.done)
		for s := range sub.Updates() {
			d.apply(s)
		}
	}()
	return d, nil
}

func (d *EtcdDiscovery) apply(snapshot registry.Snapshot) {
	// Watch 更新可合并，故障快照中可能携带本节点尚未收到的最近一次成功结果。
	if snapshot.Err != nil && snapshot.Instances == nil {
		d.mu.Lock()
		d.available = false
		d.mu.Unlock()
		return
	}
	grouped := make(map[string][]ServiceInstance)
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
			status = StatusUp
		}
		grouped[v.Name] = append(grouped[v.Name], ServiceInstance{Name: v.Name, ID: v.ID, Host: host, Port: port,
			Weight: v.Weight, Version: v.Version, Status: status, RegisteredAt: registeredAt, Metadata: v.Metadata})
	}
	services := make(map[string]serviceInstances, len(grouped))
	for name, all := range grouped {
		services[name] = newServiceInstances(all)
	}
	d.mu.Lock()
	d.instances = services
	d.available = snapshot.Err == nil
	d.mu.Unlock()
}

// GetSnapshot 获取当前可用实例，注册信息变动时发布新快照。
func (d *EtcdDiscovery) GetSnapshot(serviceName string) (InstanceSnapshot, error) {
	d.mu.RLock()
	service, ok := d.instances[serviceName]
	d.mu.RUnlock()
	if !ok {
		return InstanceSnapshot{}, fmt.Errorf("服务 %q 未找到", serviceName)
	}
	if service.up.Len() == 0 {
		return InstanceSnapshot{}, fmt.Errorf("服务 %q 无可用实例", serviceName)
	}
	return service.up, nil
}

// GetInstances 返回可用实例及其元数据的独立副本。
func (d *EtcdDiscovery) GetInstances(serviceName string) ([]ServiceInstance, error) {
	snapshot, err := d.GetSnapshot(serviceName)
	if err != nil {
		return nil, err
	}
	return snapshot.cloneInstances(), nil
}

// Watch 监听指定服务的实例变更（当前通过全局 Watch 实现，此方法预留）
func (d *EtcdDiscovery) Watch(_ string, _ func([]ServiceInstance)) error {
	// 全局订阅已覆盖所有服务的变更监听
	return nil
}

// Stop 释放订阅并关闭后端。
func (d *EtcdDiscovery) Stop() error {
	d.sub.Close()
	<-d.done
	return d.backend.Close()
}

// Ping 检测 etcd 连接是否可用。
func (d *EtcdDiscovery) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return d.backend.PingScope(ctx, d.scope)
}
