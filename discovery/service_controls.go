package discovery

import (
	"sync/atomic"
)

// ServiceControl 描述针对单个服务的流量管控规则（暂停、实例下线、权重覆盖）。
type ServiceControl struct {
	Service   string            `json:"service" mapstructure:"service"`
	Paused    bool              `json:"paused" mapstructure:"paused"`
	Instances []InstanceControl `json:"instances" mapstructure:"instances"`
}

// InstanceControl 描述针对单个实例的管控覆盖。
type InstanceControl struct {
	ID      string `json:"id" mapstructure:"id"`
	Offline bool   `json:"offline" mapstructure:"offline"`
	Weight  *int   `json:"weight,omitempty" mapstructure:"weight"`
}

type filteredSnapshot struct {
	first  *ServiceInstance
	length int
	view   InstanceSnapshot
}

type serviceControl struct {
	cache     atomic.Pointer[filteredSnapshot]
	paused    bool
	instances map[string]InstanceControl
}

// WithServiceControls applies the active configuration to live discovery results
// before load balancing. A config reload replaces this lookup as a unit.
func WithServiceControls(lookup func(string) (InstanceSnapshot, error), controls []ServiceControl) func(string) (InstanceSnapshot, error) {
	if len(controls) == 0 {
		return lookup
	}
	byService := make(map[string]*serviceControl, len(controls))
	for _, c := range controls {
		instances := make(map[string]InstanceControl, len(c.Instances))
		for _, inst := range c.Instances {
			instances[inst.ID] = inst
		}
		byService[c.Service] = &serviceControl{paused: c.Paused, instances: instances}
	}
	return func(name string) (InstanceSnapshot, error) {
		control := byService[name]
		if control == nil {
			return lookup(name)
		}
		if control.paused {
			return InstanceSnapshot{}, nil
		}
		snapshot, err := lookup(name)
		if err != nil || len(control.instances) == 0 || snapshot.Len() == 0 {
			return snapshot, err
		}
		if !snapshot.immutable {
			return control.apply(snapshot), nil
		}
		first := &snapshot.instances[0]
		if cached := control.cache.Load(); cached != nil && cached.first == first && cached.length == snapshot.Len() {
			return cached.view, nil
		}
		filtered := control.apply(snapshot)
		control.cache.Store(&filteredSnapshot{first, snapshot.Len(), filtered})
		return filtered, nil
	}
}

func (control *serviceControl) apply(snapshot InstanceSnapshot) InstanceSnapshot {
	// The backing slice and its metadata belong to discovery. Copy on first change.
	var filtered []ServiceInstance
	for i, inst := range snapshot.instances {
		override, ok := control.instances[inst.EffectiveControlID()]
		drop := ok && (override.Offline || (override.Weight != nil && *override.Weight == 0))
		reweight := ok && override.Weight != nil && inst.Weight != *override.Weight
		if filtered == nil && (drop || reweight) {
			filtered = make([]ServiceInstance, 0, snapshot.Len())
			filtered = append(filtered, snapshot.instances[:i]...)
		}
		if filtered != nil && !drop {
			if reweight {
				inst.Weight = *override.Weight
			}
			filtered = append(filtered, inst)
		}
	}
	if filtered == nil {
		return snapshot
	}
	return ViewInstances(filtered)
}
