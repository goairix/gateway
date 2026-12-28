package config

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

type ServiceControl struct {
	Service   string            `json:"service" mapstructure:"service"`
	Paused    bool              `json:"paused" mapstructure:"paused"`
	Instances []InstanceControl `json:"instances" mapstructure:"instances"`
}

type InstanceControl struct {
	ID      string `json:"id" mapstructure:"id"`
	Offline bool   `json:"offline" mapstructure:"offline"`
	Weight  *int   `json:"weight,omitempty" mapstructure:"weight"`
}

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

// ControlID stays stable when nodes list the same static endpoints in different orders.
func (inst StaticInstanceConfig) ControlID() string {
	if inst.ID != "" {
		return inst.ID
	}
	return net.JoinHostPort(inst.Host, strconv.Itoa(inst.Port))
}

func (d *StaticDiscoveryConfig) validateControlIDs() error {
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
