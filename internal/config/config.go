package config

import (
	"strings"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	etcdsource "github.com/goairix/config/source/etcd"
)

// Config 网关顶层配置结构
type Config struct {
	ServiceControls []ServiceControl            `json:"service_controls" mapstructure:"service_controls"`
	ConfigCenter    *ConfigCenterConfig         `mapstructure:"config_center,omitempty"`
	Server          ServerConfig                `mapstructure:"server"`
	Log             LogConfig                   `mapstructure:"log"`
	Telemetry       TelemetryConfig             `mapstructure:"telemetry"`
	Metrics         MetricsConfig               `mapstructure:"metrics"`
	Health          HealthConfig                `mapstructure:"health"`
	CORS            CORSConfig                  `mapstructure:"cors"`
	IPFilter        IPFilterConfig              `mapstructure:"ip_filter"`
	RateLimit       RateLimitConfig             `mapstructure:"rate_limit"`
	RequestSign     RequestSignConfig           `mapstructure:"request_sign"`
	AuthSchemes     map[string]AuthSchemeConfig `mapstructure:"auth_schemes"`
	Routes          []RouteConfig               `mapstructure:"routes"`
	Discovery       DiscoveryConfig             `mapstructure:"discovery"`
}

// ConfigCenterConfig 配置中心配置
type ConfigCenterConfig struct {
	Type string            `mapstructure:"type"` // "static" / "etcd"
	Etcd *EtcdSourceConfig `mapstructure:"etcd,omitempty"`
}

// EtcdSourceConfig etcd配置中心连接配置
type EtcdSourceConfig = etcdsource.Config

// ServerConfig HTTP服务器配置
type ServerConfig struct {
	RoutePrefix        string           `mapstructure:"route_prefix"`
	Listen             string           `mapstructure:"listen"`
	MaxRequestBodySize int64            `mapstructure:"max_request_body_size"`
	ShutdownTimeout    time.Duration    `mapstructure:"shutdown_timeout"`
	ReadHeaderTimeout  time.Duration    `mapstructure:"read_header_timeout"` // 默认 5s
	ReadTimeout        time.Duration    `mapstructure:"read_timeout"`        // 默认 15s
	WriteTimeout       time.Duration    `mapstructure:"write_timeout"`       // 默认 30s
	IdleTimeout        time.Duration    `mapstructure:"idle_timeout"`        // 默认 120s
	TrustedProxies     []string         `mapstructure:"trusted_proxies"`     // 可信反向代理 IP/CIDR，用于安全解析 X-Forwarded-For
	TLS                *ServerTLSConfig `mapstructure:"tls,omitempty"`       // 可选 HTTPS 服务端 TLS 配置
}

// ServerTLSConfig 网关服务端 HTTPS TLS 配置
type ServerTLSConfig struct {
	Enabled  bool   `mapstructure:"enabled"`
	CertFile string `mapstructure:"cert_file"`
	KeyFile  string `mapstructure:"key_file"`
}

// LogConfig 日志配置
type LogConfig struct {
	Debug       bool           `mapstructure:"debug"`
	Level       string         `mapstructure:"level"`
	OTLPEnabled bool           `mapstructure:"otlp_enabled"`
	Exporter    ExporterConfig `mapstructure:"exporter"`
}

// TelemetryConfig 链路追踪配置
type TelemetryConfig struct {
	Enabled            bool           `mapstructure:"enabled"`
	ServiceName        string         `mapstructure:"service_name"`
	TrustLegacyHeaders bool           `mapstructure:"trust_legacy_headers"` // 是否信任客户端传入的 X-Trace-Id 触发强制采样（默认关闭防采样 DoS）
	Exporter           ExporterConfig `mapstructure:"exporter"`
	Sampler            SamplerConfig  `mapstructure:"sampler"`
}

// ExporterConfig 追踪导出器配置
type ExporterConfig struct {
	Type     string `mapstructure:"type"`
	Protocol string `mapstructure:"protocol"`
	Endpoint string `mapstructure:"endpoint"`
}

// SamplerConfig 采样器配置
type SamplerConfig struct {
	Type  string  `mapstructure:"type"`
	Ratio float64 `mapstructure:"ratio"`
}

// MetricsConfig 配置 OTLP 指标导出和管理端流量采集。
type MetricsConfig struct {
	AdminTrafficEnabled bool           `mapstructure:"admin_traffic_enabled"`
	Enabled             bool           `mapstructure:"enabled"`
	Exporter            ExporterConfig `mapstructure:"exporter"`
}

