# Gateway 使用说明

一个基于 Go 实现的高性能 API 网关，支持动态路由、多协议代理、服务发现、可观测性等能力。

## 快速开始

### 编译

```bash
go build -o gateway ./cmd/gateway/
```

### 运行

```bash
./gateway -config gateway.yaml
```

## 配置说明

网关默认加载本地 `gateway.yaml`。使用 etcd 时，在本地 YAML 中指定引导配置，例如：

```yaml
config_center:
  type: etcd
  etcd:
    endpoints: ["http://127.0.0.1:2379"]
    key: "/gateway.yaml"
    timeout: 5s
```

共享配置库将 etcd key 中的 YAML 合并到本地配置，环境变量优先。也可在进程环境或 `.env` 中设置 `CONFIG_CENTER_TYPE`、`CONFIG_CENTER_ETCD_ENDPOINTS` 和 `CONFIG_CENTER_ETCD_KEY`。兼容旧的 `GATEWAY_CONFIG_CENTER_*` 名称，显式设置的 `CONFIG_CENTER_*` 优先。使用 etcd 用户名或密码时，请使用 HTTPS 端点。

启动时 etcd 暂不可用或 key 不存在，网关使用本地配置并继续监听。有效更新会替换路由及其中间件；无效更新保留上一次配置，删除远端 key 后恢复本地配置。监听地址、HTTP 服务器超时、健康检查路径、配置中心、服务发现、日志及遥测导出设置在重启时生效。

部署时可将 `GOAIRIX_CONFIG_STATUS_FILE` 指向现有可写目录中的文件。网关在监听端口绑定成功后写入首次回执。远端更新包含启动配置变更时，路由等可热更新的部分仍会生效，整体状态为 `restart_required`。

---

### server — 服务器

可选的 `server.route_prefix` 指定所有业务路由共用的入口前缀。配置为 `/v1` 时，业务路由仍填写 `prefix: /users`。请求 `/v1/users/info` 先去掉 `/v1` 再进行路由匹配与路由级鉴权。默认转发为 `/users/info`；开启该路由的 `strip_prefix` 后，转发为 `/info`。查询参数保留。健康检查继续使用 `health.path`。

```yaml
server:
  listen: ":8080"                  # 监听地址
  max_request_body_size: 10485760  # 请求体最大字节数，默认 10MB
  shutdown_timeout: 30s            # 优雅关闭超时
```

### log — 日志

```yaml
log:
  debug: true       # 开启 debug 模式
  level: "info"     # 日志级别: debug / info / warn / error
  otlp_enabled: false
  exporter:
    protocol: grpc
    endpoint: "localhost:4317"
```

开启 `log.otlp_enabled` 后，网关的 `slog` 结构化日志（生产 JSON / debug Text，输出至 `stderr`）会按 `log.exporter` 的设置同步批量发送到 Collector。带有请求上下文的日志会自动关联 `trace_id` 和 `span_id`。

### telemetry — 链路追踪（OpenTelemetry）

```yaml
telemetry:
  enabled: true
  service_name: "gateway"
  exporter:
    protocol: "grpc"             # grpc 或 http
    endpoint: "localhost:4317"   # OTel Collector 地址
  sampler:
    type: "ratio"                # always / never / ratio
    ratio: 0.1                   # ratio 模式下的采样比例
```

采样由 `observability/trace` 统一执行。`ratio` 接受 0 到 1（含两端），相同 trace ID 的采样决策一致。开启导出且省略采样类型时沿用网关原有的比例策略，省略比例时为 0。关闭导出时仍生成可关联的本地 trace ID。HTTP、SSE 和 WebSocket 握手均向后端传递当前网关 span 的 W3C 上下文、baggage 和兼容头。WebSocket 成功升级后，访问日志和网关指标记录状态码 101。由于升级器直接写入已接管的连接，HTTP span 的状态码可能显示为 200。

上游请求头按以下规则解析：
- 标准 W3C `traceparent` 头（优先）
- 自定义 `X-Trace-Id` 头（fallback）

### metrics — 指标采集（OpenTelemetry）

```yaml
metrics:
  enabled: true
  exporter:
    protocol: "grpc"
    endpoint: "localhost:4317"
```

