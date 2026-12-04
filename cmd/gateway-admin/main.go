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
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *path, *addr, *environment, *nodes, *operator); err != nil {
		slog.Error("管理端退出", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path, addr, env, nodes, operator string) error {
	targets, err := admin.ParseNodes(nodes)
	if err != nil {
		return err
	}
	store, err := admin.Open(path)
	if err != nil {
		return err
	}
	defer store.Close()
	console := admin.Console{
		Store: store, Nodes: targets, Environment: env,
		Operator: operator, Password: os.Getenv("GATEWAY_ADMIN_PASSWORD"),
		Viewer: "viewer", ViewerPassword: os.Getenv("GATEWAY_VIEWER_PASSWORD"),
		Token: os.Getenv("GATEWAY_STATUS_TOKEN"),
	}
	if operator == console.Viewer && console.ViewerPassword != "" {
		return fmt.Errorf("运维账号与只读账号不能相同")
	}
	if operator == "" || env == "" || console.Password == "" || console.Token == "" {
		return fmt.Errorf("需要环境名称、运维账号、GATEWAY_ADMIN_PASSWORD 和 GATEWAY_STATUS_TOKEN")
	}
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
