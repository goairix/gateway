package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	_ "github.com/goairix/gateway/internal/discovery/consul"
	_ "github.com/goairix/gateway/internal/discovery/etcd"
	_ "github.com/goairix/gateway/internal/discovery/k8s"
	_ "github.com/goairix/gateway/internal/discovery/nacos"
	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/logger"
	"github.com/goairix/gateway/internal/telemetry"
	"github.com/goairix/gateway/internal/server"
	"github.com/goairix/observability"
)

type application struct {
	cfg         *config.Config
	loadResult  *config.LoadResult
	server      *server.Server
	discovery   discovery.Discovery
	monitor     *observability.Runtime
	restoreLogs func()
}

func main() {
	path := flag.String("config", "gateway.yaml", "配置文件路径")
	statusAddr := flag.String("status-listen", "", "可选的内网节点状态监听地址")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, *path, *statusAddr)
	stop()
	if err != nil {
		slog.Error("网关退出", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path, statusAddr string) (err error) {
	result, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("加载配置: %w", err)
	}
	app := &application{cfg: result.Config, loadResult: result}
	defer func() { err = errors.Join(err, app.shutdown()) }()

	app.monitor, err = telemetry.New(ctx, app.cfg)
	if err != nil {
		return fmt.Errorf("初始化遥测: %w", err)
	}
	app.restoreLogs, err = logger.Configure(app.cfg.Log, app.monitor.LoggerProvider)
	if err != nil {
		return fmt.Errorf("初始化日志: %w", err)
	}
	slog.Info("配置加载完成", "source", result.Source, "path", result.SourcePath)

	app.discovery, err = initDiscovery(app.cfg.Discovery)
	if err != nil {
		return err
	}
	app.server = server.New(app.cfg, app.discovery)
	serveErr := make(chan error, 2)
	if statusAddr != "" {
		token := os.Getenv("GATEWAY_STATUS_TOKEN")
		if token == "" {
			return errors.New("启用节点状态监听需要 GATEWAY_STATUS_TOKEN")
		}
		listener, err := net.Listen("tcp", statusAddr)
		if err != nil {
			return err
		}
		status := &http.Server{
			Handler:           app.server.StatusHandler(token),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       5 * time.Second,
			WriteTimeout:      5 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = status.Shutdown(shutCtx)
		}()
		go func() { serveErr <- status.Serve(listener) }()
	}
	public, err := net.Listen("tcp", cmp.Or(app.cfg.Server.Listen, ":http"))
	if err != nil {
		return fmt.Errorf("启动网关监听: %w", err)
	}
	go func() { serveErr <- app.server.Serve(public) }()
	if err := result.WatchApplied(ctx, app.server.ReloadApplied); err != nil {
		return fmt.Errorf("启动配置监听: %w", err)
	}
	app.printStartupInfo()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		return nil
	}
}

func (app *application) shutdown() error {
	// Stop configuration callbacks before draining requests and their dependencies.
	err := app.loadResult.Close()
	if app.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), app.cfg.Server.ShutdownTimeout)
		err = errors.Join(err, app.server.Shutdown(ctx))
		cancel()
	}
	if app.discovery != nil {
		err = errors.Join(err, app.discovery.Stop())
	}
	if app.monitor != nil {
		// Export queued records even when draining requests used its whole timeout.
		ctx, cancel := context.WithTimeout(context.Background(), app.cfg.Server.ShutdownTimeout)
		err = errors.Join(err, app.monitor.Shutdown(ctx))
		cancel()
	}
	if app.restoreLogs != nil {
		app.restoreLogs()
	}
	return err
}

func initDiscovery(cfg config.DiscoveryConfig) (discovery.Discovery, error) {
	var raw any
	switch cfg.Type {
	case "static":
		raw = cfg.Static
	case "etcd":
		raw = cfg.Etcd
	case "consul":
		raw = cfg.Consul
	case "nacos":
		raw = cfg.Nacos
	case "k8s":
		raw = cfg.K8s
	default:
		return nil, fmt.Errorf("不支持的服务发现类型 %q", cfg.Type)
	}
	disc, err := discovery.Open(cfg.Type, raw)
	if err != nil {
		return nil, fmt.Errorf("初始化 %s 服务发现: %w", cfg.Type, err)
	}
	return disc, nil
}

// printStartupInfo 打印启动摘要
func (app *application) printStartupInfo() {
	slog.Info("路由已加载", "count", len(app.cfg.Routes))
	for _, route := range app.cfg.Routes {
		routeType := route.Type
		if routeType == "" {
			routeType = "http"
		}
		attrs := []any{
			"name", route.Name,
			"prefix", route.Prefix,
			"service", route.Service,
			"type", routeType,
			"lb", route.LoadBalancer,
			"timeout", route.Timeout,
		}
		if route.Middleware.Auth != nil {
			attrs = append(attrs, "auth", route.Middleware.Auth.Scheme)
			if route.Middleware.Auth.Optional {
				attrs = append(attrs, "auth_optional", true)
			}
		}
		if route.Middleware.RateLimit != nil && route.Middleware.RateLimit.Enabled {
			attrs = append(attrs, "rate_limit", route.Middleware.RateLimit.QPS)
		}
		if route.Middleware.Rewrite != nil {
			attrs = append(attrs, "rewrite", true)
		}
		slog.Info("  路由", attrs...)
	}
}
