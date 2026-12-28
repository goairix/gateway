// Package server 将路由、中间件、代理、服务发现等组件组装为完整的 HTTP 请求处理管线。
package server

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/discovery"
	"github.com/goairix/gateway/internal/middleware"
	"github.com/goairix/gateway/internal/health"
	"github.com/goairix/gateway/internal/proxy"
	"github.com/goairix/gateway/internal/router"
	"github.com/goairix/gateway/internal/router/loadbalancer"
)

// Server 网关 HTTP 服务器
type Server struct {
	cfg        *config.Config
	httpServer *http.Server
	discovery  discovery.Discovery
	handler    atomic.Pointer[servingState]
	healthPath string
	dispatcher *proxy.Dispatcher
	leastConn  *loadbalancer.LeastConn
}

// New 创建网关服务器，组装完整的请求处理管线
func New(cfg *config.Config, disc discovery.Discovery) *Server {
	s := &Server{
		cfg:        cfg,
		discovery:  disc,
		healthPath: cfg.Health.Path,
		dispatcher: proxy.NewDispatcher(),
		leastConn:  loadbalancer.NewLeastConn(),
	}

	s.activate(cfg)

	readTimeout := cfg.Server.ReadTimeout
	if readTimeout == 0 {
		readTimeout = 15 * time.Second
	}
	writeTimeout := cfg.Server.WriteTimeout
	if writeTimeout == 0 {
		writeTimeout = 30 * time.Second
	}
	idleTimeout := cfg.Server.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = 120 * time.Second
	}

	s.httpServer = &http.Server{
		Addr: cfg.Server.Listen,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.handler.Load().handler.ServeHTTP(w, r)
		}),
		ReadTimeout:  readTimeout,
		WriteTimeout: writeTimeout,
		IdleTimeout:  idleTimeout,
	}
	return s
}

// Reload 热更新配置，重建请求处理管线并原子替换
func (s *Server) Reload(newCfg *config.Config) {
	_, _ = s.ReloadApplied(newCfg)
}

// ReloadApplied activates the request pipeline and identifies resources still using their startup settings.
func (s *Server) ReloadApplied(newCfg *config.Config) ([]string, error) {
	s.activate(newCfg)
	var pending []string
	for _, setting := range []struct {
		name    string
		changed bool
	}{
		{"server.listen", newCfg.Server.Listen != s.cfg.Server.Listen},
		{"server.read_timeout", newCfg.Server.ReadTimeout != s.cfg.Server.ReadTimeout},
		{"server.write_timeout", newCfg.Server.WriteTimeout != s.cfg.Server.WriteTimeout},
		{"server.idle_timeout", newCfg.Server.IdleTimeout != s.cfg.Server.IdleTimeout},
		{"server.shutdown_timeout", newCfg.Server.ShutdownTimeout != s.cfg.Server.ShutdownTimeout},
		{"discovery", !reflect.DeepEqual(newCfg.Discovery, s.cfg.Discovery)},
		{"config_center", !reflect.DeepEqual(newCfg.ConfigCenter, s.cfg.ConfigCenter)},
		{"health.path", newCfg.Health.Path != s.cfg.Health.Path},
		{"log", newCfg.Log != s.cfg.Log},
		{"telemetry", newCfg.Telemetry != s.cfg.Telemetry},
		{"metrics.enabled", newCfg.Metrics.Enabled != s.cfg.Metrics.Enabled},
		{"metrics.exporter", newCfg.Metrics.Exporter != s.cfg.Metrics.Exporter},
	} {
		if setting.changed {
			pending = append(pending, setting.name)
		}
	}
	if len(pending) > 0 {
		slog.Warn("配置变更需要重启才能生效", "fields", pending)
	}
	slog.Info("配置热更新完成", "routes", len(newCfg.Routes))
	return pending, nil
}

