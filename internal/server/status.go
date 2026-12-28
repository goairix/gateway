package server

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"runtime"
	"runtime/metrics"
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
	prev := s.handler.Swap(&servingState{handler: handler, mirrorers: mirrorers, authClosers: authClosers, status: status, traffic: traffic})
	if prev != nil {
		for _, c := range prev.authClosers {
			_ = c.Close()
		}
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
