package discovery

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"strconv"
)

func init() {
	Register("static", func(raw any) (Discovery, error) {
		cfg, ok := raw.(*StaticConfig)
		if !ok || cfg == nil {
			return nil, errors.New("缺少静态服务发现配置")
		}
		return NewStaticDiscovery(cfg), nil
	})
}

// StaticConfig 静态服务发现配置
type StaticConfig struct {
	Services map[string][]StaticInstance `mapstructure:"services"`
}

// StaticInstance 静态服务实例配置
type StaticInstance struct {
	ID       string            `mapstructure:"id"` // 可选的稳定管控标识，缺省使用 host:port
	Host     string            `mapstructure:"host"`
	Port     int               `mapstructure:"port"`
	Weight   int               `mapstructure:"weight"`
	Metadata map[string]string `mapstructure:"metadata,omitempty"`
}

// ControlID stays stable when nodes list the same static endpoints in different orders.
func (inst StaticInstance) ControlID() string {
	if inst.ID != "" {
		return inst.ID
	}
	return net.JoinHostPort(inst.Host, strconv.Itoa(inst.Port))
}

// StaticDiscovery 基于静态配置文件的服务发现实现
type StaticDiscovery struct {
	instances map[string][]ServiceInstance
}

// NewStaticDiscovery 从静态配置创建服务发现实例
func NewStaticDiscovery(cfg *StaticConfig) *StaticDiscovery {
	instances := make(map[string][]ServiceInstance)
	if cfg == nil {
		return &StaticDiscovery{instances: instances}
	}
	for name, cfgInstances := range cfg.Services {
		instances[name] = make([]ServiceInstance, 0, len(cfgInstances))
		for i, inst := range cfgInstances {
			instances[name] = append(instances[name], ServiceInstance{
				ControlID: inst.ControlID(),
				ID:        fmt.Sprintf("%s-%d", name, i),
				Name:      name,
				Host:      inst.Host,
				Port:      inst.Port,
				Weight:    inst.Weight,
				Status:    StatusUp,
				Metadata:  maps.Clone(inst.Metadata),
			})
		}
	}
	return &StaticDiscovery{instances: instances}
}

// GetSnapshot 返回当前静态实例的只读视图。
func (d *StaticDiscovery) GetSnapshot(serviceName string) (InstanceSnapshot, error) {
	instances, ok := d.instances[serviceName]
	if !ok || len(instances) == 0 {
		return InstanceSnapshot{}, fmt.Errorf("服务 %q 未找到", serviceName)
	}
	return NewImmutableSnapshot(instances), nil
}

// GetInstances 返回独立副本，以保持静态源只读。
func (d *StaticDiscovery) GetInstances(serviceName string) ([]ServiceInstance, error) {
	snapshot, err := d.GetSnapshot(serviceName)
	if err != nil {
		return nil, err
	}
	return snapshot.CloneInstances(), nil
}

// Inventory 返回用于管理面的只读排序清单。
func (d *StaticDiscovery) Inventory() Inventory {
	inventory := Inventory{Source: "static", Available: true, Services: make([]InventoryService, 0, len(d.instances))}
	for name, instances := range d.instances {
		inventory.Services = append(inventory.Services, NewServiceInventory(name, instances))
	}
	SortInventory(&inventory)
	return inventory
}

// Stop 静态配置无需清理资源
func (d *StaticDiscovery) Stop() error {
	return nil
}
