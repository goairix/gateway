package discovery

import (
	"context"
	"maps"
	"net"
	"strconv"
	"strings"
	"time"
)

// 服务实例状态常量
const (
	StatusUp       = "up"       // 正常服务
	StatusDraining = "draining" // 排水中（不接收新流量）
	StatusDown     = "down"     // 已下线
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

// EffectiveControlID 返回用于管控匹配的稳定实例标识。
func (si ServiceInstance) EffectiveControlID() string {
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
	regTimes  []time.Time // 预解析的 RegisteredAt，消除慢启动热路径的重复 time.Parse
	immutable bool        // Built-in sources retain read-only storage across lookups.
}

// ViewInstances 将现有实例列表作为只读视图。视图存续期间，调用方必须保持列表及元数据不变。
func ViewInstances(instances []ServiceInstance) InstanceSnapshot {
	return InstanceSnapshot{instances: instances}
}

// NewImmutableSnapshot 创建受保护的不可变实例快照，并预解析 RegisteredAt 时间戳供慢启动零开销读取。
func NewImmutableSnapshot(instances []ServiceInstance) InstanceSnapshot {
	var regTimes []time.Time
	for i, inst := range instances {
		if inst.RegisteredAt != "" {
			if ts, err := time.Parse(time.RFC3339Nano, inst.RegisteredAt); err == nil {
				if regTimes == nil {
					regTimes = make([]time.Time, len(instances))
				}
				regTimes[i] = ts
			}
		}
	}
	return InstanceSnapshot{instances: instances, regTimes: regTimes, immutable: true}
}

func (s InstanceSnapshot) Len() int { return len(s.instances) }

func (s InstanceSnapshot) Weight(i int) int { return s.instances[i].Weight }

func (s InstanceSnapshot) ID(i int) string { return s.instances[i].ID }

func (s InstanceSnapshot) ControlID(i int) string { return s.instances[i].EffectiveControlID() }

func (s InstanceSnapshot) RegisteredAt(i int) string { return s.instances[i].RegisteredAt }

// RegisteredAtTime 返回预解析的注册时间（零分配）；若快照由 ViewInstances 构建则按需解析。
func (s InstanceSnapshot) RegisteredAtTime(i int) time.Time {
	if i < len(s.regTimes) {
		return s.regTimes[i]
	}
	if raw := s.instances[i].RegisteredAt; raw != "" {
		if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return ts
		}
	}
	return time.Time{}
}

// Instance 返回独立副本，调用方可以修改实例及其元数据。
func (s InstanceSnapshot) Instance(i int) ServiceInstance {
	inst := s.instances[i]
	inst.Metadata = maps.Clone(inst.Metadata)
	return inst
}

// CloneInstances 返回所有实例及其元数据的独立副本。
func (s InstanceSnapshot) CloneInstances() []ServiceInstance {
	result := make([]ServiceInstance, s.Len())
	for i := range result {
		result[i] = s.Instance(i)
	}
	return result
}

// Discovery 定义服务发现核心接口。
type Discovery interface {
	// GetInstances 获取指定服务名的可用实例副本
	GetInstances(serviceName string) ([]ServiceInstance, error)
	// Stop 停止服务发现并释放底层资源
	Stop() error
}

// Snapshotter 是可选的高性能快照接口，用于零拷贝热路径负载均衡。
type Snapshotter interface {
	GetSnapshot(serviceName string) (InstanceSnapshot, error)
}

// Inventorier 是可选的管控清单接口，用于向管理面暴露只读服务实例视图。
type Inventorier interface {
	Inventory() Inventory
}

// Pinger 是可选的后端连通性检查接口，用于诊断和健康检查。
type Pinger interface {
	Ping(ctx context.Context) error
}
