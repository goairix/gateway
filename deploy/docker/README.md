# Docker Compose 部署

以下命令从 gateway 仓库根目录执行。需要 Docker Compose v2 或更新版本。

## 准备账号和节点令牌

首次部署时在宿主机创建一个私有目录，保存账号文件和随机令牌。已有账号可以放在同一路径，格式见[管理员配置与登录](../../docs/gateway-admin.md#管理员配置与登录)。

```sh
secret_dir="$HOME/.config/gateway-deploy"
mkdir -p "$secret_dir" && chmod 700 "$secret_dir"
export GATEWAY_ADMIN_ACCOUNT_FILE="$secret_dir/account.json"
(umask 077
  test -e "$GATEWAY_ADMIN_ACCOUNT_FILE" || printf '{"username":"admin","password":"%s"}\n' "$(openssl rand -hex 24)" > "$GATEWAY_ADMIN_ACCOUNT_FILE"
  test -e "$secret_dir/status-token" || openssl rand -hex 32 > "$secret_dir/status-token"
)
chmod 444 "$GATEWAY_ADMIN_ACCOUNT_FILE"
export GATEWAY_STATUS_TOKEN="$(cat "$secret_dir/status-token")"
```

账号文件通过 Compose 文件型 Secret 挂载。私有目录限制宿主机访问，文件的读权限允许容器内的 UID 65532 读取。新开终端时需重新设置上面两个环境变量。

## 启动和检查

使用 etcd 发现时，先汇总本次部署和已有进程的实际注册前缀。在发布流水线中运行 `go run ./cmd/registry-preflight < registry-prefixes.json`，成功后继续部署。[清单格式与环境变量](../../docs/usage.md#发布前核对注册前缀)

```sh
docker compose -f deploy/docker/compose.yaml up -d --build
curl -fsS http://127.0.0.1:8080/health
```

网关直接监听业务入口 <http://127.0.0.1:8080>。打开 <http://127.0.0.1:9090> 登录管理端，在「节点状态」查看 `gateway`。两个入口均绑定本机，可分别设置 `GATEWAY_PORT` 和 `GATEWAY_ADMIN_PORT`。管理端通过容器网络访问 `gateway:9101`。

如果已运行旧版 Compose，在首次更新的 `up` 命令中加上 `--remove-orphans`，以释放旧入口容器占用的业务端口。

编辑[网关配置](../../gateway.yaml)可添加上游和路由。默认静态模式下管理端只读。接入已有 etcd 时，给网关和管理端使用同一套配置中心参数，见[管理端说明](../../docs/gateway-admin.md)。更新静态配置、账号或令牌后，执行 `docker compose -f deploy/docker/compose.yaml up -d --force-recreate` 重新挂载并加载。

```sh
docker compose -f deploy/docker/compose.yaml logs --tail=50
docker compose -f deploy/docker/compose.yaml down
```

## 单独构建网关镜像与自定义基础镜像

如需单独构建网关镜像（例如在 `goairix stack build gateway` 或 CI 中使用），可直接使用仓库根目录的 [Dockerfile](../../Dockerfile)，并通过 `--build-arg` 指定私有仓库基础镜像与代理：

```sh
docker build \
  --build-arg BUILDER_IMAGE=harbor.corp.internal/base/golang:1.26.11-alpine \
  --build-arg RUNTIME_IMAGE=harbor.corp.internal/base/alpine:3.21 \
  --build-arg ALPINE_MIRROR=mirrors.aliyun.com \
  --build-arg GOPROXY=https://goproxy.cn,direct \
  -t goairix/gateway:latest .
```

`deploy/docker/gateway.Dockerfile` 同样兼容 `BUILDER_IMAGE`（默认回落 `${GO_IMAGE}`）与 `GOPROXY` 构建参数。
