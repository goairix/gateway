# 从 v0.x 迁移到 v1.0 GA 指南

`v1.0.0` 是 `github.com/goairix/gateway` 及 `github.com/goairix/gateway/sdk` 的首个 GA 稳定版本。为在冻结 SemVer 之前消除安全隐患与架构技术债，本版本包含以下破坏性变更，请在升级前逐项核对。

---

## 1. Go 包可见性与模块结构变更

| 变更项 | v0.x | v1.0 GA | 迁移操作 |
| --- | --- | --- | --- |
| 根模块内部包 | `config`, `discovery`, `middleware`, `proxy`, `router`, `server`, `pkg/*` 为公开包 | 全部收口至 `internal/*`（根模块为纯二进制发布，零公开 Go 包 API） | 业务服务仅依赖独立模块 `github.com/goairix/gateway/sdk` 及按需后端子模块 `sdk/{etcd,consul,nacos,k8s}` |
| 服务发现抽象与多后端 | `discovery.NewEtcdDiscovery` 在根 `discovery` 包，含无操作 `Watch()` | 收口至 `internal/discovery`，移除 `Watch()`，后端拆分为 `internal/discovery/{etcd,consul,nacos,k8s}` 并通过驱动注册表打开 | 网关通过 `gateway.yaml` 的 `discovery.type`（`static`/`etcd`/`consul`/`nacos`/`k8s`）切换后端 |

---

## 2. 安全加固引起的行为变化（重要）

1. **API Key 认证必须配置密钥列表 (`keys`)**
   - v0.x 仅检查 API Key 非空；v1.0 要求在 `auth_schemes.<name>.api_key.keys` 中至少配置一个非空密钥并进行常量时间比对，否则配置加载直接失败。
2. **RequestSign 签名算法升级为规范化格式**
   - v0.x 仅签名 `body + timestamp`（存在跨接口/跨方法重放风险）。
   - v1.0 签名规范改为：`METHOD + "\n" + PATH + "\n" + RAW_QUERY + "\n" + TIMESTAMP + "\n" + HEX(SHA256(BODY))`。
   - 启用 `request_sign.enabled: true` 时必须配置非空 `secret`，否则启动校验拒绝。
3. **WebSocket 路由必须显式声明 `type: "websocket"` 且校验 `Origin`**
   - v0.x 允许任意 `type: http` / `sse` 路由升级为 WebSocket 且无条件放行任意 `Origin`。
   - v1.0 仅允许 `type: "websocket"` 路由升级，并按 `cors.allowed_origins` 或同源策略校验 `Origin`（防止 CSWSH）。
4. **路由前缀严格按路径段边界匹配**
   - v0.x 中 `prefix: "/api/v1/users"` 会误匹配 `/api/v1/users-admin`。
   - v1.0 严格按段边界匹配（仅匹配 `/api/v1/users` 及 `/api/v1/users/...`）。
5. **CORS 预检与 `Vary: Origin`**
   - v1.0 仅拦截携带 `Access-Control-Request-Method` 的 `OPTIONS` 预检请求，普通 `OPTIONS` 透传后端；通配符 `*` 直接输出 `Access-Control-Allow-Origin: *` 而不回显 `Origin`。
6. **默认请求体上限**
   - `server.max_request_body_size` 默认值从 `0`（无上限）调整为 `10485760`（10 MiB）；需要大文件上传的路由可在路由级 `max_request_body_size` 单独覆盖。
7. **外部 `X-Trace-Id` 默认不再强制触发采样**
   - 如内网可信调用方依赖旧版 `X-Trace-Id` 续接并强制采样，请显式配置 `telemetry.trust_legacy_headers: true`。
8. **认证与限流配置校验更严格**
   - 开启限流时 `qps` 必须大于 0；IP 过滤配置 `list` 非空时 `mode` 必须为 `whitelist` 或 `blacklist` 且每项为合法 IP/CIDR。

---

## 3. 日志、部署与探针变更

1. **移除 Zap 与 `file-rotatelogs` 本地文件日志**
   - v1.0 完全使用 `log/slog`（生产 JSON / debug Text）输出至 `stderr`，并支持 OTLP 导出。
   - 不再写入 `var/logs/gateway.log`，Kubernetes/Docker 无需再挂载 `/app/var/logs` 可写卷，可直接开启 `readOnlyRootFilesystem: true`。
2. **Kubernetes 探针路径**
   - 推荐将 `gateway` 的 `livenessProbe` 切换至 `/livez`，`readinessProbe` 切换至 `/readyz`（与注册中心实时连通解耦，防止 etcd/Consul 短暂抖动导致全量 Pod 被摘除）。
   - `gateway-admin` 新增 `/healthz` 探针，推荐替代原先的 `/` 探针。
3. **`/health` 响应脱敏**
   - 对外 `/health` 不再在 JSON 中暴露原始 etcd 错误栈，失败项统一返回 `"down"`，明细记录在服务端日志中。

---

## 4. `gateway/sdk` 升级与多后端子模块说明

- **模块拆分（保持导入路径完全兼容）**：
  - `github.com/goairix/gateway/sdk` 拆分为**零第三方依赖**核心模块（新增 `sdk.Subscriber`、`sdk.ValidateStatus`、`sdk.ErrRegistrationNotSupported`）。
  - 原 `sdk/etcd` 升级为独立子模块 `github.com/goairix/gateway/sdk/etcd`（导入路径不变，升级请同时 `go get github.com/goairix/gateway/sdk/etcd@v1.0.0`）。
  - 新增三个独立后端子模块：`github.com/goairix/gateway/sdk/consul`、`github.com/goairix/gateway/sdk/nacos`、`github.com/goairix/gateway/sdk/k8s`（只读 EndpointSlice 发现）。
- **`sdk/etcd` 修复与增强**：
  - 依赖升级：`go.etcd.io/etcd/client/v3` 升级至 `v3.7.5`。
  - 新增 `etcd.WithTLS(*tls.Config)` 选项，支持连接 HTTPS/mTLS etcd 集群。
  - 修复断线重连失败时覆盖已有 `InstanceSet` 缓存的问题，以及 `errOwnerLost` 后无法自动重注册的问题。
  - `Register` 与 `SetStatus` 新增状态合法性校验（仅允许 `up` / `draining` / `down`）。
