package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/config"
	"github.com/goairix/gateway/pkg/logger"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// etcdInstance etcd 中存储的服务实例 JSON 结构
type etcdInstance struct {
	ID           string            `json:"id"`
	ServiceName  string            `json:"service_name"`
	Host         string            `json:"host"`
	Port         int               `json:"port"`
	Weight       int               `json:"weight"`
	Version      string            `json:"version,omitempty"`
	Status       string            `json:"status"`
	RegisteredAt string            `json:"registered_at"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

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

// EtcdDiscovery 基于 etcd 的服务发现实现
type EtcdDiscovery struct {
	client  *clientv3.Client
	prefix  string
	timeout time.Duration

	mu        sync.RWMutex
	instances map[string]serviceInstances
	available bool // etcd 是否可用

	cancel context.CancelFunc // 用于停止所有 Watch goroutine
	wg     sync.WaitGroup     // 等待 Watch goroutine 退出
}

// NewEtcdDiscovery 创建 etcd 服务发现实例，连接 etcd 并加载全量服务实例
func NewEtcdDiscovery(cfg *config.EtcdConfig) (*EtcdDiscovery, error) {
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 5 * time.Second
	}

	prefix := cfg.Prefix
	if prefix == "" {
		prefix = "/services"
	}
	// 确保 prefix 以 / 结尾，便于前缀查询
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	client, err := clientv3.New(clientv3.Config{
		Endpoints:   cfg.Endpoints,
		DialTimeout: timeout,
		Username:    cfg.Username,
		Password:    cfg.Password,
	})
	if err != nil {
		return nil, fmt.Errorf("连接 etcd 失败: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	d := &EtcdDiscovery{
		client:    client,
		prefix:    prefix,
		timeout:   timeout,
		instances: make(map[string]serviceInstances),
		available: true,
		cancel:    cancel,
	}

	// 加载全量实例
	if err = d.loadAll(ctx, timeout); err != nil {
		cancel()
		_ = client.Close()
		return nil, fmt.Errorf("加载 etcd 服务实例失败: %w", err)
	}

	// 展示已注册的可用服务实例
	d.mu.RLock()
	hasAvailable := false
	for name, instances := range d.instances {
		for _, inst := range instances.up.instances {
			hasAvailable = true
			logger.Info(ctx, "已注册服务实例",
				logger.AddField("service", name),
				logger.AddField("instance", inst.ID),
				logger.AddField("addr", inst.Addr()),
			)
		}
	}
	if !hasAvailable {
		logger.Info(ctx, "当前无可用的服务实例")
	}
	d.mu.RUnlock()

	// 启动全局 Watch
	d.wg.Add(1)
	go d.watchAll(ctx)

	// 启动 etcd 心跳探测
	d.wg.Add(1)
	go d.heartbeat(ctx)

	return d, nil
}

// loadAll 通过前缀 Get 加载所有服务实例到本地缓存
func (d *EtcdDiscovery) loadAll(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := d.client.Get(ctx, d.prefix, clientv3.WithPrefix())
	if err != nil {
		return fmt.Errorf("前缀查询 etcd 失败: %w", err)
	}

	instances := make(map[string][]ServiceInstance)
	for _, kv := range resp.Kvs {
		serviceName, instanceID := d.parseKey(string(kv.Key))
		if serviceName == "" {
			continue
		}

		inst, err := d.parseValue(serviceName, instanceID, kv.Value)
		if err != nil {
			logger.Warn(ctx, "解析 etcd 服务实例失败",
				logger.AddField("key", string(kv.Key)),
				logger.ErrorField(err),
			)
			continue
		}
		instances[serviceName] = append(instances[serviceName], inst)
	}

	services := make(map[string]serviceInstances, len(instances))
	for name, all := range instances {
		services[name] = newServiceInstances(all)
	}

	d.mu.Lock()
	d.instances = services
	d.mu.Unlock()

	return nil
}

// parseKey 从 etcd key 中解析出 serviceName 和 instanceID
// key 格式: {prefix}{serviceName}/{instanceID}
func (d *EtcdDiscovery) parseKey(key string) (serviceName, instanceID string) {
	// 去掉前缀
	rel := strings.TrimPrefix(key, d.prefix)
	parts := strings.SplitN(rel, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", ""
	}
	return parts[0], parts[1]
}

// parseValue 将 etcd value（JSON）解析为 ServiceInstance
func (d *EtcdDiscovery) parseValue(serviceName, instanceID string, value []byte) (ServiceInstance, error) {
	var inst etcdInstance
	if err := json.Unmarshal(value, &inst); err != nil {
		return ServiceInstance{}, fmt.Errorf("JSON 反序列化失败: %w", err)
	}
	si := ServiceInstance{
		ID:           instanceID,
		Name:         serviceName,
		Host:         inst.Host,
		Port:         inst.Port,
		Weight:       inst.Weight,
		Version:      inst.Version,
		Status:       inst.Status,
		RegisteredAt: inst.RegisteredAt,
		Metadata:     inst.Metadata,
	}
	// 兼容旧数据：空 Status 默认视为 up
	if si.Status == "" {
		si.Status = StatusUp
	}
	return si, nil
}

// watchAll 通过前缀 Watch 监听所有服务实例变更
func (d *EtcdDiscovery) watchAll(ctx context.Context) {
	defer d.wg.Done()

	watchCh := d.client.Watch(ctx, d.prefix, clientv3.WithPrefix())
	for {
		select {
		case <-ctx.Done():
			return
		case resp, ok := <-watchCh:
			if !ok {
				return
			}
			if resp.Err() != nil {
				logger.Error(ctx, "etcd Watch 错误", logger.ErrorField(resp.Err()))
				continue
			}
			for _, ev := range resp.Events {
				d.handleEvent(ctx, ev)
			}
		}
	}
}

// heartbeat 定期探测 etcd 可用性
// 断连时保留本地缓存继续服务，恢复后重新加载全量数据
func (d *EtcdDiscovery) heartbeat(ctx context.Context) {
	defer d.wg.Done()

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			checkCtx, cancel := context.WithTimeout(ctx, d.timeout)
			_, err := d.client.Get(checkCtx, "heartbeat")
			cancel()

			d.mu.Lock()
			wasAvailable := d.available
			d.mu.Unlock()

			if err != nil && wasAvailable {
				// 可用 -> 不可用
				d.mu.Lock()
				d.available = false
				d.mu.Unlock()
				logger.Error(ctx, "etcd 连接断开，使用本地缓存继续服务", logger.ErrorField(err))

			} else if err == nil && !wasAvailable {
				// 不可用 -> 恢复
				d.mu.Lock()
				d.available = true
				d.mu.Unlock()
				logger.Info(ctx, "etcd 连接恢复，重新同步服务实例")

				if loadErr := d.loadAll(ctx, d.timeout); loadErr != nil {
					logger.Error(ctx, "etcd 恢复后同步服务实例失败", logger.ErrorField(loadErr))
				} else {
					logger.Info(ctx, "etcd 服务实例同步完成")
				}
			}
		}
	}
}

// handleEvent 处理单个 etcd Watch 事件
func (d *EtcdDiscovery) handleEvent(ctx context.Context, ev *clientv3.Event) {
	serviceName, instanceID := d.parseKey(string(ev.Kv.Key))
	if serviceName == "" {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	switch ev.Type {
	case clientv3.EventTypePut:
		inst, err := d.parseValue(serviceName, instanceID, ev.Kv.Value)
		if err != nil {
			logger.Warn(ctx, "解析 etcd Watch 事件失败",
				logger.AddField("key", string(ev.Kv.Key)),
				logger.ErrorField(err),
			)
			return
		}
		// 更新或新增实例
		instances := d.instances[serviceName].all
		found := false
		for i, existing := range instances {
			if existing.ID == instanceID {
				instances[i] = inst
				found = true
				break
			}
		}
		if found {
			d.instances[serviceName] = newServiceInstances(instances)
			logger.Info(ctx, "服务实例已更新",
				logger.AddField("service", serviceName),
				logger.AddField("instance", instanceID),
				logger.AddField("status", inst.Status),
			)
		} else {
			d.instances[serviceName] = newServiceInstances(append(instances, inst))
			logger.Info(ctx, "服务实例上线",
				logger.AddField("service", serviceName),
				logger.AddField("instance", instanceID),
				logger.AddField("addr", inst.Addr()),
				logger.AddField("status", inst.Status),
			)
		}

	case clientv3.EventTypeDelete:
		// 删除实例
		instances := d.instances[serviceName].all
		for i, existing := range instances {
			if existing.ID == instanceID {
				d.instances[serviceName] = newServiceInstances(slices.Delete(instances, i, i+1))
				logger.Warn(ctx, "服务实例下线",
					logger.AddField("service", serviceName),
					logger.AddField("instance", instanceID),
				)
				break
			}
		}
		// 如果服务下没有实例了，删除整个 key
		if len(d.instances[serviceName].all) == 0 {
			delete(d.instances, serviceName)
			logger.Warn(ctx, "服务无可用实例", logger.AddField("service", serviceName))
		}
	}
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
	// 全局 watchAll 已覆盖所有服务的变更监听
	return nil
}

// Stop 停止 Watch 并关闭 etcd 客户端
func (d *EtcdDiscovery) Stop() error {
	d.cancel()
	d.wg.Wait()
	return d.client.Close()
}

// Ping 检测 etcd 连接是否可用（实现 health.DiscoveryPinger 接口）
func (d *EtcdDiscovery) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := d.client.Get(ctx, d.prefix, clientv3.WithPrefix(), clientv3.WithKeysOnly(), clientv3.WithLimit(1))
	return err
}
