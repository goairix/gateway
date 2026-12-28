# Gateway v1.0 架构与技术细节

本文档披露 `github.com/goairix/gateway`（v1.0 GA）的整体架构、模块边界、请求处理管线、安全模型、服务发现抽象、高可用代理与可观测性设计。

---

## 1. 模块与包可见性边界

`gateway` 定位为 **Binary-first 网关服务 + 独立 Go 客户端 SDK**（根模块零公开 Go 包 API，内部实现全部收敛至 `internal/`）：

```text
gateway/
├── cmd/
│   ├── gateway/                # 数据面网关主程序（HTTP/HTTPS/SSE/WebSocket + 可选内网状态监听）
│   ├── gateway-admin/          # 控制面运维台（嵌入式 React SPA + etcd 发布/回滚/巡检）
│   └── registry-preflight/     # HTTP / gRPC 注册中心前缀冲突预检工具
├── internal/
│   ├── auth/                   # 统一认证抽象（Authenticator/Driver 注册表）及内置驱动（jwt/jwks、api_key、oauth2）
│   ├── discovery/              # 服务发现抽象、快照缓存与驱动注册表
│   │   ├── etcd/               # etcd 后端子包（复用 goairix/registry/backend/etcd，支持 TLS）
│   │   ├── consul/             # Consul 后端子包（Catalog + Health Blocking Query）
│   │   ├── nacos/              # Nacos 后端子包（兼容 Nacos v2 / v3 gRPC 推送 + 目录刷新）
│   │   └── k8s/                # Kubernetes 后端子包（EndpointSlice SharedIndexInformer）
│   ├── config/                 # 配置加载、校验、路由策略与热更新
│   ├── health/                 # /livez, /readyz, 脱敏 /health 探针
│   ├── logger/                 # 纯 stdlib log/slog + otelslog（无磁盘轮转依赖）
│   ├── metrics/                # OpenTelemetry 指标（请求计数/时延、活跃连接、熔断状态）
│   ├── middleware/             # 链路追踪、访问日志、恢复、逐跳头清理、CORS、IP 过滤、限流、认证、签名、重写
│   ├── proxy/                  # HTTP(Rewrite + 专用连接池 + 重试 + 熔断)、SSE、WebSocket
│   ├── router/                 # 路径段边界最长前缀匹配、灰度路由、5 种负载均衡器
│   ├── server/                 # 网关 HTTP 服务器、热更新原子切换与优雅关闭
│   ├── telemetry/ & trace/     # OTel Runtime 组装
│   └── admin/                  # 运维台后端、认证限流、发布历史裁剪与前端构建产物
└── sdk/                        # 独立零依赖 Go Module: github.com/goairix/gateway/sdk（公共接口 + InstanceSet）
    ├── etcd/                   # 独立子模块: github.com/goairix/gateway/sdk/etcd
    ├── consul/                 # 独立子模块: github.com/goairix/gateway/sdk/consul
    ├── nacos/                  # 独立子模块: github.com/goairix/gateway/sdk/nacos
    └── k8s/                    # 独立子模块: github.com/goairix/gateway/sdk/k8s（EndpointSlice 只读发现）
```

**SemVer 稳定承诺**：
- 根模块内部实现（含 `internal/discovery`）全部收口至 `internal/`，对外仅承诺 `cmd/*` 命令行参数、YAML 配置协议与 HTTP/探针/管理端接口的稳定性，不背负内部 Go 包 API 的历史包袱。
- `github.com/goairix/gateway/sdk` 为零第三方依赖独立模块，四个后端分别作为独立子模块 `sdk/{etcd,consul,nacos,k8s}` 发布，业务方按需引入对应后端，不产生无关依赖传递。

---

## 2. 请求处理管线与安全不变量

