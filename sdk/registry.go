package sdk

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	StatusUp       = "up"       // 正常接收新流量
	StatusDraining = "draining" // 排空中，网关与发现侧过滤该实例，不再路由新请求
	StatusDown     = "down"     // 手动下线
)

// ErrRegistrationNotSupported 表示当前服务发现后端由平台托管实例生命周期（如 Kubernetes EndpointSlice），
// 不支持在客户端主动调用 Register/Deregister/SetStatus。
var ErrRegistrationNotSupported = errors.New("sdk: 当前服务发现后端不支持客户端主动注册")

// ValidateStatus 校验实例状态值是否合法（仅允许 up / draining / down）。
func ValidateStatus(status string) error {
	switch status {
	case StatusUp, StatusDraining, StatusDown:
		return nil
	default:
		return fmt.Errorf("无效的实例状态 %q（仅支持 up/draining/down）", status)
	}
}

// Registry 服务注册与发现接口
type Registry interface {
	// Register 注册服务实例，注册后自动维持心跳，支持断线重注册。
	// 返回填充后的 ServiceInstance（含自动生成的 ID 等）。
	Register(ctx context.Context, instance ServiceInstance) (ServiceInstance, error)
	// Deregister 注销服务实例（主动下线）
	Deregister(ctx context.Context, instance ServiceInstance) error
	// GetInstances 按服务名称获取动态实例集，无可用实例时返回空实例集。
	// 首次加载后持续同步更新，断线时继续使用本地缓存。
	// 同一服务共享实例集，持有的实例集会随推送或监听自动更新。
	// 初次查询失败或等待查询被取消时返回错误。
	GetInstances(ctx context.Context, serviceName string) (*InstanceSet, error)
	// Close 关闭注册器，注销所有实例并释放资源
	Close() error
}

// StatusUpdater 可选扩展接口，支持在保留租约或注册信息的前提下动态更新已注册实例状态。
type StatusUpdater interface {
	SetStatus(ctx context.Context, instance ServiceInstance, status string) error
}

// Subscriber 可选扩展接口，支持按引用计数共享订阅并在不再需要时释放监听资源。
type Subscriber interface {
	SubscribeInstances(ctx context.Context, serviceName string) (*InstanceSet, func(), error)
}

// HealthChecker 健康检查函数，返回 nil 表示健康
type HealthChecker func(ctx context.Context) error

// ServiceInstance 服务实例
type ServiceInstance struct {
	Name         string            // 服务名称
	ID           string            // 实例唯一标识，为空时自动生成 UUID
	Host         string            // 主机地址
	Port         int               // 端口
	Weight       int               // 权重，默认 1
	Version      string            // 服务版本号
	Status       string            // 实例状态：up / draining / down，空值默认 "up"
	RegisteredAt time.Time         // 首次注册时间（发现侧只读返回，供慢启动预热）
	Metadata     map[string]string // 自定义元数据
}
