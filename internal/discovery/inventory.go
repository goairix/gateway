package discovery

import (
	"cmp"
	"slices"
)

// Inventory describes a node's current discovery cache. Available reports
// source availability, independent of the health of individual backends.
type Inventory struct {
	Source    string             `json:"source"`
	Available bool               `json:"available"`
	Services  []InventoryService `json:"services"`
}

type InventoryService struct {
	Name      string              `json:"name"`
	Instances []InventoryInstance `json:"instances"`
}

// InventoryInstance lists only fields intended for the management API.
type InventoryInstance struct {
	ControlID string `json:"control_id"`
	ID        string `json:"id"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Weight    int    `json:"weight"`
	Version   string `json:"version"`
	Status    string `json:"status"`
}

// NewServiceInventory 构造单个服务的管理面只读清单（剔除敏感 Metadata）。
func NewServiceInventory(name string, instances []ServiceInstance) InventoryService {
	service := InventoryService{Name: name, Instances: make([]InventoryInstance, len(instances))}
	for i, instance := range instances {
		service.Instances[i] = InventoryInstance{
			ControlID: instance.EffectiveControlID(),
			ID:        instance.ID,
			Host:      instance.Host,
			Port:      instance.Port,
			Weight:    instance.Weight,
			Version:   instance.Version,
			Status:    instance.Status,
		}
	}
	return service
}

// SortInventory 对服务清单按服务名与实例 ID 稳定排序。
func SortInventory(inventory *Inventory) {
	slices.SortFunc(inventory.Services, func(a, b InventoryService) int {
		return cmp.Compare(a.Name, b.Name)
	})
	for _, service := range inventory.Services {
		slices.SortFunc(service.Instances, func(a, b InventoryInstance) int {
			return cmp.Compare(a.ID, b.ID)
		})
	}
}