// HealthConfig 健康检查配置
type HealthConfig struct {
	Path   string              `mapstructure:"path"`
	Checks []HealthCheckConfig `mapstructure:"check"`
}

// HealthCheckConfig 单个健康检查项配置
type HealthCheckConfig struct {
	Name string `mapstructure:"name"`
}

// CORSConfig 跨域资源共享配置
type CORSConfig struct {
	AllowedOrigins []string `mapstructure:"allowed_origins"`
	AllowedMethods []string `mapstructure:"allowed_methods"`
	AllowedHeaders []string `mapstructure:"allowed_headers"`
	MaxAge         int      `mapstructure:"max_age"`
}

// IPFilterConfig IP过滤配置
type IPFilterConfig struct {
	Mode string   `mapstructure:"mode"`
	List []string `mapstructure:"list"`
}

// RateLimitConfig 限流配置
type RateLimitConfig struct {
	Storage   string      `mapstructure:"storage"`
	Redis     RedisConfig `mapstructure:"redis"`
	Algorithm string      `mapstructure:"algorithm"`
	MaxKeys   int         `mapstructure:"max_keys"` // 本地限流最大跟踪客户端 IP 数，默认 100000，防止内存打爆
}

// RedisConfig Redis连接配置
type RedisConfig struct {
	Addr     string `mapstructure:"addr"`
	Password string `mapstructure:"password"`
	DB       int    `mapstructure:"db"`
}

// RequestSignConfig 请求签名配置
type RequestSignConfig struct {
	Enabled         bool   `mapstructure:"enabled"`
	Algorithm       string `mapstructure:"algorithm"`        // hmac-sha256 (默认) / hmac-sha512
	SignHeader      string `mapstructure:"sign_header"`      // 签名请求头名称，默认 "X-Signature"
	TimestampHeader string `mapstructure:"timestamp_header"` // 时间戳请求头名称，默认 "X-Timestamp"
	Expire          int    `mapstructure:"expire"`           // 签名有效期（秒），默认 300
	Secret          string `mapstructure:"secret"`           // HMAC 签名密钥（启用时必填）
	MaxBodySize     int64  `mapstructure:"max_body_size"`    // 签名验签允许缓冲的最大请求体字节数，默认 10MiB
}

// AuthSchemeConfig 认证方案配置。
// 内置支持 jwt / api_key / oauth2；项目新增自定义认证驱动时，配置中除上述字段外的任意键会自动落入 Options。
type AuthSchemeConfig struct {
	Type    string         `mapstructure:"type"`
	JWT     *JWTConfig     `mapstructure:"jwt,omitempty"`
	APIKey  *APIKeyConfig  `mapstructure:"api_key,omitempty"`
	OAuth2  *OAuth2Config  `mapstructure:"oauth2,omitempty"`
	Options map[string]any `mapstructure:",remain"`
}

// JWTConfig JWT认证配置（支持对称 HS* 与非对称 RS*/ES*/EdDSA + JWKS 自动轮转）
type JWTConfig struct {
	Secret          string            `mapstructure:"secret"`
	PublicKeyPEM    string            `mapstructure:"public_key_pem"` // 可选：PEM 编码的 RSA/ECDSA/Ed25519 公钥
	PublicKeyFile   string            `mapstructure:"public_key_file"`
	JWKSURL         string            `mapstructure:"jwks_url"`       // 可选：远程 JWKS 端点，按 kid 自动缓存与轮转
	JWKSCacheTTL    time.Duration     `mapstructure:"jwks_cache_ttl"` // JWKS 缓存 TTL，默认 5m
	Issuer          string            `mapstructure:"issuer"`         // 可选：强制校验 iss
	Audience        string            `mapstructure:"audience"`       // 可选：强制校验 aud
	Algorithms      []string          `mapstructure:"algorithms"`
	Header          string            `mapstructure:"header"`
	ClaimsToHeaders map[string]string `mapstructure:"claims_to_headers"`
}

// APIKeyConfig API Key认证配置
type APIKeyConfig struct {
	Header string   `mapstructure:"header"`
	Query  string   `mapstructure:"query"`
	Keys   []string `mapstructure:"keys"` // 允许的 API Key 列表（常量时间比对，至少配置一个有效密钥）
}

// OAuth2Config OAuth2认证配置
type OAuth2Config struct {
	IntrospectEndpoint string            `mapstructure:"introspect_endpoint"`
	ClientID           string            `mapstructure:"client_id"`
	ClientSecret       string            `mapstructure:"client_secret"`
	ClaimsToHeaders    map[string]string `mapstructure:"claims_to_headers"`
}