// buildHandler 根据配置构建完整的请求处理管线
func (s *Server) buildHandler(cfg *config.Config, traffic *trafficHistory) http.Handler {
	r := router.New(cfg.Routes)
	prefix := cfg.Server.EffectiveRoutePrefix()
	lookup := discovery.WithServiceControls(snapshotLookup(s.discovery), cfg.ServiceControls)
	handlers := make(map[*config.RouteConfig]http.Handler, len(cfg.Routes))
	for route := range r.Routes {
		handlers[route] = s.routeHandler(cfg, route, lookup)
	}
	type matchedRouteKey struct{}
	resolve := func(req *http.Request) *config.RouteConfig {
		route, _ := r.MatchScoped(req, prefix)
		return route
	}
	if s.cfg.Metrics.Enabled {
		resolve = func(req *http.Request) *config.RouteConfig {
			route, _ := req.Context().Value(matchedRouteKey{}).(*config.RouteConfig)
			return route
		}
	}
	coreHandler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		route := resolve(req)
		if route == nil {
			http.NotFound(w, req)
			return
		}
		req.Pattern = route.Prefix
		if prefix != "" {
			u := *req.URL
			router.StripPathPrefix(&u, prefix)
			req = req.WithContext(req.Context())
			req.URL = &u
		}
		handlers[route].ServeHTTP(w, req)
	})

	// 构建前置中间件链
	accessLog := middleware.NewAccessLog()
	if traffic != nil {
		accessLog = traffic.accessLog
	}
	preRoute := middleware.Chain(
		middleware.NewTracing(),
		accessLog,
		middleware.NewRecovery(),
		middleware.NewCORS(cfg.CORS),
		middleware.NewGlobalIPFilter(cfg.IPFilter),
	)

	// 健康检查端点绕过中间件
	checkers := buildHealthCheckers(cfg, s.discovery)
	mux := http.NewServeMux()
	mux.HandleFunc(s.healthPath, health.Handler(checkers...))
	var handler http.Handler = preRoute(coreHandler)
	if s.cfg.Metrics.Enabled {
		instrumented := middleware.NewMetrics(func(req *http.Request) (string, string) {
			route := resolve(req)
			if route == nil {
				return "unmatched", "http"
			}
			return route.Prefix, proxy.RequestProtocol(req, route.Type)
		})(handler)
		handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			route, _ := r.MatchScoped(req, prefix)
			instrumented.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), matchedRouteKey{}, route)))
		})
	}
	mux.Handle("/", handler)
	return mux
}

// Start 启动 HTTP 服务器
func (s *Server) Start() error {
	slog.Info("网关启动", "addr", s.cfg.Server.Listen)
	return s.httpServer.ListenAndServe()
}

// Serve accepts requests on a listener already bound during startup.
func (s *Server) Serve(listener net.Listener) error {
	slog.Info("网关启动", "addr", listener.Addr())
	return s.httpServer.Serve(listener)
}

// Shutdown 优雅关闭 HTTP 服务器
func (s *Server) Shutdown(ctx context.Context) error {
	slog.Info("网关正在关闭")
	return s.httpServer.Shutdown(ctx)
}

type lookupInstances func(string) (discovery.InstanceSnapshot, error)

func snapshotLookup(disc discovery.Discovery) lookupInstances {
	if source, ok := disc.(interface {
		GetSnapshot(string) (discovery.InstanceSnapshot, error)
	}); ok {
		return source.GetSnapshot
	}
	return func(name string) (discovery.InstanceSnapshot, error) {
		instances, err := disc.GetInstances(name)
		return discovery.ViewInstances(instances), err
	}
}

type snapshotBalancer interface {
	SelectSnapshot(discovery.InstanceSnapshot, *http.Request) (*discovery.ServiceInstance, error)
}

func (s *Server) routeBalancer(strategy string) snapshotBalancer {
	switch strategy {
	case "weighted":
		return loadbalancer.NewWeightedRoundRobin()
	case "random":
		return loadbalancer.NewRandom()
	case "ip_hash":
		return loadbalancer.NewIPHash()
	case "least_conn":
		return s.leastConn
	default:
		return loadbalancer.NewRoundRobin()
	}
}

