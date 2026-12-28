# Gateway v1.0 开发与接入指南

本文面向业务研发与平台运维人员，说明如何配置各类服务发现后端、使用 `github.com/goairix/gateway/sdk` 注册/发现服务、对接认证与请求签名，以及自定义扩展新注册中心后端。

---

## 1. 服务发现后端配置

在 `gateway.yaml` 中通过 `discovery.type` 选择后端，支持 `static`、`etcd`、`consul`、`nacos`、`k8s`。

### 1.1 Static（静态配置）
```yaml
discovery:
  type: "static"
  static:
    services:
      user-service:
        - id: "user-1"
          host: "10.0.0.11"
          port: 8081
          weight: 2
```

### 1.2 etcd（支持 TLS / mTLS）
```yaml
discovery:
  type: "etcd"
  etcd:
    endpoints: ["https://etcd-1:2379", "https://etcd-2:2379"]
    prefix: "/services"
    timeout: 5s
    username: "gateway"
    password: "${ETCD_PASSWORD}"
    tls:
      enabled: true
      ca_file: "/etc/gateway/tls/ca.crt"
      cert_file: "/etc/gateway/tls/client.crt"
      key_file: "/etc/gateway/tls/client.key"
```

### 1.3 Consul
```yaml
discovery:
  type: "consul"
  consul:
    address: "127.0.0.1:8500"
    scheme: "http"
    token: ""
    datacenter: ""
    tag: "http"                  # 可选：按标签过滤服务
    passing_only: true           # 默认 true：仅将健康检查通过的实例标记为 up
    wait_time: 30s
    refresh_interval: 5s
    timeout: 5s
```

### 1.4 Nacos（兼容 Nacos v2 / v3）
```yaml
discovery:
  type: "nacos"
  nacos:
    addresses: ["127.0.0.1:8848"]
    namespace_id: ""             # 空串表示 public 命名空间
    group_name: "DEFAULT_GROUP"
    clusters: []
    services: []                 # 留空自动发现分组内全部服务；也可显式指定列表
    username: "nacos"
    password: "${NACOS_PASSWORD}"
    timeout: 5s
    refresh_interval: 10s
```

### 1.5 Kubernetes（EndpointSlice）
```yaml
discovery:
  type: "k8s"
  k8s:
    namespace: "prod"            # 留空监听全集群（路由可使用 service 或 service.namespace）
    port_name: "http"            # 可选：按端口名筛选，避免选中 gRPC/metrics 端口
    label_selector: ""           # 可选：EndpointSlice 标签过滤器
    kubeconfig: ""               # 集群内留空自动使用 InClusterConfig
    resync_period: 5m
    timeout: 10s
```
> 提示：在 Kubernetes 上可通过在 EndpointSlice 上添加注解 `gateway.goairix.io/weight` 和 `gateway.goairix.io/version` 控制实例权重和版本。使用 `k8s` 发现时，请为网关 Pod 的 ServiceAccount 授予 `discovery.k8s.io/endpointslices` 的 `get`/`list`/`watch` 权限。

---

## 2. 扩展自定义服务发现后端

服务发现抽象位于 `internal/discovery`（零第三方依赖），在网关仓库内新增注册中心后端只需在 `internal/discovery/<backend>` 下实现 `discovery.Discovery` 并注册驱动，然后在 `cmd/gateway/main.go` 匿名导入即可：

```go
package mybackend

import "github.com/goairix/gateway/internal/discovery"

func init() {
    discovery.Register("mybackend", func(raw any) (discovery.Discovery, error) {
        cfg := raw.(*Config)
        return New(cfg)
    })
}
```
推荐使用内置的 `discovery.NewCache("mybackend")` 托管实例快照，可自动获得并发安全、`GetSnapshot` 零分配热路径以及 `Inventory()` 管理面清单能力。

---

## 3. 微服务接入 `github.com/goairix/gateway/sdk`

SDK 采用**零依赖核心模块 + 按后端拆分的独立子模块**设计，业务服务按所用注册中心按需引入：