// RouteConfig 路由配置
type RouteConfig struct {
	Name               string                `mapstructure:"name" yaml:"name"`
	Prefix             string                `mapstructure:"prefix" yaml:"prefix"`
	Hosts              []string              `mapstructure:"hosts,omitempty" yaml:"hosts,omitempty"`     // 可选：域名匹配（支持精确域名或 *.example.com）
	Methods            []string              `mapstructure:"methods,omitempty" yaml:"methods,omitempty"` // 可选：允许的 HTTP 方法（为空表示全部方法）
	StripPrefix        bool                  `mapstructure:"strip_prefix" yaml:"strip_prefix,omitempty"`
	Service            string                `mapstructure:"service" yaml:"service"`
	Type               string                `mapstructure:"type" yaml:"type,omitempty"`
	Timeout            time.Duration         `mapstructure:"timeout" yaml:"timeout,omitempty"`
	SlowStart          time.Duration         `mapstructure:"slow_start" yaml:"slow_start,omitempty"` // 可选：新实例慢启动预热时长（如 60s）
	Retry              RetryConfig           `mapstructure:"retry" yaml:"retry,omitempty"`
	CircuitBreaker     *CircuitBreakerConfig `mapstructure:"circuit_breaker,omitempty" yaml:"circuit_breaker,omitempty"`
	Mirror             *MirrorConfig         `mapstructure:"mirror,omitempty" yaml:"mirror,omitempty"` // 可选：异步流量镜像（Shadowing）
	LoadBalancer       string                `mapstructure:"load_balancer" yaml:"load_balancer,omitempty"`
	Middleware         RouteMiddlewareConfig `mapstructure:"middleware" yaml:"middleware,omitempty"`
	Canary             []CanaryRuleConfig    `mapstructure:"canary" yaml:"canary,omitempty"`
	WebSocket          *WebSocketConfig      `mapstructure:"websocket,omitempty" yaml:"websocket,omitempty"`
	SSE                *SSEConfig            `mapstructure:"sse,omitempty" yaml:"sse,omitempty"`
	UpstreamTLS        *TLSConfig            `mapstructure:"upstream_tls,omitempty" yaml:"upstream_tls,omitempty"`
	MaxRequestBodySize *int64                `mapstructure:"max_request_body_size,omitempty" yaml:"max_request_body_size,omitempty"`
}

// MirrorConfig 异步流量镜像配置（将部分线上流量异步复制给目标服务，静默丢弃响应，不阻塞主链路）
type MirrorConfig struct {
	Service       string        `mapstructure:"service" yaml:"service"`
	Ratio         float64       `mapstructure:"ratio" yaml:"ratio"`                                // 采样比例 (0, 1.0]
	Timeout       time.Duration `mapstructure:"timeout" yaml:"timeout,omitempty"`                  // 镜像请求独立超时，默认 3s
	MaxConcurrent int           `mapstructure:"max_concurrent" yaml:"max_concurrent,omitempty"`    // 最大并发镜像请求数，默认 64
	MaxBodySize   int64         `mapstructure:"max_body_size" yaml:"max_body_size,omitempty"`      // 镜像请求体复制上限，默认 1 MiB
}

// CircuitBreakerConfig 路由级熔断器配置
type CircuitBreakerConfig struct {
	Enabled   bool          `mapstructure:"enabled" yaml:"enabled"`
	Threshold int           `mapstructure:"threshold" yaml:"threshold,omitempty"` // 连续失败次数阈值，默认 5
	Timeout   time.Duration `mapstructure:"timeout" yaml:"timeout,omitempty"`     // 熔断打开后等待半开的时长，默认 30s
}

// RetryConfig 重试配置
type RetryConfig struct {
	Count      int      `mapstructure:"count" yaml:"count,omitempty"`
	Conditions []string `mapstructure:"conditions" yaml:"conditions,omitempty"`
}

// RouteMiddlewareConfig 路由中间件配置
type RouteMiddlewareConfig struct {
	Auth        *RouteAuthConfig        `mapstructure:"auth,omitempty" yaml:"auth,omitempty"`
	RateLimit   *RouteRateLimitConfig   `mapstructure:"rate_limit,omitempty" yaml:"rate_limit,omitempty"`
	Concurrency *RouteConcurrencyConfig `mapstructure:"concurrency,omitempty" yaml:"concurrency,omitempty"` // 路由级最大并发舱壁（Bulkhead）
	RequestSign *RouteRequestSignConfig `mapstructure:"request_sign,omitempty" yaml:"request_sign,omitempty"`
	IPFilter    *IPFilterConfig         `mapstructure:"ip_filter,omitempty" yaml:"ip_filter,omitempty"`
	Rewrite     *RouteRewriteConfig     `mapstructure:"rewrite,omitempty" yaml:"rewrite,omitempty"`
	Compression *RouteCompressionConfig `mapstructure:"compression,omitempty" yaml:"compression,omitempty"` // 响应 Gzip 压缩
	Cache       *RouteCacheConfig       `mapstructure:"cache,omitempty" yaml:"cache,omitempty"`             // 热点 GET 响应缓存
}

