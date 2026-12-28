package discovery

import (
	"fmt"
	"maps"
	"sync"
)

type serviceEntry struct {
	all []ServiceInstance
	up  InstanceSnapshot
}

func newServiceEntry(all []ServiceInstance) serviceEntry {
	copied := make([]ServiceInstance, len(all))
	up := make([]ServiceInstance, 0, len(all))
	for i, inst := range all {
		inst.Metadata = maps.Clone(inst.Metadata)
		if inst.Status == "" {
			inst.Status = StatusUp
		}
		if inst.Weight <= 0 {
			inst.Weight = 1
		}
		copied[i] = inst
		if inst.IsAvailable() {
			up = append(up, inst)
		}
	}
	return serviceEntry{
		all: copied,
		up:  NewImmutableSnapshot(up),
	}
}

// Cache 为各服务发现后端提供线程安全的只读快照与清单缓存。
type Cache struct {
	source string

	mu        sync.RWMutex
	services  map[string]serviceEntry
	available bool
}

// NewCache 创建指定来源名称的发现缓存。
func NewCache(source string) *Cache {
	return &Cache{
		source:   source,
		services: make(map[string]serviceEntry),
	}
}

// Replace 全量替换缓存中的所有服务实例，并更新后端可用状态。
func (c *Cache) Replace(grouped map[string][]ServiceInstance, available bool) {
	services := make(map[string]serviceEntry, len(grouped))
	for name, all := range grouped {
		services[name] = newServiceEntry(all)
	}
	c.mu.Lock()
	c.services = services
	c.available = available
	c.mu.Unlock()
}

// SetService 更新单个服务的全部实例（会保留其他服务的缓存）。
func (c *Cache) SetService(serviceName string, all []ServiceInstance) {
	entry := newServiceEntry(all)
	c.mu.Lock()
	if c.services == nil {
		c.services = make(map[string]serviceEntry)
	}
	c.services[serviceName] = entry
	c.available = true
	c.mu.Unlock()
}

// RemoveService 从缓存中删除指定服务。
func (c *Cache) RemoveService(serviceName string) {
	c.mu.Lock()
	delete(c.services, serviceName)
	c.mu.Unlock()
}

// SetAvailable 更新后端健康/连通状态，同时保留已有实例快照用于故障容灾。
func (c *Cache) SetAvailable(available bool) {
	c.mu.Lock()
	c.available = available
	c.mu.Unlock()
}

// Available 返回后端最近一次同步是否正常。
func (c *Cache) Available() bool {
	c.mu.RLock()
	ok := c.available
	c.mu.RUnlock()
	return ok
}

// GetSnapshot 返回指定服务当前可用实例的不可变视图。
func (c *Cache) GetSnapshot(serviceName string) (InstanceSnapshot, error) {
	c.mu.RLock()
	entry, ok := c.services[serviceName]
	c.mu.RUnlock()
	if !ok {
		return InstanceSnapshot{}, fmt.Errorf("服务 %q 未找到", serviceName)
	}
	if entry.up.Len() == 0 {
		return InstanceSnapshot{}, fmt.Errorf("服务 %q 无可用实例", serviceName)
	}
	return entry.up, nil
}

// GetInstances 返回指定服务可用实例的独立副本。
func (c *Cache) GetInstances(serviceName string) ([]ServiceInstance, error) {
	snapshot, err := c.GetSnapshot(serviceName)
	if err != nil {
		return nil, err
	}
	return snapshot.CloneInstances(), nil
}

// Inventory 返回用于管理面的只读排序清单。
func (c *Cache) Inventory() Inventory {
	c.mu.RLock()
	inv := Inventory{
		Source:    c.source,
		Available: c.available,
		Services:  make([]InventoryService, 0, len(c.services)),
	}
	for name, entry := range c.services {
		inv.Services = append(inv.Services, NewServiceInventory(name, entry.all))
	}
	c.mu.RUnlock()
	SortInventory(&inv)
	return inv
}
