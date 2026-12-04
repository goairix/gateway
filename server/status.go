package server

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"time"

	"github.com/goairix/gateway/config"
)

type RouteStatus struct {
	Digest    string                `json:"digest"`
	Routes    []config.RouteSummary `json:"routes"`
	AppliedAt time.Time             `json:"applied_at"`
}

type servingState struct {
	handler http.Handler
	status  RouteStatus
}

func (s *Server) activate(cfg *config.Config) {
	handler := s.buildHandler(cfg)
	status := RouteStatus{
		Digest:    config.RouteDigest(cfg.Routes),
		Routes:    config.SummarizeRoutes(cfg.Routes),
		AppliedAt: time.Now().UTC(),
	}
	s.handler.Store(&servingState{handler: handler, status: status})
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
		_ = json.NewEncoder(w).Encode(s.handler.Load().status)
	})
	return mux
}
