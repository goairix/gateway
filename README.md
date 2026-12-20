# Gateway

Gateway 是一个用 Go 编写的无状态 API 网关。它按路径匹配路由，在网关侧完成鉴权、限流和负载均衡，再将 HTTP、WebSocket 或 SSE 请求转发给上游服务。路由由网关统一配置。使用 Go SDK 的服务可以向 etcd 注册实例，供网关发现。

`gateway` 负责业务转发，可独立启动。配套的 `gateway-admin` 提供 React 运维页面，用于查看节点状态、管理路由和服务、监控流量和追踪配置发布。

## 本地运行

需要 Go 1.26.11 或更高版本。在仓库根目录执行以下命令，使用静态配置启动网关。

```sh
CONFIG_CENTER_TYPE=static go run ./cmd/gateway -config gateway.yaml
```

另开终端，检查网关是否就绪。

```sh
curl -fsS http://127.0.0.1:8080/health
```

仓库自带的路由将 `/api/v1/users` 转发给 `user-service`，示例上游地址是 `127.0.0.1:8081`。要验证业务转发，请先启动该服务，或把 `discovery.static.services.user-service` 改为实际地址。此路由默认要求 JWT，`/api/v1/users/login` 等例外路径在路由的鉴权规则中定义。部署时请替换示例 JWT 密钥。[默认配置](gateway.yaml)

## 部署

| 方式 | 默认部署 | 管理端如何找到网关 |
| --- | --- | --- |
| [根目录 Dockerfile](Dockerfile) | 独立构建单镜像网关（非 root 运行，内置 `/health` 健康检查），支持 `BUILDER_IMAGE` / `RUNTIME_IMAGE` / `ALPINE_MIRROR` / `GOPROXY` 构建参数，可直接配合 `goairix stack build gateway` 使用。 | 单独部署管理端或按需配置状态端点。 |
| [Docker Compose](deploy/docker/README.md) | 单机运行一个网关和一个管理端。宿主机 `127.0.0.1:8080` 直连网关，`127.0.0.1:9090` 访问管理端。 | 通过容器网络访问 `gateway:9101`。 |
| [Kubernetes](deploy/k8s/README.md) | 网关使用 Deployment，默认两个副本，业务 Service 向就绪 Pod 分流。管理端单独部署。 | 通过无头 Service 发现各 Pod 的状态地址，随扩缩容和滚动更新调整。 |

独立构建网关镜像示例（支持自定义私有仓库基础镜像）：

```sh
docker build \
  --build-arg BUILDER_IMAGE=harbor.corp.internal/base/golang:1.26.11-alpine \
  --build-arg RUNTIME_IMAGE=harbor.corp.internal/base/alpine:3.21 \
  --build-arg ALPINE_MIRROR=mirrors.aliyun.com \
  --build-arg GOPROXY=https://goproxy.cn,direct \
  -t goairix/gateway:latest .
```

Compose 与 Kubernetes 的镜像都将仓库根目录的 `gateway.yaml` 复制到 `/etc/gateway/gateway.yaml`（根目录 `Dockerfile` 复制到 `/app/gateway.yaml`，可通过 `-config` 或挂载覆盖）。Compose 默认在该路径挂载宿主机文件，Kubernetes 默认读取镜像内的文件。管理员账号与节点状态令牌在部署时单独提供。

## 路由配置与服务发现

`config_center.type` 决定**从哪里读取路由配置**，也决定管理端可以执行哪些操作。

| 配置来源 | 如何变更路由 |
| --- | --- |
| 本地 YAML（默认） | 编辑 `gateway.yaml` 并重启网关加载。管理端可查看路由、试算路径和核对节点配置，路由只读。 |
| etcd | 网关加载本地引导配置，合并指定 etcd key 中的配置并监听更新。管理端支持新增、编辑和删除路由，预览后发布，逐节点确认生效，也可从发布记录回滚。 |

`discovery.type` 决定**从哪里获取上游实例**。选择 `static` 时，在 YAML 中填写服务名、地址和端口。选择 `etcd` 时，网关跟踪已注册实例的上下线。这两个选项独立，例如可以把路由写在本地 YAML，同时通过 etcd 发现上游实例。[配置与 SDK 使用手册](docs/usage.md)

### 转发路径示例

假设全局入口前缀 `server.route_prefix` 为 `/v1`，业务路由的 `prefix` 为 `/users`。请求 `/v1/users/info?id=42` 会先去掉 `/v1`，再匹配 `/users` 路由。上游收到的路径取决于该路由的 `strip_prefix` 设置。

| 路由设置 | 上游收到 |
| --- | --- |
| `strip_prefix: false`（默认） | `/users/info?id=42` |
| `strip_prefix: true` | `/info?id=42` |

路由可分别配置 JWT、API Key 或 OAuth2 鉴权，并按子路径调整鉴权规则。灰度发布可按权重或请求头选择目标服务。链路追踪、指标和日志支持通过 OTLP 上报。[配置手册](docs/usage.md)

## 运维管理端

管理端使用部署时提供的单个管理员账号登录。网关与管理端通过同一个 `GATEWAY_STATUS_TOKEN` 访问节点状态接口。每个节点分别报告已加载的配置，运维人员可以在发布后定位仍待同步或无法连接的节点。

服务页可查看发现来源、实例及关联路由。在 etcd 配置模式下可暂停服务流量、上下线实例或调整权重。流量监控默认关闭，需要时在网关配置中开启 `metrics.admin_traffic_enabled`。原生启动命令、账号文件格式和发布流程见[管理端使用说明](docs/gateway-admin.md)。

## 许可证

[MIT](LICENSE)