type selectedInstanceKey struct{}

func (s *Server) routeHandler(cfg *config.Config, route *config.RouteConfig, lookup lookupInstances) http.Handler {
	balancer := s.routeBalancer(route.LoadBalancer)
	forward := func(w http.ResponseWriter, req *http.Request, instance *discovery.ServiceInstance) {
		s.dispatcher.Forward(w, req, route, instance)
	}
	if wrap := buildPostRouteMiddleware(cfg, route); wrap != nil {
		// 保留先选实例、再执行鉴权和重写的顺序；处理链只在配置变更时构建。
		next := wrap(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			s.dispatcher.Forward(w, req, route, req.Context().Value(selectedInstanceKey{}).(*discovery.ServiceInstance))
		}))
		forward = func(w http.ResponseWriter, req *http.Request, instance *discovery.ServiceInstance) {
			next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), selectedInstanceKey{}, instance)))
		}
	}
	maxSize := cfg.Server.MaxRequestBodySize
	if route.MaxRequestBodySize != nil {
		maxSize = *route.MaxRequestBodySize
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		serviceName := router.ResolveCanary(route.Canary, route.Service, req)
		instances, err := lookup(serviceName)
		if err != nil || instances.Len() == 0 {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		var instance *discovery.ServiceInstance
		if lc, ok := balancer.(*loadbalancer.LeastConn); ok {
			var release func()
			instance, release, err = lc.Acquire(serviceName, instances)
			if err == nil {
				defer release()
			}
		} else {
			instance, err = balancer.SelectSnapshot(instances, req)
		}
		if err != nil {
			http.Error(w, "no available instance", http.StatusServiceUnavailable)
			return
		}
		if route.Type != "websocket" && route.Type != "sse" && maxSize > 0 {
			req.Body = http.MaxBytesReader(w, req.Body, maxSize)
		}
		forward(w, req, instance)
	})
}

// buildPostRouteMiddleware 构建路由级后置中间件链
func buildPostRouteMiddleware(cfg *config.Config, route *config.RouteConfig) middleware.Middleware {
	var mws []middleware.Middleware

	// 路由级 IP 过滤
	if route.Middleware.IPFilter != nil {
		mws = append(mws, middleware.NewRouteIPFilter(*route.Middleware.IPFilter))
	}

	// 认证
	if route.Middleware.Auth != nil {
		scheme, ok := cfg.AuthSchemes[route.Middleware.Auth.Scheme]
		if ok {
			mws = append(mws, middleware.NewAuth(scheme, *route.Middleware.Auth, route.Prefix))
		}
	}

	// 限流
	if route.Middleware.RateLimit != nil && route.Middleware.RateLimit.Enabled {
		mws = append(mws, middleware.NewRateLimit(cfg.RateLimit, *route.Middleware.RateLimit, route.Name))
	}

	// 请求签名验证
	if route.Middleware.RequestSign != nil && route.Middleware.RequestSign.Enabled {
		mws = append(mws, middleware.NewRequestSign(cfg.RequestSign))
	}

	// 请求重写
	if route.Middleware.Rewrite != nil {
		mws = append(mws, middleware.NewRewrite(*route.Middleware.Rewrite))
	}

	if len(mws) == 0 {
		return nil
	}
	return middleware.Chain(mws...)
}

// buildHealthCheckers 根据配置构建健康检查器列表
func buildHealthCheckers(cfg *config.Config, disc discovery.Discovery) []health.Checker {
	var checkers []health.Checker
	for _, check := range cfg.Health.Checks {
		switch check.Name {
		case "discovery":
			pinger, _ := disc.(health.DiscoveryPinger)
			checkers = append(checkers, health.NewDiscoveryChecker(pinger))
		}
	}
	return checkers
}
