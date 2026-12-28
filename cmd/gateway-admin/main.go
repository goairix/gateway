package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/goairix/gateway/internal/admin"
	// 注册所有内置及项目自定义认证驱动的校验器，使管理端自动识别自定义认证方案。
	_ "github.com/goairix/gateway/internal/auth"
)

func main() {
	path := flag.String("config", "gateway.yaml", "目标环境的网关引导配置")
	addr := flag.String("listen", "127.0.0.1:9090", "管理端监听地址")
	environment := flag.String("environment", "local", "环境名称")
	nodes := flag.String("nodes", "", "逗号分隔的 名称=http(s)://节点状态地址")
	nodesDNS := flag.String("nodes-dns", "", "通过 DNS 发现节点状态端点（服务名:端口），与 -nodes 互斥")
	account := flag.String("account-file", "", "只读管理员配置，默认使用网关配置旁的 gateway-admin-account.json")
	secureCookie := flag.Bool("secure-cookie", false, "HTTPS 反向代理后启用 Secure 会话 Cookie")
	webhookURL := flag.String("webhook-url", "", "发布/回滚/服务控制变更事件 Webhook 通知地址（默认读取 GATEWAY_ADMIN_WEBHOOK_URL）")
	flag.Parse()
	if *webhookURL == "" {
		*webhookURL = os.Getenv("GATEWAY_ADMIN_WEBHOOK_URL")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *path, *addr, *environment, *nodes, *nodesDNS, *account, *secureCookie, *webhookURL); err != nil {
		slog.Error("管理端退出", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path, addr, env, nodes, nodesDNS, account string, secureCookie bool, webhookURL string) error {
	targets, err := admin.NewNodeSource(nodes, nodesDNS)
	if err != nil {
		return err
	}
	store, err := admin.Open(path)
	if err != nil {
		return err
	}
	defer store.Close()
	if env == "" || os.Getenv("GATEWAY_STATUS_TOKEN") == "" {
		return fmt.Errorf("需要环境名称和 GATEWAY_STATUS_TOKEN")
	}
	if account == "" {
		account = filepath.Join(filepath.Dir(path), "gateway-admin-account.json")
	}
	if err := admin.ValidateWebhookURL(webhookURL); err != nil {
		return err
	}
	id, err := admin.OpenIdentity(account)
	if err != nil {
		return fmt.Errorf("读取管理员配置: %w", err)
	}
	console := admin.Console{Store: store, Nodes: targets, Environment: env, Token: os.Getenv("GATEWAY_STATUS_TOKEN"), Identity: id, SecureCookie: secureCookie, WebhookURL: webhookURL}
	handler, closeConsole := console.HandlerWithClose()
	srv := &http.Server{
		Addr: addr, Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second,
	}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	select {
	case err := <-done:
		closeConsole(context.Background())
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := srv.Shutdown(stop)
		closeCtx := stop
		if closeCtx.Err() != nil {
			var closeCancel context.CancelFunc
			closeCtx, closeCancel = context.WithTimeout(context.Background(), 2*time.Second)
			defer closeCancel()
		}
		closeConsole(closeCtx)
		return err
	}
}
