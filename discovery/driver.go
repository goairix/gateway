package discovery

import (
	"fmt"
	"slices"
	"strings"
	"sync"
)

// Factory 根据后端配置构造 Discovery 实例。
type Factory func(cfg any) (Discovery, error)

var (
	driversMu sync.RWMutex
	drivers   = make(map[string]Factory)
)

// Register 注册一个服务发现后端驱动。通常由各子包在 init() 中调用。
func Register(name string, factory Factory) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		panic("discovery: driver name must not be empty")
	}
	if factory == nil {
		panic("discovery: driver factory must not be nil")
	}
	driversMu.Lock()
	drivers[name] = factory
	driversMu.Unlock()
}

// Open 按驱动名和配置打开对应的服务发现实现。
func Open(name string, cfg any) (Discovery, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	driversMu.RLock()
	factory, ok := drivers[key]
	driversMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("不支持的服务发现类型 %q", name)
	}
	return factory(cfg)
}

// Drivers 返回所有已注册的服务发现驱动名称（按字典序排序）。
func Drivers() []string {
	driversMu.RLock()
	names := make([]string, 0, len(drivers))
	for name := range drivers {
		names = append(names, name)
	}
	driversMu.RUnlock()
	slices.Sort(names)
	return names
}
