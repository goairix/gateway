// Package server 将路由、中间件、代理、服务发现等组件组装为完整的 HTTP 请求处理管线。
package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goairix/gateway/internal/auth"
	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/health"
	"github.com/goairix/gateway/internal/middleware"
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
	stateMu    sync.RWMutex // 保护 servingState 引用计数获取与热更新切换不竞态
	reloadMu   sync.Mutex
	healthPath string
	dispatcher   *proxy.Dispatcher
	leastConn    *loadbalancer.LeastConn
	streamCtx    context.Context
	streamCancel context.CancelFunc
	shutting     atomic.Bool
}

// New 创建网关服务器，组装完整的请求处理管线
func New(cfg *config.Config, disc discovery.Discovery) *Server {
	streamCtx, streamCancel := context.WithCancel(context.Background())
	dispatcher := proxy.NewDispatcher()
	dispatcher.SetStreamContext(streamCtx)
	s := &Server{
		cfg:          cfg,
		discovery:    disc,
		healthPath:   cfg.Health.Path,
		dispatcher:   dispatcher,
		leastConn:    loadbalancer.NewLeastConn(),
		streamCtx:    streamCtx,
		streamCancel: streamCancel,
	}
	if s.healthPath == "" {
		s.healthPath = "/health"
	}

	s.activate(cfg)

	readHeaderTimeout := cfg.Server.ReadHeaderTimeout
	if readHeaderTimeout == 0 {
		readHeaderTimeout = 5 * time.Second
	}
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
			state, tracked := s.acquireState()
			if state == nil {
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
				return
			}
			if tracked {
				defer state.release()
			}
			state.handler.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
	return s
}

// Reload 热更新配置，重建请求处理管线并原子替换
func (s *Server) Reload(newCfg *config.Config) {
	_, _ = s.ReloadApplied(newCfg)
}

