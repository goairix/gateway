package discovery

import "time"

// EtcdConfig 描述 etcd 服务发现配置。
type EtcdConfig struct {
	Endpoints []string      `mapstructure:"endpoints"`
	Prefix    string        `mapstructure:"prefix"`
	Timeout   time.Duration `mapstructure:"timeout"`
	Username  string        `mapstructure:"username"`
	Password  string        `mapstructure:"password"`
	TLS       *TLSConfig    `mapstructure:"tls,omitempty"`
}

// ConsulConfig 描述 Consul 服务发现配置。
type ConsulConfig struct {
	Address         string        `mapstructure:"address"`
	Scheme          string        `mapstructure:"scheme"`
	Token           string        `mapstructure:"token"`
	Datacenter      string        `mapstructure:"datacenter"`
	Namespace       string        `mapstructure:"namespace"`
	Tag             string        `mapstructure:"tag"`
	Services        []string      `mapstructure:"services"`         // 可选：显式限制订阅的服务列表；为空则自动发现全部非 consul 服务
	PassingOnly     *bool         `mapstructure:"passing_only"`     // 默认 true，仅将健康检查通过的实例标记为 StatusUp
	WaitTime        time.Duration `mapstructure:"wait_time"`        // Blocking query 长轮询等待时长，默认 30s
	RefreshInterval time.Duration `mapstructure:"refresh_interval"` // 周期刷新间隔，默认 5s
	Timeout         time.Duration `mapstructure:"timeout"`          // 单次 API 超时，默认 5s
	TLS             *TLSConfig    `mapstructure:"tls,omitempty"`
}

// NacosConfig 描述 Nacos 服务发现配置（兼容 Nacos v2 / v3 gRPC 协议）。
type NacosConfig struct {
	Addresses       []string      `mapstructure:"addresses"`        // 例如 ["127.0.0.1:8848"]
	NamespaceID     string        `mapstructure:"namespace_id"`     // 命名空间 ID，默认 public（空串）
	GroupName       string        `mapstructure:"group_name"`       // 分组名，默认 DEFAULT_GROUP
	Clusters        []string      `mapstructure:"clusters"`         // 可选集群筛选
	Services        []string      `mapstructure:"services"`         // 可选显式订阅的服务列表；为空时自动扫描分组内全部服务
	Username        string        `mapstructure:"username"`
	Password        string        `mapstructure:"password"`
	AccessKey       string        `mapstructure:"access_key"`
	SecretKey       string        `mapstructure:"secret_key"`
	Timeout         time.Duration `mapstructure:"timeout"`          // 单次 RPC 超时，默认 5s
	RefreshInterval time.Duration `mapstructure:"refresh_interval"` // 服务目录刷新间隔，默认 10s
	LogLevel        string        `mapstructure:"log_level"`        // 默认 warn
	LogDir          string        `mapstructure:"log_dir"`          // 默认 os.TempDir()/gateway-nacos/log
	CacheDir        string        `mapstructure:"cache_dir"`        // 默认 os.TempDir()/gateway-nacos/cache
}

// K8sConfig 描述 Kubernetes EndpointSlice 服务发现配置。
type K8sConfig struct {
	Namespace     string        `mapstructure:"namespace"`      // 为空时监听全部命名空间（支持 service 或 service.namespace 查询）
	Kubeconfig    string        `mapstructure:"kubeconfig"`     // 为空时自动使用 InClusterConfig
	PortName      string        `mapstructure:"port_name"`      // 可选：仅选择指定端口名（如 "http"）
	LabelSelector string        `mapstructure:"label_selector"` // 可选：过滤 EndpointSlice 标签
	ResyncPeriod  time.Duration `mapstructure:"resync_period"`  // Informer Resync 间隔，默认 5m
	Timeout       time.Duration `mapstructure:"timeout"`        // 首次缓存同步超时，默认 10s
}