```mermaid
flowchart LR
    Client["Client"] --> Mux{"Probe?"}
    Mux -->|"/livez /readyz /health"| Health["Health Handlers"]
    Mux -->|"/*"| Metrics["Metrics (Bounded Route & Method)"]
    Metrics --> Tracing["Tracing (OTel W3C)"]
    Tracing --> AccessLog["AccessLog / Traffic"]
    AccessLog --> Recovery["Recovery (Hijack-Safe)"]
    Recovery --> HopByHop["SanitizeHopByHop"]
    HopByHop --> CORS["CORS (Vary: Origin)"]
    CORS --> GlobalIP["Global IPFilter"]
    GlobalIP --> Match["Router (Prefix + Host + Method)"]
    Match --> MaxBody["MaxBytesReader (10 MiB default)"]
    MaxBody --> RouteIP["Route IPFilter"]
    RouteIP --> Bulkhead["Concurrency Bulkhead"]
    Bulkhead --> RateLimit["RateLimit (IP / Header)"]
    RateLimit --> Auth["Auth (HMAC / RS / ES / EdDSA + JWKS)"]
    Auth --> ClaimRL["RateLimit (Claim, optional)"]
    ClaimRL --> Sign["RequestSign (Canonical HMAC)"]
    Sign --> Gzip["Gzip Compression"]
    Gzip --> Cache["LRU GET Response Cache (singleflight)"]
    Cache --> Rewrite["Path Regex & Req/Resp Header Rewrite"]
    Rewrite --> Canary["Canary + Service Controls + SlowStart"]
    Canary --> LB["Load Balancer + Async Traffic Mirror"]
    LB --> Dispatch{"Protocol"}
    Dispatch -->|"http"| HTTP["HTTPProxy (Rewrite + Pool + Retry + CB)"]
    Dispatch -->|"sse"| SSE["SSEProxy (Flush + Keepalive + Deadlines)"]
    Dispatch -->|"websocket"| WS["WebSocketProxy (Origin Check + Relay)"]
```

### 关键安全不变量
1. **认证与限流在实例选择之前执行**：未认证、被封禁或触发限流的请求会直接返回 `401`/`403`/`429`，不会触发上游发现、探测后端可用性或占用 `LeastConn` 连接槽。
2. **身份头强制清洗**：`middleware.NewAuth` 在评估 `none` / `optional` / `required` 模式前无条件删除客户端入站的所有 `claims_to_headers` 目标头；未携带某 claim 时不会残留客户端伪造值。
3. **逐跳头防剥离**：`middleware.SanitizeHopByHop` 在认证与重写之前清理客户端在 `Connection` 头中声明的字段，杜绝 `Connection: X-User-Id` 借反向代理删除网关注入头。
4. **防 `X-Forwarded-*` 伪造与可信代理**：HTTP / SSE 代理统一使用 `httputil.ReverseProxy.Rewrite` + `SetXForwarded()`，WebSocket 代理显式重写 `X-Forwarded-*`；`IPFilter` / `RateLimit` / `IPHash` 默认仅信任 `r.RemoteAddr`，配置 `server.trusted_proxies` 后按自右向左首个非可信跳提取真实客户端 IP。
5. **协议隔离与防 CSWSH**：仅当路由显式配置 `type: websocket` 时才允许协议升级；WebSocket 升级严格校验 `Origin`（匹配 `cors.allowed_origins` 或强制同源），并限制单消息大小（16 MiB）。
6. **规范化请求签名**：`RequestSign` 对 `METHOD\nPATH\nRAW_QUERY\nTIMESTAMP\nSHA256_HEX(BODY)` 计算 HMAC（支持 `hmac-sha256` / `hmac-sha512`），杜绝跨方法/跨路径重放与大请求体 OOM；空密钥与缺失认证方案均遵循 **Fail-Closed** 原则。
7. **链路采样防 DoS**：默认忽略外部非可信客户端的 `X-Trace-Id` 强制采样标记（内网可信场景可通过 `telemetry.trust_legacy_headers: true` 显式开启）。

---

## 3. 服务发现架构与容灾