// ReloadApplied activates the request pipeline and identifies resources still using their startup settings.
func (s *Server) ReloadApplied(newCfg *config.Config) ([]string, error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	s.activate(newCfg)
	var pending []string
	for _, setting := range []struct {
		name    string
		changed bool
	}{
		{"server.listen", newCfg.Server.Listen != s.cfg.Server.Listen},
		{"server.read_header_timeout", newCfg.Server.ReadHeaderTimeout != s.cfg.Server.ReadHeaderTimeout},
		{"server.read_timeout", newCfg.Server.ReadTimeout != s.cfg.Server.ReadTimeout},
		{"server.write_timeout", newCfg.Server.WriteTimeout != s.cfg.Server.WriteTimeout},
		{"server.idle_timeout", newCfg.Server.IdleTimeout != s.cfg.Server.IdleTimeout},
		{"server.shutdown_timeout", newCfg.Server.ShutdownTimeout != s.cfg.Server.ShutdownTimeout},
		{"server.tls", !reflect.DeepEqual(newCfg.Server.TLS, s.cfg.Server.TLS)},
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
func (s *Server) buildHandler(cfg *config.Config, traffic *trafficHistory) (http.Handler, []*proxy.Mirrorer, []auth.Closer) {
	s.dispatcher.SetAllowedOrigins(cfg.CORS.AllowedOrigins)
	s.dispatcher.ResetTLSTransports()
	ipExtractor := middleware.NewClientIPExtractor(cfg.Server.TrustedProxies)

	// 仅预构建被路由实际引用的认证方案（避免为未使用方案建连或泄露协程；多路由共享同一认证器与连接池）。
	referencedSchemes := make(map[string]struct{}, len(cfg.Routes))
	for _, route := range cfg.Routes {
		if route.Middleware.Auth != nil && route.Middleware.Auth.Scheme != "" && route.Middleware.Auth.RequiresScheme() {
			referencedSchemes[route.Middleware.Auth.Scheme] = struct{}{}
		}
	}
	authenticators := make(map[string]auth.Authenticator, len(referencedSchemes))
	authErrors := make(map[string]error)
	var authClosers []auth.Closer
	for name := range referencedSchemes {
		scheme, ok := cfg.AuthSchemes[name]
		if !ok {
			continue
		}
		a, err := auth.Build(scheme)
		if err != nil {
			slog.Error("构建认证器失败", "scheme", name, "type", scheme.Type, "error", err)
			authErrors[name] = err
			continue
		}
		authenticators[name] = a
		if c, ok := a.(auth.Closer); ok {
			authClosers = append(authClosers, c)
		}
	}

	r := router.New(cfg.Routes)
	prefix := cfg.Server.EffectiveRoutePrefix()
	lookup := discovery.WithServiceControls(snapshotLookup(s.discovery), cfg.ServiceControls)
	handlers := make(map[*config.RouteConfig]http.Handler, len(cfg.Routes))
	var mirrorers []*proxy.Mirrorer
	for route := range r.Routes {
		h, m := s.routeHandler(cfg, route, lookup, ipExtractor, authenticators, authErrors)
		handlers[route] = h
		if m != nil {
			mirrorers = append(mirrorers, m)
		}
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

	// 构建前置中间件链（最先清理不可信 Connection 逐跳头，避免客户端剥离刚注入的链路追踪头）
	accessLog := middleware.NewAccessLog()
	if traffic != nil {
		accessLog = traffic.accessLog
	}
	preRoute := middleware.Chain(
		middleware.SanitizeHopByHop(),
		middleware.NewTracing(cfg.Telemetry.TrustLegacyHeaders),
		accessLog,
		middleware.NewRecovery(),
		middleware.NewCORS(cfg.CORS),
		middleware.NewGlobalIPFilter(cfg.IPFilter, ipExtractor),
	)

	// 健康检查与 K8s 探针端点绕过业务中间件：
	// - /livez: 进程存活探针（不依赖外部存储）
	// - /readyz: 流量就绪探针（基于本地路由就绪状态，不因 etcd 短暂抖动摘掉所有 Pod）
	// - health.path (默认 /health): 脱敏后的综合健康状态（不对外暴露内部错误明细）
	checkers := buildHealthCheckers(cfg, s.discovery)
	mux := http.NewServeMux()
	mux.HandleFunc("/livez", health.LiveHandler())
	mux.HandleFunc("/readyz", health.ReadyHandler(func() bool {
		return !s.shutting.Load() && s.handler.Load() != nil
	}))
	mux.HandleFunc(s.healthPath, health.PublicHandler(checkers...))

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
	return mux, mirrorers, authClosers
}

// Start 启动 HTTP(S) 服务器
func (s *Server) Start() error {
	if s.cfg.Server.TLS != nil && s.cfg.Server.TLS.Enabled {
		slog.Info("网关启动 (HTTPS)", "addr", s.cfg.Server.Listen)
		return s.httpServer.ListenAndServeTLS(s.cfg.Server.TLS.CertFile, s.cfg.Server.TLS.KeyFile)
	}
	slog.Info("网关启动", "addr", s.cfg.Server.Listen)
	return s.httpServer.ListenAndServe()
}

// Serve accepts requests on a listener already bound during startup.
func (s *Server) Serve(listener net.Listener) error {
	if s.cfg.Server.TLS != nil && s.cfg.Server.TLS.Enabled {
		slog.Info("网关启动 (HTTPS)", "addr", listener.Addr())
		return s.httpServer.ServeTLS(listener, s.cfg.Server.TLS.CertFile, s.cfg.Server.TLS.KeyFile)
	}
	slog.Info("网关启动", "addr", listener.Addr())
	return s.httpServer.Serve(listener)
}

// Shutdown 优雅关闭 HTTP 服务器，同时通知活跃的 SSE 流、WebSocket 隧道与在途镜像请求有序退出。
// 普通在途 HTTP 请求由 httpServer.Shutdown 正常排空（不会被提前取消上下文），长连接 SSE/WS 并发收尾。
func (s *Server) Shutdown(ctx context.Context) error {
	slog.Info("网关正在关闭")
	s.shutting.Store(true)
	// 先取消独立的长连接上下文（仅通知 SSE 流与异步镜像退出，不中断普通在途 HTTP 请求），并并发执行 HTTP 排空与 WS 收尾。
	s.streamCancel()

	var wsErr error
	wsDone := make(chan struct{})
	go func() {
		defer close(wsDone)
		wsErr = s.dispatcher.Shutdown(ctx)
	}()

	httpErr := s.httpServer.Shutdown(ctx)
	<-wsDone
	if state := s.handler.Load(); state != nil {
		for _, m := range state.mirrorers {
			m.WaitContext(ctx)
		}
		state.closeAuth()
	}
	return errors.Join(httpErr, wsErr)
}

type lookupInstances func(string) (discovery.InstanceSnapshot, error)

func snapshotLookup(disc discovery.Discovery) lookupInstances {
	if source, ok := disc.(discovery.Snapshotter); ok {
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

func (s *Server) newRouteBalancers(route *config.RouteConfig, ipExtractor *middleware.ClientIPExtractor) func(serviceName string) snapshotBalancer {
	strategy := route.LoadBalancer
	// 启用慢启动时若未指定权重策略，自动升级为平滑加权轮询，使预热权重爬坡生效。
	if route.SlowStart > 0 && (strategy == "" || strategy == "round_robin") {
		strategy = "weighted"
	}
	switch strategy {
	case "weighted":
		// 按目标服务独立维护平滑加权轮询状态，防止灰度分流在主/灰度服务间切换时破坏权重计数。
		byService := map[string]snapshotBalancer{
			route.Service: loadbalancer.NewWeightedRoundRobin(),
		}
		for _, c := range route.Canary {
			if c.Service != "" {
				if _, exists := byService[c.Service]; !exists {
					byService[c.Service] = loadbalancer.NewWeightedRoundRobin()
				}
			}
		}
		var mu sync.RWMutex
		return func(serviceName string) snapshotBalancer {
			mu.RLock()
			b := byService[serviceName]
			mu.RUnlock()
			if b != nil {
				return b
			}
			mu.Lock()
			defer mu.Unlock()
			if b = byService[serviceName]; b != nil {
				return b
			}
			b = loadbalancer.NewWeightedRoundRobin()
			byService[serviceName] = b
			return b
		}
	case "random":
		b := loadbalancer.NewRandom()
		return func(string) snapshotBalancer { return b }
	case "ip_hash":
		b := loadbalancer.NewIPHash(ipExtractor.Extract)
		return func(string) snapshotBalancer { return b }
	case "least_conn":
		return func(string) snapshotBalancer { return s.leastConn }
	default:
		b := loadbalancer.NewRoundRobin()
		return func(string) snapshotBalancer { return b }
	}
}

func (s *Server) routeHandler(cfg *config.Config, route *config.RouteConfig, lookup lookupInstances, ipExtractor *middleware.ClientIPExtractor, authenticators map[string]auth.Authenticator, authErrors map[string]error) (http.Handler, *proxy.Mirrorer) {
	getBalancer := s.newRouteBalancers(route, ipExtractor)
	usesWeighted := route.LoadBalancer == "weighted" || (route.SlowStart > 0 && (route.LoadBalancer == "" || route.LoadBalancer == "round_robin"))
	maxSize := cfg.Server.MaxRequestBodySize
	if route.MaxRequestBodySize != nil {
		maxSize = *route.MaxRequestBodySize
	}

	var mirrorer *proxy.Mirrorer
	var mirrorBalancer snapshotBalancer
	if route.Mirror != nil && route.Mirror.Ratio > 0 && route.Mirror.Service != "" {
		tr, trErr := s.dispatcher.TransportFor(route.UpstreamTLS)
		if trErr != nil {
			slog.Warn("构建流量镜像 TLS 传输层失败，使用默认传输层", "route", route.Name, "error", trErr)
		}
		mirrorer = proxy.NewMirrorerWithContext(s.streamCtx, *route.Mirror, tr)
		mirrorBalancer = loadbalancer.NewRoundRobin()
	}

	upstreamHandler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		serviceName := router.ResolveCanary(route.Canary, route.Service, req)
		instances, err := lookup(serviceName)
		if err != nil || instances.Len() == 0 {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		if route.SlowStart > 0 && usesWeighted {
			instances = loadbalancer.ApplySlowStart(instances, route.SlowStart, time.Now())
		}
		balancer := getBalancer(serviceName)
		var instance *discovery.ServiceInstance
		var release func()
		if lc, ok := balancer.(*loadbalancer.LeastConn); ok {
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

		// 异步旁路流量镜像（不阻塞主链路，不影响主响应）
		if mirrorer != nil {
			if mirrorSnaps, mErr := lookup(route.Mirror.Service); mErr == nil && mirrorSnaps.Len() > 0 {
				if mirrorInst, selErr := mirrorBalancer.SelectSnapshot(mirrorSnaps, req); selErr == nil && mirrorInst != nil {
					mirrorer.MaybeMirror(req, route, mirrorInst)
				}
			}
		}

		var selectNext proxy.InstanceSelector
		if instances.Len() > 1 && (route.Retry.Count > 0 || (route.CircuitBreaker != nil && route.CircuitBreaker.Enabled)) {
			selectNext = func(exclude map[string]struct{}) (*discovery.ServiceInstance, func(), error) {
				if wrr, ok := balancer.(*loadbalancer.WeightedRoundRobin); ok {
					inst, selErr := wrr.SelectSnapshotExcluding(instances, exclude)
					return inst, nil, selErr
				}
				// 从当前快照筛选尚未尝试过的实例进行故障转移。
				var candidates []discovery.ServiceInstance
				for i := 0; i < instances.Len(); i++ {
					if _, skip := exclude[instances.ID(i)]; !skip {
						candidates = append(candidates, instances.Instance(i))
					}
				}
				if len(candidates) == 0 {
					return nil, nil, errors.New("no alternative instance")
				}
				altSnap := discovery.ViewInstances(candidates)
				if lc, ok := balancer.(*loadbalancer.LeastConn); ok {
					return lc.Acquire(serviceName, altSnap)
				}
				inst, selErr := balancer.SelectSnapshot(altSnap, req)
				return inst, nil, selErr
			}
		}

		if route.CircuitBreaker != nil && route.CircuitBreaker.Enabled && serviceName != route.Service {
			req = req.WithContext(proxy.WithResolvedService(req.Context(), serviceName))
		}
		s.dispatcher.ForwardWithSelector(w, req, route, instance, selectNext)
	})

	// 先执行路由级安全与流量中间件（IPFilter / Bulkhead / RateLimit / Auth / RequestSign / Compression / Cache / Rewrite），
	// 再执行上游实例选择与 LeastConn 占槽，避免未认证或被限流请求探测后端或耗尽连接槽。
	var handler http.Handler = upstreamHandler
	if wrap := buildPostRouteMiddleware(cfg, route, ipExtractor, authenticators, authErrors); wrap != nil {
		handler = wrap(handler)
	}
	if maxSize > 0 {
		next := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			// 仅放行真正的 WebSocket 升级请求；普通 HTTP（包括发往 websocket 路由的 POST/PUT）和 SSE 均受请求体上限保护。
			if proxy.RequestProtocol(req, route.Type) != "ws" {
				req.Body = http.MaxBytesReader(w, req.Body, maxSize)
			}
			next.ServeHTTP(w, req)
		})
	}
	return handler, mirrorer
}

// buildPostRouteMiddleware 构建路由级中间件链
func buildPostRouteMiddleware(cfg *config.Config, route *config.RouteConfig, ipExtractor *middleware.ClientIPExtractor, authenticators map[string]auth.Authenticator, authErrors map[string]error) middleware.Middleware {
	var mws []middleware.Middleware

	// 路由级 IP 过滤
	if route.Middleware.IPFilter != nil {
		mws = append(mws, middleware.NewRouteIPFilter(*route.Middleware.IPFilter, ipExtractor))
	}

	// 路由级并发隔离（Bulkhead）
	if route.Middleware.Concurrency != nil && route.Middleware.Concurrency.Enabled {
		mws = append(mws, middleware.NewConcurrencyLimit(*route.Middleware.Concurrency))
	}

	// 按 IP / Header 维度的限流放在认证之前，防止暴力破解认证接口；
	// 按 Claim 维度的限流放在认证之后，以读取网关注入的身份 Claim。
	rateLimitAfterAuth := false
	if route.Middleware.RateLimit != nil && route.Middleware.RateLimit.Enabled {
		if strings.EqualFold(strings.TrimSpace(route.Middleware.RateLimit.KeyBy), "claim") {
			rateLimitAfterAuth = true
		} else {
			mws = append(mws, middleware.NewRateLimit(cfg.RateLimit, *route.Middleware.RateLimit, route.Name, ipExtractor))
		}
	}

	// 认证（若路由要求认证但方案缺失或初始化失败，fail-closed 返回脱敏 500 而非泄露内部错误详情）
	var routeAuthenticator auth.Authenticator
	if route.Middleware.Auth != nil {
		if a, ok := authenticators[route.Middleware.Auth.Scheme]; ok {
			routeAuthenticator = a
			mws = append(mws, middleware.NewAuthWithAuthenticator(a, *route.Middleware.Auth, route.Prefix))
		} else if route.Middleware.Auth.RequiresScheme() {
			msg := "认证方案配置缺失"
			if authErrors[route.Middleware.Auth.Scheme] != nil {
				msg = "认证服务配置错误"
			}
			mws = append(mws, func(http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, msg, http.StatusInternalServerError)
				})
			})
		}
	}

	if rateLimitAfterAuth {
		mws = append(mws, middleware.NewRateLimit(cfg.RateLimit, *route.Middleware.RateLimit, route.Name, ipExtractor))
	}

	// 请求签名验证
	if route.Middleware.RequestSign != nil && route.Middleware.RequestSign.Enabled {
		mws = append(mws, middleware.NewRequestSign(cfg.RequestSign))
	}

	// 响应 Gzip 压缩（位于缓存外层，使压缩与非压缩客户端共享未压缩缓存副本）
	if route.Middleware.Compression != nil && route.Middleware.Compression.Enabled {
		mws = append(mws, middleware.NewCompression(*route.Middleware.Compression))
	}

	// 热点 GET 响应缓存（仅限普通 HTTP 路由，自动绕过认证凭据头、请求签名头及条件灰度请求头，防跨用户泄露）
	if route.Middleware.Cache != nil && route.Middleware.Cache.Enabled && route.Type != "websocket" && route.Type != "sse" {
		mws = append(mws, middleware.NewResponseCache(*route.Middleware.Cache, collectCacheBypassHeaders(cfg, route, routeAuthenticator)...))
	}

	// 请求与响应重写
	if route.Middleware.Rewrite != nil {
		mws = append(mws, middleware.NewRewrite(*route.Middleware.Rewrite))
	}

	if len(mws) == 0 {
		return nil
	}
	return middleware.Chain(mws...)
}

func collectCacheBypassHeaders(cfg *config.Config, route *config.RouteConfig, routeAuth auth.Authenticator) []string {
	var headers []string
	if routeAuth != nil {
		headers = append(headers, routeAuth.ManagedHeaders()...)
		if bp, ok := routeAuth.(auth.CacheBypassProvider); ok {
			headers = append(headers, bp.BypassCacheHeaders()...)
		}
	}
	if route.Middleware.RequestSign != nil && route.Middleware.RequestSign.Enabled {
		signHdr := cfg.RequestSign.SignHeader
		if signHdr == "" {
			signHdr = "X-Signature"
		}
		headers = append(headers, signHdr)
	}
	for _, c := range route.Canary {
		if c.Match != nil {
			for k := range c.Match.Headers {
				headers = append(headers, k)
			}
		}
	}
	return headers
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
