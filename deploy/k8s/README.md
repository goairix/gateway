# Kubernetes 部署

以下命令从 gateway 仓库根目录执行。先确认 kubectl 指向目标集群。网关是无状态 Deployment，默认两个副本，可并行启动。业务 Service 将新连接分发给就绪 Pod。管理端通过独立的无头 Service 发现 Pod IP，逐个读取配置生效状态，包括已分配 IP 但尚未就绪的 Pod。

## 准备镜像

```sh
docker build -f deploy/docker/gateway.Dockerfile -t gateway:local .
docker build -f deploy/docker/gateway-admin.Dockerfile -t gateway-admin:local .
```

本地 kind 集群使用 `kind load docker-image gateway:local gateway-admin:local --name <集群名>`。其他集群请将两个镜像推送到节点可拉取的仓库，并分别修改 [gateway.yaml](gateway.yaml) 和 [gateway-admin.yaml](gateway-admin.yaml) 中的 `image`。构建平台须匹配节点架构。

两个镜像都内置[根目录配置](../../gateway.yaml)，启动时读取 `/etc/gateway/gateway.yaml`。部署时可在同一路径只读挂载外部文件进行覆盖。接入 etcd 时，给网关和管理端设置相同的 `CONFIG_CENTER_TYPE=etcd`、`CONFIG_CENTER_ETCD_ENDPOINTS` 和 `CONFIG_CENTER_ETCD_KEY`。[配置中心说明](../../docs/usage.md)

## 准备 Secret

先准备一个私有的本地账号 JSON 文件，格式见[管理员配置与登录](../../docs/gateway-admin.md#管理员配置与登录)。网关与管理端共享一个随机状态令牌，账号 Secret 仅挂载给管理端。

```sh
kubectl create namespace gateway-system
openssl rand -hex 32 | tr -d '\n' | kubectl -n gateway-system create secret generic gateway-status \
  --from-file=token=/dev/stdin
kubectl -n gateway-system create secret generic gateway-admin-account \
  --from-file=account.json=/secure/path/account.json
```

## 部署和检查

使用 etcd 发现时，先汇总本次部署和已有进程的实际注册前缀。在发布流水线中运行 `go run ./cmd/registry-preflight < registry-prefixes.json`，成功后继续部署。[清单格式与环境变量](../../docs/usage.md#发布前核对注册前缀)

```sh
kubectl -n gateway-system apply -f deploy/k8s/gateway.yaml -f deploy/k8s/gateway-admin.yaml
kubectl -n gateway-system rollout status deployment/gateway
kubectl -n gateway-system rollout status deployment/gateway-admin
kubectl -n gateway-system port-forward svc/gateway-admin 9090:9090
```

打开 <http://127.0.0.1:9090>，登录后在「节点状态」按 Pod IP 查看每个网关副本，可与 `kubectl -n gateway-system get pods -l app=gateway -o wide` 对照。另开终端执行 `kubectl -n gateway-system port-forward svc/gateway 8080:8080`，通过 <http://127.0.0.1:8080/health> 检查业务入口。

如果已应用过旧版 StatefulSet 清单，请先确认新 Deployment 已就绪，再删除旧的 `statefulset/gateway`。两个工作负载资源可以同时存在，单独执行 apply 会保留旧资源。

## 更新和扩容

- 更新镜像内的默认配置时，重新构建两个镜像并发布新标签。更换状态令牌后重启两个工作负载。轮换账号仅需更新账号 Secret 并重启管理端。
- 调整 Deployment 的 `replicas`，或执行 `kubectl -n gateway-system scale deployment/gateway --replicas=4`。管理端会在 DNS 缓存更新后的轮询中看到新的副本列表。
- 管理端默认单副本，会话保存在进程内。通过 HTTPS 反向代理开放管理端时，给管理端容器加上 `-secure-cookie` 参数。
