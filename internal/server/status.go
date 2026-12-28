package server

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"runtime"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goairix/gateway/internal/auth"
	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/proxy"
)

type RuntimeStatus struct {
	HeapBytes  uint64 `json:"heap_bytes"`
	Goroutines int    `json:"goroutines"`
}

type RouteStatus struct {
	TrafficEnabled  *bool                   `json:"traffic_enabled,omitempty"`
	ServiceControls []config.ServiceControl `json:"service_controls"`
	Traffic         *TrafficSnapshot        `json:"traffic,omitempty"`
	Discovery       *discovery.Inventory    `json:"discovery,omitempty"`
	CircuitBreakers []proxy.BreakerSnapshot `json:"circuit_breakers,omitempty"`
	Runtime         *RuntimeStatus          `json:"runtime,omitempty"`
	RoutePrefix     *string                 `json:"route_prefix,omitempty"`
	Digest          string                  `json:"digest"`
	Routes          []config.RouteSummary   `json:"routes"`
	AppliedAt       time.Time               `json:"applied_at"`
}

type servingState struct {
	traffic     *trafficHistory
	handler     http.Handler
	mirrorers   []*proxy.Mirrorer
	authClosers []auth.Closer
	status      RouteStatus

	refs      atomic.Int64 // 初始值为 1（由 s.handler 持有）；每个在途请求 +1，退出 -1，归零后关闭 authClosers
	closeOnce sync.Once
}

func (st *servingState) closeAuth() {
	if st == nil {
		return
	}
	st.closeOnce.Do(func() {
		for _, c := range st.authClosers {
			_ = c.Close()
		}
	})
}

func (st *servingState) release() {
	if st == nil {
		return
	}
	if st.refs.Add(-1) == 0 {
		st.closeAuth()
	}
}

func (s *Server) acquireState() (*servingState, bool) {
	// 无 authClosers 的热路径直接无锁原子读取，避免每请求 4 次全局原子写。
	if st := s.handler.Load(); st != nil && len(st.authClosers) == 0 {
		return st, false
	}
	s.stateMu.RLock()
	st := s.handler.Load()
	tracked := false
	if st != nil && len(st.authClosers) > 0 {
		st.refs.Add(1)
		tracked = true
	}
	s.stateMu.RUnlock()
	return st, tracked
}

func (s *Server) activate(cfg *config.Config) {
	var traffic *trafficHistory
	enabled := cfg.Metrics.AdminTrafficEnabled
	if enabled {
		if current := s.handler.Load(); current != nil {
			traffic = current.traffic
		}
		if traffic == nil {
			traffic = &trafficHistory{startedAt: time.Now().UTC()}
		}
	}
	handler, mirrorers, authClosers := s.buildHandler(cfg, traffic)
	prefix := cfg.Server.EffectiveRoutePrefix()
	controls := cfg.ServiceControls
	if controls == nil {
		controls = []config.ServiceControl{}
	}
	status := RouteStatus{
		TrafficEnabled:  &enabled,
		ServiceControls: controls,
		RoutePrefix:     &prefix,
		Digest:          config.RouteStateDigest(cfg.Routes, controls),
		Routes:          config.SummarizeRoutes(cfg.Routes),
		AppliedAt:       time.Now().UTC(),
	}
	next := &servingState{handler: handler, mirrorers: mirrorers, authClosers: authClosers, status: status, traffic: traffic}
	next.refs.Store(1)

	s.stateMu.Lock()
	prev := s.handler.Swap(next)
	s.stateMu.Unlock()
	if prev != nil {
		// 仅释放 s.handler 自身持有的引用；若有在途请求仍在使用旧状态，将在最后一条在途请求结束后自动关闭 authClosers。
		prev.release()
	}
}

// StatusHandler is mounted only on the opt-in management listener.
func (s *Server) StatusHandler(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /routes/status", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", 401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		state := s.handler.Load()
		status := state.status
		if state.traffic != nil {
			traffic := state.traffic.snapshot(time.Now())
			status.Traffic = &traffic
		}
		if source, ok := s.discovery.(interface{ Inventory() discovery.Inventory }); ok {
			inventory := source.Inventory()
			status.Discovery = &inventory
		}
		if breakers := s.dispatcher.CircuitBreakerSnapshots(); len(breakers) > 0 {
			status.CircuitBreakers = breakers
		}
		samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		metrics.Read(samples)
		status.Runtime = &RuntimeStatus{HeapBytes: samples[0].Value.Uint64(), Goroutines: runtime.NumGoroutine()}
		_ = json.NewEncoder(w).Encode(status)
	})
	return mux
}
