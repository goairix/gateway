# Gateway

Gateway 是一个面向生产的高性能无状态 Go API 网关（`v1.0 GA`）。它按路径段边界匹配路由，在网关侧完成安全清洗、IP 过滤、限流、认证、规范化请求签名与负载均衡，并通过专用连接池将 HTTP/HTTPS、WebSocket 或 SSE 请求转发至上游服务（支持幂等重试与实例级熔断）。

- **多注册中心支持**：内置 `static`、`etcd`、`consul`、`nacos`（兼容 v2/v3）、`k8s`（EndpointSlice）五种服务发现后端，并提供零依赖 `discovery` 抽象与驱动注册表便于扩展。
- **配套运维台 (`gateway-admin`)**：嵌入式 React SPA，支持路由查看/模拟、etcd 事务发布与回滚、多节点配置一致性核对、服务流量管控与实时流量统计。
- **独立客户端 SDK (`github.com/goairix/gateway/sdk`)**：零第三方依赖核心模块 + 四个按需引入的独立后端子模块（`sdk/etcd`、`sdk/consul`、`sdk/nacos`、`sdk/k8s`），供上游微服务注册、优雅排空（`draining`）与客户端服务发现。

## 文档导航

- [架构与技术细节](docs/architecture.md) — 模块边界、请求管线、安全模型、代理/熔断/重试与优雅关闭设计
- [开发与接入指南](docs/developer-guide.md) — 5 种服务发现后端配置、自定义后端扩展、Go SDK 与请求签名对接
- [配置与 SDK 详细手册](docs/usage.md) — 完整配置项参考与运维说明
- [运维管理端使用说明](docs/gateway-admin.md) — `gateway-admin` 部署、账号配置与发布流程
- [v0.x → v1.0 GA 迁移指南](MIGRATION.md) — 破坏性变更清单与升级步骤

## 本地运行

需要 Go 1.26 或更高版本。在仓库根目录执行以下命令，使用静态配置启动网关：

```sh
CONFIG_CENTER_TYPE=static go run ./cmd/gateway -config gateway.yaml
```

检查探针是否就绪：

```sh
curl -fsS http://127.0.0.1:8080/livez
curl -fsS http://127.0.0.1:8080/readyz
curl -fsS http://127.0.0.1:8080/health
```

仓库自带的示例配置将 `/api/v1/users` 转发给 `user-service`（`127.0.0.1:8081`）。生产部署请务必替换示例中的 JWT 密钥。[示例配置](gateway.yaml)

## 开发与测试

```sh
make vet         # 静态检查（根模块 + sdk）
make test        # 运行根模块与 sdk 的 -race 测试套件
make test-web    # 运行管理端前端测试
make build       # 构建 gateway / gateway-admin / registry-preflight
make bench       # 运行核心热路径基准测试
```

## 部署

| 方式 | 说明 | 管理端如何发现网关 |
| --- | --- | --- |
| [根目录 Dockerfile](Dockerfile) | Alpine 单镜像构建（非 root 运行，内置 `/readyz` 健康检查），支持自定义镜像与 `GOPROXY` 构建参数。 | 单独部署管理端或配置状态端点。 |
| [Docker Compose](deploy/docker/README.md) | 单机运行只读根文件系统的 `gateway` 与 `gateway-admin`（前端构建集成在多阶段 Dockerfile 中）。 | 容器内网访问 `gateway:9101`。 |
| [Kubernetes](deploy/k8s/README.md) | 含 Deployment、Resources、`PodDisruptionBudget`、`/livez` 与 `/readyz` 探针、`readOnlyRootFilesystem: true`。 | 通过无头 Service `gateway-nodes:9101` 动态发现全部 Pod。 |

## 许可证

[MIT](LICENSE)