```bash
# 零依赖核心接口与负载均衡集合
go get github.com/goairix/gateway/sdk@v1.0.0

# 按需选择后端子模块（互不污染依赖）
go get github.com/goairix/gateway/sdk/etcd@v1.0.0
go get github.com/goairix/gateway/sdk/consul@v1.0.0
go get github.com/goairix/gateway/sdk/nacos@v1.0.0
go get github.com/goairix/gateway/sdk/k8s@v1.0.0
```

| 子模块 | 支持注册/注销/`SetStatus` | 支持实时发现 (`GetInstances`/`SubscribeInstances`) | 核心特性 |
| --- | --- | --- | --- |
| `sdk/etcd` | 是 | 是 | etcd v3 租约自动续期、`WithTLS`、外部变更同步、断线缓存保留 |
| `sdk/consul` | 是 | 是 | Consul TTL 自动心跳、业务健康检查联动、Blocking Query + 断线缓存 |
| `sdk/nacos` | 是 | 是 | 兼容 Nacos v2/v3 gRPC、`Enable` 优雅摘流、Subscribe 实时推送 |
| `sdk/k8s` | 否（返回 `ErrRegistrationNotSupported`） | 是 | EndpointSlice Informer 实时监听（Pod 上下线由 kubelet `readinessProbe` 托管） |

### 3.1 etcd 后端：服务注册、优雅排空与 TLS
```go
package main

import (
	"context"
	"crypto/tls"
	"os/signal"
	"syscall"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/goairix/gateway/sdk/etcd"
)

func main() {
	reg, err := etcd.NewRegistry(
		[]string{"https://etcd:2379"},
		etcd.WithPrefix("/services/"),
		etcd.WithTTL(10*time.Second),
		etcd.WithTLS(&tls.Config{MinVersion: tls.VersionTLS12}),
		etcd.WithAuth("app", "secret"),
	)
	if err != nil {
		panic(err)
	}
	defer reg.Close()

	inst, err := reg.Register(context.Background(), sdk.ServiceInstance{
		Name:    "user-service",
		Host:    "10.0.1.20",
		Port:    8081,
		Weight:  10,
		Version: "v1.0.0",
	})
	if err != nil {
		panic(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	// 1. 先标记为 draining，通知网关摘流（保留租约避免并发抖动）
	drainCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = reg.SetStatus(drainCtx, inst, sdk.StatusDraining)
	cancel()

	// 2. 等待在途请求处理完成后主动注销
	time.Sleep(5 * time.Second)
	deregCtx, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	_ = reg.Deregister(deregCtx, inst)
	cancel2()
}
```

### 3.2 服务发现与客户端负载均衡
```go
set, err := reg.GetInstances(ctx, "order-service")
if err != nil {
    return err
}
// 支持 sdk.RoundRobin / sdk.Random / sdk.WeightedRoundRobin
endpoint, err := set.SelectEndpoint(sdk.WeightedRoundRobin)
```
> 断线行为：首次 `Subscribe` 成功后，即使 etcd 断联或重连失败，`GetInstances` 仍会继续返回本地缓存的 `*sdk.InstanceSet`，直至重连自动刷新。

### 3.3 Consul / Nacos / Kubernetes 后端快速示例

```go
// Consul 后端（TTL 自动心跳 + draining 摘流 + Blocking Query 发现）
consulReg, err := consul.NewRegistry(
    "127.0.0.1:8500",
    consul.WithTag("http"),
    consul.WithTTL(15*time.Second),
)

// Nacos 后端（兼容 Nacos v2 / v3 gRPC）
nacosReg, err := nacos.NewRegistry(
    []string{"127.0.0.1:8848"},
    nacos.WithGroupName("DEFAULT_GROUP"),
    nacos.WithAuth("nacos", "secret"),
)

// Kubernetes 后端（只读 EndpointSlice 发现；Register/Deregister/SetStatus 返回 sdk.ErrRegistrationNotSupported）
k8sReg, err := k8s.NewRegistry(
    k8s.WithNamespace("prod"),
    k8s.WithPortName("http"),
)
```

---

## 4. 认证、流量治理与请求签名对接