三类信号分别配置协议和地址，共用 `telemetry.service_name`（默认为 `gateway`）。协议默认使用 `grpc`，也接受 `http` 或 `http/protobuf`。原有的裸 `host:port` 地址继续使用明文；使用 TLS 时填写 `https://collector:4317` 或 `https://collector:4318`。

### health — 健康检查

```yaml
health:
  path: "/health"
  check:
    - name: "discovery"    # 检查服务发现可用性
```

---

## 中间件

中间件分为全局中间件和路由级中间件。全局中间件（CORS、IP 过滤等）在顶层配置，路由级中间件在每条路由的 `middleware` 字段中配置。

### cors — 跨域

```yaml
cors:
  allowed_origins: ["*"]
  allowed_methods: ["GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"]
  allowed_headers: ["Authorization", "Content-Type"]
  max_age: 3600
```

### ip_filter — IP 过滤

```yaml
ip_filter:
  mode: "blacklist"    # blacklist 或 whitelist
  list:
    - "192.168.1.100"
```

路由级也可单独配置 `ip_filter`，覆盖全局设置。

### rate_limit — 限流

```yaml
rate_limit:
  storage: "local"              # 本地内存
  algorithm: "sliding_window"   # 限流算法: sliding_window
```

任何路由启用限流时，选择 Redis 存储会导致配置校验失败。当前网关使用本地内存限流。

路由级启用：

```yaml
routes:
  - name: "api"
    middleware:
      rate_limit:
        enabled: true
        qps: 100
```

### request_sign — 请求签名验证

```yaml
request_sign:
  enabled: false
  algorithm: "hmac-sha256"
  sign_header: "X-Signature"
  timestamp_header: "X-Timestamp"
  expire: 300              # 签名有效期（秒）
  secret: "your-secret"
```

### auth_schemes — 认证方案

