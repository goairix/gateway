# 网关管理端

每个管理端进程连接一个环境，使用与该环境网关相同的引导配置及配置中心环境变量。管理端使用 `config_center.type` 选择配置来源。`discovery.type` 可独立选择静态实例或服务注册中心。

## 启动

从网关模块根目录编译。React 页面随管理端二进制分发。

```sh
go build -o gateway ./cmd/gateway
go build -o gateway-admin ./cmd/gateway-admin
```

为各节点和管理端设置同一个 `GATEWAY_STATUS_TOKEN`，为管理端设置 `GATEWAY_ADMIN_PASSWORD`。下面示例在同一台机器运行两个节点，两个 YAML 使用不同的业务监听端口，etcd 模式指向同一个目标 key。

```sh
./gateway -config /etc/gateway/a.yaml -status-listen 127.0.0.1:9101
./gateway -config /etc/gateway/b.yaml -status-listen 127.0.0.1:9102
./gateway-admin -config /etc/gateway/a.yaml -environment staging \
  -listen 127.0.0.1:9090 \
  -nodes a=http://127.0.0.1:9101,b=http://127.0.0.1:9102
```

浏览器访问 `http://127.0.0.1:9090`，以 `operator` 登录。可用 `-operator` 设置运维账号名称。可选的 `GATEWAY_VIEWER_PASSWORD` 启用只读账号 `viewer`。跨主机访问时通过内网 HTTPS 反向代理保护 Basic 凭据和节点令牌。`-nodes` 应填写每个网关实例独立的状态地址；负载均衡地址无法逐节点确认。状态端口默认关闭。

## 发布与回滚

1. 核对环境和路由。静态模式支持查看本地期望路由和每台节点的实际路由。静态模式或只读账号提交写请求会收到 HTTP 403。
2. 在 etcd 环境编辑已有路由的超时，例如从 `5s` 改为 `8s`，预览差异后提交。后台比较配置 key 的修订号，同一事务写入配置和历史记录。配置已被其他人修改时返回 HTTP 409，刷新后重新预览。
3. 查看每台节点的生效时间和路由详情。节点返回与当前请求处理器一起原子切换的路由摘要。摘要相同表示路由内容一致，后端服务的可用性仍由业务探测验证。未连通的节点显示不可达，摘要不同的节点显示待同步。
4. 从历史记录预览并恢复该次操作**之前的整组路由**。如果此后其他路由也发生变化，预览会列出受影响的路由。回滚在当前配置文档上替换路由，保留当前非路由设置，并生成新的历史记录。

管理端需要配置 key 以及 `<key>/admin/history/`、`<key>/admin/snapshots/` 两个前缀的 etcd 读写权限。页面显示最近 50 条记录。回滚恢复路由值，可能重新排版该段 YAML 或改变其注释。历史路由快照可能含有业务原先配置的自定义请求头，应与原配置使用相同的访问控制。

## 前端开发与验收

```sh
cd internal/admin/web
npm ci
npm run build
```

重新构建管理端即可使用更新后的 React 页面。双节点验收脚本使用独立 Docker etcd、临时目录和本机回环端口，从模块根目录运行：

```sh
python3 scripts/verify_route_release.py
```
