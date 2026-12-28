package discovery

import (
	"fmt"
	"maps"

	"github.com/goairix/gateway/internal/config"
)

// StaticDiscovery 基于静态配置文件的服务发现实现
type StaticDiscovery struct {
	instances map[string][]ServiceInstance
}

// NewStaticDiscovery 从静态配置创建服务发现实例
func NewStaticDiscovery(cfg *config.StaticDiscoveryConfig) *StaticDiscovery {
	instances := make(map[string][]ServiceInstance)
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
	return InstanceSnapshot{instances: instances, immutable: true}, nil
}

// GetInstances 返回独立副本，以保持静态源只读。
func (d *StaticDiscovery) GetInstances(serviceName string) ([]ServiceInstance, error) {
	snapshot, err := d.GetSnapshot(serviceName)
	if err != nil {
		return nil, err
	}
	return snapshot.cloneInstances(), nil
}

// Watch 静态配置不支持动态监听，直接返回 nil
func (d *StaticDiscovery) Watch(serviceName string, callback func([]ServiceInstance)) error {
	return nil
}

// Stop 静态配置无需清理资源
func (d *StaticDiscovery) Stop() error {
	return nil
}
