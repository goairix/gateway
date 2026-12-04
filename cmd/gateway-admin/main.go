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
)

func main() {
	path := flag.String("config", "gateway.yaml", "目标环境的网关引导配置")
	addr := flag.String("listen", "127.0.0.1:9090", "管理端监听地址")
	environment := flag.String("environment", "local", "环境名称")
	nodes := flag.String("nodes", "", "逗号分隔的 名称=http(s)://节点状态地址")
	operator := flag.String("operator", "operator", "运维账号")
	accounts := flag.String("accounts-file", "", "账号库文件，默认使用配置文件旁的 gateway-admin-accounts.json")
	secureCookie := flag.Bool("secure-cookie", false, "HTTPS 反向代理后启用 Secure 会话 Cookie")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *path, *addr, *environment, *nodes, *operator, *accounts, *secureCookie); err != nil {
		slog.Error("管理端退出", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path, addr, env, nodes, operator, accounts string, secureCookie bool) error {
	targets, err := admin.ParseNodes(nodes)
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
	if accounts == "" {
		accounts = filepath.Join(filepath.Dir(path), "gateway-admin-accounts.json")
	}
	id, err := admin.OpenIdentity(accounts, operator, os.Getenv("GATEWAY_ADMIN_PASSWORD"), "viewer", os.Getenv("GATEWAY_VIEWER_PASSWORD"))
	if err != nil {
		return fmt.Errorf("打开账号库: %w", err)
	}
	defer id.Close()
	console := admin.Console{Store: store, Nodes: targets, Environment: env, Token: os.Getenv("GATEWAY_STATUS_TOKEN"), Identity: id, SecureCookie: secureCookie}
	srv := &http.Server{
		Addr: addr, Handler: console.Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second,
	}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(stop)
	}
}