// RouteConcurrencyConfig 路由级并发限制（舱壁隔离）
type RouteConcurrencyConfig struct {
	Enabled       bool `mapstructure:"enabled" yaml:"enabled"`
	MaxConcurrent int  `mapstructure:"max_concurrent" yaml:"max_concurrent"`
}

// RouteCompressionConfig 响应 Gzip 压缩配置
type RouteCompressionConfig struct {
	Enabled   bool `mapstructure:"enabled" yaml:"enabled"`
	MinLength int  `mapstructure:"min_length" yaml:"min_length,omitempty"` // 最小压缩字节数，默认 1024
	Level     int  `mapstructure:"level" yaml:"level,omitempty"`           // Gzip 压缩级别 (-1..9)，默认 -1
}

// RouteCacheConfig 热点 GET 响应缓存配置
type RouteCacheConfig struct {
	Enabled     bool          `mapstructure:"enabled" yaml:"enabled"`
	TTL         time.Duration `mapstructure:"ttl" yaml:"ttl,omitempty"`                     // 缓存有效期，默认 30s
	MaxEntries  int           `mapstructure:"max_entries" yaml:"max_entries,omitempty"`     // 最大缓存条目数，默认 1000
	MaxBodySize int64         `mapstructure:"max_body_size" yaml:"max_body_size,omitempty"` // 单响应最大缓存字节数，默认 256 KiB
	VaryHeaders []string      `mapstructure:"vary_headers" yaml:"vary_headers,omitempty"`   // 额外纳入缓存键的请求头
}

// RouteAuthConfig 路由认证中间件配置
type RouteAuthConfig struct {
	Scheme   string           `mapstructure:"scheme" yaml:"scheme,omitempty"`
	Optional bool             `mapstructure:"optional" yaml:"optional,omitempty"` // 已废弃，保留做向后兼容；优先使用 Mode
	Mode     string           `mapstructure:"mode" yaml:"mode,omitempty"`         // 鉴权模式: required / optional / none，默认 required
	Rules    []AuthRuleConfig `mapstructure:"rules" yaml:"rules,omitempty"`       // 子路径鉴权规则覆盖
}

// AuthRuleConfig 子路径鉴权规则
type AuthRuleConfig struct {
	Path string `mapstructure:"path" yaml:"path"` // 相对于路由 prefix 的子路径，支持精确匹配和通配符（如 /public/*）
	Mode string `mapstructure:"mode" yaml:"mode"` // 鉴权模式: required / optional / none
}

// ResolveMode 根据请求路径解析生效的鉴权模式
// requestPath 是完整请求路径，prefix 是路由前缀
func (c *RouteAuthConfig) ResolveMode(requestPath, prefix string) string {
	normPrefix := strings.TrimRight(prefix, "/")
	subPath := requestPath
	if normPrefix != "" {
		subPath = strings.TrimPrefix(requestPath, normPrefix)
	}
	if subPath == "" {
		subPath = "/"
	} else if !strings.HasPrefix(subPath, "/") {
		subPath = "/" + subPath
	}

	// 按配置顺序匹配规则，首条命中即生效
	for _, rule := range c.Rules {
		if matchPath(rule.Path, subPath) {
			return normalizeMode(rule.Mode)
		}
	}

	// 无规则命中时使用默认模式
	return c.defaultMode()
}

// defaultMode 返回路由的默认鉴权模式
func (c *RouteAuthConfig) defaultMode() string {
	if c.Mode != "" {
		return normalizeMode(c.Mode)
	}
	// 向后兼容: 未配置 mode 时根据 optional 字段判断
	if c.Optional {
		return "optional"
	}
	return "required"
}

// matchPath 匹配子路径，支持精确匹配和通配符，并对尾斜杠做规范化防止 /admin/ 绕过 /admin 规则
func matchPath(pattern, subPath string) bool {
	normSub := trimTrailingSlash(subPath)
	// 通配符匹配: /public/* 匹配 /public/ 下的所有子路径
	if strings.HasSuffix(pattern, "/*") {
		prefix := trimTrailingSlash(strings.TrimSuffix(pattern, "/*"))
		return normSub == prefix || strings.HasPrefix(normSub, prefix+"/")
	}
	// 精确匹配（忽略尾斜杠差异）
	return normSub == trimTrailingSlash(pattern)
}