- **统一缓存与零分配热路径**：`discovery.Cache` 为所有动态后端维护 `all`（管理面清单，自动剔除敏感 `Metadata`）和 `up`（`InstanceSnapshot` 不可变只读视图）。热路径配合 `WithServiceControls` 的原子指针缓存实现 **0 allocs/op**。
- **故障容灾**：当 etcd / Consul / Nacos 发生短暂断联或切主时，后端将 `Available` 置为 `false` 但**保留本地最新有效快照**，配合退避+抖动重连，保障数据面不中断。
- **驱动注册表**：各后端在 `init()` 通过 `discovery.Register(name, factory)` 注册；业务方只需实现 `discovery.Discovery`（及可选 `Snapshotter`、`Inventorier`、`Pinger`）即可无缝扩展新注册中心。
- **探针解耦**：
  - `/livez`：进程存活探针，不访问外部注册中心。
  - `/readyz`：流量就绪探针，仅检测路由管线已加载且未进入关闭态，避免注册中心抖动导致 Kubernetes 同时摘掉所有网关 Pod。
  - `/health`：综合健康诊断端点，对外仅输出脱敏后的 `"up"` / `"down"`，真实错误写入服务端日志。

---

## 4. 高性能代理、重试、熔断与优雅关闭

- **专用连接池**：`HTTPProxy` 使用独立 `http.Transport`（`MaxIdleConns: 1024`, `MaxIdleConnsPerHost: 128`, `ForceAttemptHTTP2: true`），彻底避免 `http.DefaultTransport` 每主机 2 个空闲连接的吞吐瓶颈。
- **幂等重试与实例切换**：配置 `route.retry` 时，对幂等请求（`GET`/`HEAD`/`OPTIONS`，以及 1 MiB 以内可缓冲请求体的 `PUT`）在命中 `5xx`/`timeout`/`connect_error` 时自动排空响应体并切换备用健康实例重试。
- **实例级熔断器**：配置 `route.circuit_breaker` 时，按 `(service, instanceID)` 维护 Closed → Open → HalfOpen 状态机，熔断打开时自动尝试故障转移至其他健康实例，并将状态变化精确上报至 `gateway_circuit_breaker_state` 指标及 `/routes/status` 管理端点。
- **慢启动预热（Slow Start）**：配置 `route.slow_start` 后，根据新上线实例的 `RegisteredAt` 在预热窗口内将有效权重从 `10%` 线性爬坡至 `100%`（未显式指定权重策略时自动启用平滑加权轮询）。
- **异步旁路流量镜像（Traffic Mirroring）**：配置 `route.mirror` 后按比例异步采样复制请求至影子服务，使用独立超时、有界请求体缓冲与并发信号量（满载自动丢弃），绝不阻塞或污染主链路。
- **响应压缩与热点缓存**：支持路由级 Gzip 压缩（`sync.Pool` 复用 Writer，自动跳过 SSE/WS/小响应/媒体流）以及基于有界 LRU + `singleflight` 的匿名 GET 响应缓存（严格遵循 `Cache-Control` 与 `Authorization`/`Cookie` 绕过语义）。
- **优雅关闭**：`Server` 将可取消的 `BaseContext` 绑定至 `http.Server`：收到 `SIGTERM`/`SIGINT` 后先将 `/readyz` 置为 `503`，取消 `BaseContext` 通知活跃 SSE 流有序退出，调用 `WebSocketProxy.Shutdown` 发送 `CloseGoingAway` 帧并等待 `relay` 协程结束，最后排空所有在途 HTTP 请求并刷出 OTel 遥测数据。

---

## 5. 管理面控制平面（`gateway-admin`）

- 嵌入独立构建的 React SPA（`internal/admin/web`），提供 `/healthz` 探针、CSP/Referrer-Policy/CrossOriginProtection 安全响应头。
- 管理员账号文件支持明文 `password` 或预生成的 bcrypt `password_hash`，登录与 BasicAuth 均在进入 bcrypt 信号量前按客户端 IP 限流防暴破与 DoS。
- 发布/回滚采用 etcd 事务（CAS `ModRevision`）防并发覆盖，并在提交后自动裁剪超过保留上限（默认 100 条）的历史记录与快照；支持通过 `-webhook-url` / `GATEWAY_ADMIN_WEBHOOK_URL` 异步推送变更审计 Webhook 事件，并提供脱敏 YAML 导出（`GET /api/config/export`）与导入差异预览（`POST /api/config/import/preview`）。