### 4.1 非对称 JWT（RS256/ES256/EdDSA）与 JWKS 自动轮换
```yaml
auth_schemes:
  oidc_sso:
    type: "jwt"
    jwt:
      algorithms: ["RS256", "ES256", "EdDSA"]
      jwks_url: "https://idp.example.com/.well-known/jwks.json" # 也支持 public_key_pem / public_key_file
      jwks_cache_ttl: 5m
      issuer: "https://idp.example.com"
      audience: "api-gateway"
      claims_to_headers:
        sub: "X-User-Id"
        tenant_id: "X-Tenant-ID"
```
网关内置纯标准库 JWKS 解析器与 `singleflight` 缓存，遇到未知 `kid` 时自动触发限频刷新以平滑衔接上游密钥轮换，并在远端短时不可用时回退使用既有缓存公钥。

### 4.2 路由级高级流量治理配置
```yaml
routes:
  - name: "catalog-public"
    prefix: "/api/catalog"
    hosts: ["shop.example.com", "*.shop.example.com"]
    methods: ["GET"]
    service: "catalog-service"
    slow_start: 60s
    mirror:
      service: "catalog-shadow"
      ratio: 0.1
      timeout: 3s
      max_concurrent: 32
    middleware:
      concurrency:
        enabled: true
        max_concurrent: 200
      rate_limit:
        enabled: true
        qps: 100
        key_by: "header"            # ip | header | claim（claim 模式在认证后执行）
        key_name: "X-Tenant-ID"
      compression:
        enabled: true
        min_length: 1024
      cache:
        enabled: true
        ttl: 30s
        max_entries: 1024
      rewrite:
        path_regex: '^/api/catalog/v1/(.+)$'
        path_replacement: '/v2/$1'
        add_response_headers:
          X-Served-By: "goairix-gateway"
        remove_response_headers: ["Server", "X-Powered-By"]
```

### 4.3 API Key 认证
```yaml
auth_schemes:
  partner_api:
    type: "api_key"
    api_key:
      header: "X-API-Key"
      query: "api_key"           # 可选
      keys:
        - "${PARTNER_KEY_1}"
        - "${PARTNER_KEY_2}"
```
网关使用常量时间比对校验密钥；若未配置任何有效密钥，启动和路由校验会直接拒绝（Fail-Closed）。

### 4.2 请求签名（RequestSign v1 规范）
启用 `request_sign` 后，客户端必须按以下规范字符串计算 HMAC（默认 `hmac-sha256`，可选 `hmac-sha512`）：

```text
canonical = METHOD + "\n" + PATH + "\n" + RAW_QUERY + "\n" + TIMESTAMP + "\n" + HEX(SHA256(BODY))
signature = HEX(HMAC(secret, canonical))
```

请求头：
- `X-Timestamp`: 当前 Unix 秒级时间戳（允许 ±`expire` 秒偏差，默认 300 秒）
- `X-Signature`: 小写十六进制 HMAC 值

Go 客户端示例：
```go
bodyHash := sha256.Sum256(body)
canonical := fmt.Sprintf("%s\n%s\n%s\n%s\n%x", method, reqURL.Path, reqURL.RawQuery, timestamp, bodyHash)
mac := hmac.New(sha256.New, []byte(secret))
mac.Write([]byte(canonical))
signature := hex.EncodeToString(mac.Sum(nil))
```

---

## 5. 生产部署检查清单

1. **Kubernetes 探针**：`livenessProbe` 指向 `/livez`，`readinessProbe` 指向 `/readyz`；`gateway-admin` 指向 `/healthz`。
2. **只读根文件系统**：网关已移除本地文件轮转日志，所有日志以 JSON 输出至 `stderr`，容器无需挂载 `var/logs`，可直接启用 `readOnlyRootFilesystem: true`。
3. **管理员密码**：在 `gateway-admin-account.json` 中推荐使用 `password_hash`（bcrypt 哈希）替代明文 `password`：
   ```json
   {"username": "ops", "password_hash": "$2a$10$..."}
   ```
4. **可信代理**：若网关位于 Nginx / ALB / Ingress 之后，请配置 `server.trusted_proxies`（如 `["10.0.0.0/8"]`），否则限流、IP 过滤与 IP Hash 将看到代理 IP。
5. **WebSocket 路由**：必须显式设置 `type: "websocket"`，并在 `cors.allowed_origins` 中配置允许的前端域名。