func trimTrailingSlash(p string) string {
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
		if p == "" {
			return "/"
		}
	}
	return p
}

// normalizeMode 规范化鉴权模式，无效值默认为 required
func normalizeMode(mode string) string {
	switch mode {
	case "required", "optional", "none":
		return mode
	default:
		return "required"
	}
}

// RouteRateLimitConfig 路由限流中间件配置
type RouteRateLimitConfig struct {
	Enabled bool   `mapstructure:"enabled" yaml:"enabled"`
	QPS     int    `mapstructure:"qps" yaml:"qps"`
	KeyBy   string `mapstructure:"key_by" yaml:"key_by,omitempty"`     // 限流维度: ip（默认）/ header / claim
	KeyName string `mapstructure:"key_name" yaml:"key_name,omitempty"` // key_by=header/claim 时的请求头名称（如 X-Tenant-Id / X-User-Id）
}

// RouteRequestSignConfig 路由请求签名中间件配置
type RouteRequestSignConfig struct {
	Enabled bool `mapstructure:"enabled" yaml:"enabled"`
}

// RouteRewriteConfig 路由重写中间件配置
type RouteRewriteConfig struct {
	PathRegex             string            `mapstructure:"path_regex" yaml:"path_regex,omitempty"`                           // 可选：请求路径正则匹配表达式
	PathReplacement       string            `mapstructure:"path_replacement" yaml:"path_replacement,omitempty"`               // 可选：路径替换模板（支持 $1, $2）
	AddHeaders            map[string]string `mapstructure:"add_headers" yaml:"add_headers,omitempty"`                         // 需要注入到请求的请求头
	RemoveHeaders         []string          `mapstructure:"remove_headers" yaml:"remove_headers,omitempty"`                   // 需要从请求中移除的请求头
	AddResponseHeaders    map[string]string `mapstructure:"add_response_headers" yaml:"add_response_headers,omitempty"`       // 需要注入到响应的响应头
	RemoveResponseHeaders []string          `mapstructure:"remove_response_headers" yaml:"remove_response_headers,omitempty"` // 需要从响应中移除的响应头
}

// CanaryRuleConfig 灰度发布规则配置
type CanaryRuleConfig struct {
	Weight  int          `mapstructure:"weight" yaml:"weight,omitempty"`
	Service string       `mapstructure:"service" yaml:"service"`
	Match   *CanaryMatch `mapstructure:"match,omitempty" yaml:"match,omitempty"`
}

// CanaryMatch 灰度匹配条件
type CanaryMatch struct {
	Headers map[string]string `mapstructure:"headers" yaml:"headers,omitempty"`
}

// WebSocketConfig WebSocket协议配置
type WebSocketConfig struct {
	Heartbeat      time.Duration `mapstructure:"heartbeat" yaml:"heartbeat,omitempty"`
	MaxConnections int           `mapstructure:"max_connections" yaml:"max_connections,omitempty"`
}

// SSEConfig Server-Sent Events配置
type SSEConfig struct {
	Retry     int           `mapstructure:"retry" yaml:"retry,omitempty"`
	Keepalive time.Duration `mapstructure:"keepalive" yaml:"keepalive,omitempty"`
}

// DiscoveryConfig 服务发现配置
type DiscoveryConfig struct {
	Type   string                 `mapstructure:"type"`
	Static *StaticDiscoveryConfig `mapstructure:"static,omitempty"`
	Etcd   *EtcdConfig            `mapstructure:"etcd,omitempty"`
	Consul *ConsulConfig          `mapstructure:"consul,omitempty"`
	Nacos  *NacosConfig           `mapstructure:"nacos,omitempty"`
	K8s    *K8sConfig             `mapstructure:"k8s,omitempty"`
}

// TLSConfig 客户端 TLS 配置
type TLSConfig = discovery.TLSConfig

// StaticDiscoveryConfig 静态服务发现配置
type StaticDiscoveryConfig = discovery.StaticConfig

// StaticInstanceConfig 静态服务实例配置
type StaticInstanceConfig = discovery.StaticInstance

// EtcdConfig etcd服务发现配置
type EtcdConfig = discovery.EtcdConfig

// ConsulConfig consul服务发现配置
type ConsulConfig = discovery.ConsulConfig

// NacosConfig nacos服务发现配置
type NacosConfig = discovery.NacosConfig

// K8sConfig kubernetes服务发现配置
type K8sConfig = discovery.K8sConfig
