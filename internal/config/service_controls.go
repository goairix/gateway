package config

import (
	"fmt"
	"strings"

	"github.com/goairix/gateway/internal/discovery"
)

type ServiceControl = discovery.ServiceControl

type InstanceControl = discovery.InstanceControl

func ValidateServiceControls(controls []ServiceControl) error {
	services := make(map[string]bool, len(controls))
	for _, service := range controls {
		if strings.TrimSpace(service.Service) == "" || services[service.Service] {
			return fmt.Errorf("服务管控名称为空或重复: %q", service.Service)
		}
		services[service.Service] = true
		ids := make(map[string]bool, len(service.Instances))
		for _, instance := range service.Instances {
			if strings.TrimSpace(instance.ID) == "" || ids[instance.ID] {
				return fmt.Errorf("服务 %q 实例 ID 为空或重复: %q", service.Service, instance.ID)
			}
			ids[instance.ID] = true
			if instance.Weight != nil && *instance.Weight < 0 {
				return fmt.Errorf("服务 %q 实例 %q 权重不能为负", service.Service, instance.ID)
			}
		}
	}
	return nil
}

func validateStaticControlIDs(d *StaticDiscoveryConfig) error {
	if d == nil {
		return nil
	}
	for service, instances := range d.Services {
		ids := make(map[string]bool, len(instances))
		for _, inst := range instances {
			id := inst.ControlID()
			explicit := inst.ID != ""
			wasExplicit, exists := ids[id]
			if strings.TrimSpace(id) == "" || (exists && (wasExplicit || explicit)) {
				return fmt.Errorf("静态服务 %q 实例管控 ID 为空或重复: %q", service, id)
			}
			ids[id] = explicit
		}
	}
	return nil
}