默认模式或子路径规则启用 `required`、`optional` 时，认证方案必须存在且可用。
- **JWT (`type: jwt`)**：支持对称算法（`HS256`/`HS384`/`HS512`，需配置 `secret`）与非对称算法（`RS256`/`RS384`/`RS512`、`ES256`/`ES384`/`ES512`、`EdDSA`，支持内联 `public_key_pem`、文件 `public_key_file` 或远程 `jwks_url` 自动缓存与密钥轮换），支持可选 `issuer` / `audience` 强校验。
- **API Key (`type: api_key`)**：需指定 `header` 或 `query` 位置，且必须在 `keys` 中至少配置一个非空密钥（常量时间比对，未配密钥时 fail-closed 拒绝启动）。
- **OAuth2 (`type: oauth2`)**：需配置 `http://` 或 `https://` 内省地址（RFC 7662）。
- **项目自定义认证**：在 `internal/auth/` 下实现 `Authenticator` 与 `Driver` 并通过 `init()` 注册后，可直接在 `type` 中指定自定义类型名（详见 [开发与接入指南](developer-guide.md#44-项目自定义认证方式单文件扩展指南)）。

无效配置会阻止启动，运行中的网关热更新失败时会保留上一版处理链。

```yaml
auth_schemes:
  # JWT 认证（对称 HMAC）
  app_user:
    type: "jwt"
    jwt:
      secret: "your-secret-key"
      algorithms: ["HS256"]
      header: "Authorization"
      claims_to_headers:         # 将 JWT claims 映射到请求头传给后端（入站同名头会被强制清除）
        user_id: "X-User-Id"

  # JWT 认证（非对称 + 远程 JWKS 自动轮换）
  oidc_sso:
    type: "jwt"
    jwt:
      algorithms: ["RS256", "ES256", "EdDSA"]
      jwks_url: "https://idp.example.com/.well-known/jwks.json"
      jwks_cache_ttl: 5m
      issuer: "https://idp.example.com"
      audience: "api-gateway"
      claims_to_headers:
        sub: "X-User-Id"

  # API Key 认证
  internal:
    type: "api_key"
    api_key:
      header: "X-API-Key"       # 从 header 读取
      # query: "api_key"        # 或从 query 参数读取
      keys:
        - "${INTERNAL_API_KEY}" # 至少配置一个有效密钥（常量时间比对）

  # OAuth2 认证
  third_party:
    type: "oauth2"
    oauth2:
      introspect_endpoint: "https://auth.example.com/introspect"
      client_id: "gateway"
      client_secret: "secret"
      claims_to_headers:
        sub: "X-User-Id"
```

---

## 服务发现

支持 `static`、`etcd`、`consul`、`nacos`（兼容 v2 / v3）与 `k8s`（EndpointSlice）五种后端。下面列出最常用的 `static` 与 `etcd` 示例，完整多后端配置见 [开发与接入指南](developer-guide.md#1-服务发现后端配置)。

### static — 静态配置

```yaml
discovery:
  type: "static"
  static:
    services:
      user-service:
        - host: "127.0.0.1"
          port: 8081
          weight: 1
        - host: "127.0.0.1"
          port: 8082
          weight: 2
```

### etcd — etcd 注册中心

```yaml
discovery:
  type: "etcd"
  etcd:
    endpoints:
      - "localhost:2379"
    prefix: "/services"      # key 前缀，默认 /services
    timeout: 5s
    username: ""
    password: ""
```

etcd 中的服务实例以 JSON 格式注册在 `{prefix}/{serviceName}/{instanceId}` 路径下：

```json
{
  "host": "10.0.0.1",
  "port": 8081,
  "weight": 1,
  "metadata": { "version": "v2" }
}
```

网关启动时全量加载，之后通过 Watch 实时感知实例上下线。

### Go SDK 的动态服务订阅

对长期依赖的服务，调用 `GetInstances` 一次并保留返回的实例集，它会跟随 Watch 更新到注册器关闭。对临时依赖的服务，使用 etcd 注册器的 `SubscribeInstances`。多个订阅共享 Watch，每个调用方在消费结束时释放自己的订阅。

```go
func watchService(ctx context.Context, registry *etcd.Registry, name string, consume func(*sdk.InstanceSet) error) error {
	set, release, err := registry.SubscribeInstances(ctx, name)
	if err != nil {
		return err
	}
	defer release()
	return consume(set)
}
```

仅需连接地址时，使用 `host, port, ok, err := set.SelectEndpoint()`；空集合返回 `ok == false`。HTTP SDK 返回记录中的原始 `host`，IPv6 旧记录可能为 `::1` 或 `[::1]`，新写入的 IPv6 记录使用方括号以便旧网关转发。它与 `Select` 共享所选策略的轮询进度。需要版本、权重或元数据时使用 `Select`，返回的实例可由调用方独立修改。重复注册同一实例时，传入相同的服务名和实例 ID；首次省略 ID 时，应保留 `Register` 返回的 ID。

---

## 路由配置

```yaml
routes:
  - name: "user-api"
    prefix: "/api/v1/users"        # URL 前缀匹配（严格按路径段边界匹配）
    hosts: ["api.example.com"]     # 可选：精确域名或通配符域名（*.example.com）
    methods: ["GET", "POST"]       # 可选：限定 HTTP 方法
    strip_prefix: false             # 是否去掉前缀再转发
    service: "user-service"         # 后端服务名（对应 discovery 中的服务）
    type: "http"                    # 协议类型: http（默认）/ websocket / sse
    timeout: 5s                     # 请求超时
    load_balancer: "round_robin"    # 负载均衡策略
    slow_start: 60s                 # 可选：新实例线性权重预热（10% -> 100%）
    max_request_body_size: 5242880  # 路由级请求体大小限制（可选，覆盖全局）
    retry:                          # 重试配置（仅幂等方法）
      count: 2
      conditions: ["5xx", "timeout", "connect_error"]
    circuit_breaker:                # 可选：按服务实例熔断保护
      enabled: true
      threshold: 5
      timeout: 30s
    mirror:                         # 可选：异步旁路流量镜像（不阻塞主链路）
      service: "user-shadow"
      ratio: 0.1
      timeout: 3s
      max_concurrent: 64
    middleware:                      # 路由级中间件
      concurrency:                  # 可选：路由级并发舱壁隔离（超限返回 503）
        enabled: true
        max_concurrent: 200
      auth:
        scheme: "app_user"
      rate_limit:
        enabled: true
        qps: 100
        key_by: "ip"                # ip（默认）/ header / claim
        # key_name: "X-Tenant-ID"   # key_by 为 header 或 claim 时必填
      request_sign:
        enabled: true
      ip_filter:
        mode: "whitelist"
        list: ["10.0.0.0/8"]
      compression:                  # 可选：Gzip 响应压缩
        enabled: true
        min_length: 1024
      cache:                        # 可选：热点 GET 响应缓存（有界 LRU + singleflight）
        enabled: true
        ttl: 30s
        max_entries: 1000
      rewrite:
        path_regex: '^/api/v1/users/(\d+)$'
        path_replacement: '/v2/users/$1'
        add_headers:
          X-Gateway: "true"
        remove_headers:
          - "X-Internal"
        add_response_headers:
          X-Served-By: "goairix-gateway"
        remove_response_headers:
          - "Server"
```

### 负载均衡策略

| 策略 | 值 | 说明 |
|------|-----|------|
| 轮询 | `round_robin` | 依次分配请求 |
| 加权轮询 | `weighted` | 按 weight 比例分配 |
| 随机 | `random` | 随机选择实例 |
| IP 哈希 | `ip_hash` | 同一 IP 固定到同一实例 |
| 最少连接 | `least_conn` | 选择当前连接数最少的实例 |

### WebSocket 路由

```yaml
routes:
  - name: "ws"
    prefix: "/ws"
    service: "ws-service"
    type: "websocket"
    websocket:
      heartbeat: 30s
      max_connections: 1000
```

### SSE 路由

```yaml
routes:
  - name: "events"
    prefix: "/events"
    service: "event-service"
    type: "sse"
    sse:
      retry: 3000           # 客户端重连间隔（毫秒）
      keepalive: 30s         # 心跳间隔
```

### 灰度发布

```yaml
routes:
  - name: "user-api"
    prefix: "/api/v1/users"
    service: "user-service"
    canary:
      - weight: 90
        service: "user-service"
      - weight: 10
        service: "user-service-v2"
        match:
          headers:
            X-Canary: "true"   # 匹配特定请求头
```

---

## 配置中心（可选）

也可以在 `.env` 文件中指定 etcd 引导参数，让远端 YAML 覆盖本地配置中的对应项。

```env
CONFIG_CENTER_TYPE=etcd
CONFIG_CENTER_ETCD_ENDPOINTS=localhost:2379
CONFIG_CENTER_ETCD_KEY=/gateway/config
CONFIG_CENTER_ETCD_TIMEOUT=5s
```

已有的进程环境变量优先于 `.env`。两者都可以覆盖配置中心与本地 YAML 中对应的配置项。

## 发布前核对注册前缀

同一 etcd 集群内，HTTP 和 gRPC 前缀必须分属不同目录。旧网关会读取 HTTP 前缀下的所有 key。发布前把所有仍在运行和即将部署的发布者、订阅者各列一行。同一集群不同域名或节点地址都填写同一个集群标识，可用 `etcdctl endpoint status -w json` 的 `header.cluster_id` 核对。

从渲染后的 Compose 或 Pod 配置、挂载的配置文件、远端配置和进程环境确认最终生效值。网关读取 `discovery.etcd.prefix`，配置中有该项时可由 `GATEWAY_DISCOVERY_ETCD_PREFIX` 覆盖。应用的 HTTP 发布读取 `gateway.etcd.prefix` 或 `GATEWAY_ETCD_PREFIX`，gRPC 读取 `etcd.grpc.key_prefix` 或 `GRPC_ETCD_PREFIX`。也要列出 SDK 或 RPC 代码显式传入的命名空间。HTTP 与 gRPC 采用各自缺省值时填空字符串，分别对应 `/services/` 和 `/grpc/`。SDK 显式使用 `WithPrefix("")` 时填 `/`。HTTP 相对前缀和重复的斜杠均按原样填写，以匹配旧进程读写的实际 key。

例如，准备 `registry-prefixes.json` 并在部署前执行校验。相同目录或一方包含另一方时，命令退出码非零，发布流程应停止。

```json
[
  {"cluster":"prod-1","process":"gateway-old","protocol":"http","prefix":"/services/"},
  {"cluster":"prod-1","process":"orders-http","protocol":"http","prefix":"/services/"},
  {"cluster":"prod-1","process":"files-grpc","protocol":"grpc","prefix":"/app/"},
  {"cluster":"prod-1","process":"files-grpc-client","protocol":"grpc","prefix":"/app/"}
]
```

```sh
go run ./cmd/registry-preflight < registry-prefixes.json
```

发布后从网关管理清单核对 HTTP 服务端口、版本与状态，通过网关发起一次 HTTP 请求。再由独立的 gRPC 客户端解析同集群中的服务名并调用，其端口应与 gRPC listener 一致。
