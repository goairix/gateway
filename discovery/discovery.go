package discovery

import (
	"maps"
	"net"
	"strconv"
	"strings"
)

// 服务实例状态常量
const (
	StatusUp   = "up"   // 正常服务
	StatusDown = "down" // 已下线
)

// ServiceInstance 表示一个后端服务实例
type ServiceInstance struct {
	ControlID    string // Static discovery keeps a separate stable selector for operator controls.
	ID           string
	Name         string
	Host         string
	Port         int
	Weight       int
	Version      string
	Status       string
	RegisteredAt string
	Metadata     map[string]string
}

func (si ServiceInstance) controlID() string {
	if si.ControlID != "" {
		return si.ControlID
	}
	return si.ID
}

// Addr 返回 host:port 格式的地址
func (si ServiceInstance) Addr() string {
	host := si.Host
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return net.JoinHostPort(host, strconv.Itoa(si.Port))
}

// IsAvailable 判断实例是否可接收新流量
func (si ServiceInstance) IsAvailable() bool {
	return si.Status == StatusUp
}

// InstanceSnapshot 是可用实例的只读视图，可在注册信息变动后继续读取。
type InstanceSnapshot struct {
	instances []ServiceInstance
	immutable bool // Built-in sources retain read-only storage across lookups.
}

// ViewInstances 将现有实例列表作为只读视图。视图存续期间，调用方必须保持列表及元数据不变。
func ViewInstances(instances []ServiceInstance) InstanceSnapshot {
	return InstanceSnapshot{instances: instances}
}

func (s InstanceSnapshot) Len() int { return len(s.instances) }

func (s InstanceSnapshot) Weight(i int) int { return s.instances[i].Weight }

func (s InstanceSnapshot) ID(i int) string { return s.instances[i].ID }

// Instance 返回独立副本，调用方可以修改实例及其元数据。
func (s InstanceSnapshot) Instance(i int) ServiceInstance {
	inst := s.instances[i]
	inst.Metadata = maps.Clone(inst.Metadata)
	return inst
}

func (s InstanceSnapshot) cloneInstances() []ServiceInstance {
	result := make([]ServiceInstance, s.Len())
	for i := range result {
		result[i] = s.Instance(i)
	}
	return result
}

// Discovery 定义服务发现接口。
// 启动时优先使用注册中心实现，不可用时自动降级到静态路由实现。
type Discovery interface {
	// GetInstances 获取指定服务名的所有实例
	GetInstances(serviceName string) ([]ServiceInstance, error)
	// Watch 监听指定服务的实例变更
	Watch(serviceName string, callback func([]ServiceInstance)) error
	// Stop 停止服务发现
	Stop() error
}
