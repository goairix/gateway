package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
)

func TestTrafficBucketsExpireAndRemainZeroWhenIdle(t *testing.T) {
	start := time.Date(2026, 1, 2, 12, 0, 7, 0, time.UTC)
	h := trafficHistory{startedAt: start}
	track := func(end time.Time, code int, d time.Duration) {
		h.shards[0].RequestStarted()
		h.shards[0].RequestFinished(code, end, d)
	}
	track(start, 200, 250*time.Microsecond)
	track(start, 404, time.Millisecond)
	now := start.Add(30 * time.Second)
	track(now, 503, 3*time.Millisecond)
	s := h.snapshot(now)
	if s.StartedAt != start || s.Total != 3 || s.Errors != 1 || s.Active != 0 || len(s.Buckets) != 3 {
		t.Fatal(s)
	}
	if b := s.Buckets[0]; b.Start != start.Truncate(trafficInterval) || b.Requests != 2 || b.Errors != 0 || b.DurationMS != 1.25 {
		t.Fatal(b)
	}
	if b := s.Buckets[1]; b.Requests != 0 || b.Start != s.Buckets[0].Start.Add(trafficInterval) {
		t.Fatal(b)
	}
	if b := s.Buckets[2]; b.Errors != 1 || b.DurationMS != 3 {
		t.Fatal(b)
	}
	later := start.Add(15*time.Minute + trafficInterval)
	track(later, 502, time.Millisecond)
	track(start, 200, time.Second) // A delayed request from the previous rotation.
	s = h.snapshot(later)
	if s.Total != 5 || s.Errors != 2 || len(s.Buckets) != trafficSlots || s.Buckets[0].Start != start.Truncate(trafficInterval).Add(trafficInterval) {
		t.Fatal(s)
	}
	if b := s.Buckets[trafficSlots-1]; b.Requests != 1 || b.DurationMS != 1 || b.Errors != 1 {
		t.Fatal(b)
	}
	s = h.snapshot(later.Add(time.Hour))
	if len(s.Buckets) != trafficSlots || s.Total != 5 || s.Errors != 2 {
		t.Fatal(s)
	}
	for _, b := range s.Buckets {
		if b.Requests != 0 || b.Errors != 0 || b.DurationMS != 0 {
			t.Fatal(b)
		}
	}
}

func TestTrafficCapturedFinalStatusAndAbortedStream(t *testing.T) {
	h := trafficHistory{startedAt: time.Now().UTC()}
	wrap := h.accessLog
	for _, serve := range []http.HandlerFunc{
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(103); w.WriteHeader(503) },
		func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush(); w.WriteHeader(500) },
		func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")); w.WriteHeader(500) },
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502); panic(http.ErrAbortHandler) },
	} {
		func() {
			defer func() {
				if p := recover(); p != nil && p != http.ErrAbortHandler {
					panic(p)
				}
			}()
			wrap(serve).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/test", nil))
		}()
	}
	if s := h.snapshot(time.Now()); s.Total != 4 || s.Errors != 2 || s.Active != 0 {
		t.Fatal(s)
	}
}

func TestTrafficConcurrent(t *testing.T) {
	now := time.Now().UTC()
	h := trafficHistory{startedAt: now}
	var wg sync.WaitGroup
	for i := range h.shards {
		wg.Go(func() {
			for range 200 {
				h.shards[i].RequestStarted()
				h.shards[i].RequestFinished(500, now, 250*time.Microsecond)
			}
		})
	}
	wg.Go(func() {
		for range 60 {
			s := h.snapshot(now)
			if s.Active < 0 || s.Total != s.Errors {
				t.Errorf("inconsistent counters %+v", s)
				return
			}
		}
	})
	wg.Wait()
	s := h.snapshot(now)
	if s.Buckets[0].Requests != 3200 || s.Total != 3200 || s.Errors != 3200 || s.Active != 0 || s.Buckets[0].DurationMS != 800 {
		t.Fatal(s)
	}
}

func TestTrafficSpansReloadAndExcludesHealth(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		http.Error(w, "unavailable", 503)
	}))
	defer backend.Close()
	defer unblock()
	host, port := parseHostPort(t, backend.URL)
	disc := &mockDiscovery{instances: map[string][]discovery.ServiceInstance{"users": {{Host: host, Port: port, Weight: 1}}}}
	cfg := config.Config{Metrics: config.MetricsConfig{AdminTrafficEnabled: true}, Health: config.HealthConfig{Path: "/health"}, Routes: []config.RouteConfig{{Name: "users", Prefix: "/users", Service: "users"}}}
	srv := New(&cfg, disc)
	serve := func(path string) int {
		w := httptest.NewRecorder()
		srv.httpServer.Handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w.Code
	}
	if serve("/health") != 200 || srv.Traffic().Total != 0 {
		t.Fatal("health counted as traffic")
	}
	result := make(chan int, 1)
	go func() { result <- serve("/users") }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream not reached")
	}
	if s := srv.Traffic(); s.Active != 1 || s.Total != 0 {
		t.Fatal(s)
	}
	cfg2 := cfg
	cfg2.Routes = nil
	srv.Reload(&cfg2)
	if serve("/users") != 404 {
		t.Fatal("old route remained")
	}
	if s := srv.Traffic(); s.Active != 1 || s.Total != 1 || s.Errors != 0 {
		t.Fatal(s)
	}
	unblock()
	if code := <-result; code != 503 {
		t.Fatal(code)
	}
	if s := srv.Traffic(); s.Active != 0 || s.Total != 2 || s.Errors != 1 {
		t.Fatal(s)
	}
}

func TestTrafficToggleStartsIndependentCollection(t *testing.T) {
	cfg := config.Config{Health: config.HealthConfig{Path: "/health"}}
	srv := New(&cfg, &mockDiscovery{})
	status := srv.StatusHandler("token")
	check := func(enabled bool, total int64) {
		t.Helper()
		req := httptest.NewRequest("GET", "/routes/status", nil)
		req.Header.Set("Authorization", "Bearer token")
		w := httptest.NewRecorder()
		status.ServeHTTP(w, req)
		var got RouteStatus
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.TrafficEnabled == nil || *got.TrafficEnabled != enabled || (got.Traffic != nil) != enabled || got.Runtime == nil {
			t.Fatalf("unexpected status %s", w.Body.String())
		}
		if enabled && (got.Traffic.Total != total || got.Traffic.Active != 0) {
			t.Fatal(got.Traffic)
		}
	}
	forward := func(state *servingState) {
		t.Helper()
		w := httptest.NewRecorder()
		state.handler.ServeHTTP(w, httptest.NewRequest("GET", "/unknown", nil))
		if w.Code != http.StatusNotFound {
			t.Fatal(w.Code)
		}
	}
	forward(srv.handler.Load())
	check(false, 0)
	cfg.Metrics.AdminTrafficEnabled = true
	srv.Reload(&cfg)
	first := srv.handler.Load()
	forward(first)
	check(true, 1)
	cfg.Metrics.AdminTrafficEnabled = false
	srv.Reload(&cfg)
	forward(srv.handler.Load())
	check(false, 0)
	cfg.Metrics.AdminTrafficEnabled = true
	srv.Reload(&cfg)
	// An older handler may still be serving a connection when collection restarts.
	forward(first)
	check(true, 0)
	forward(srv.handler.Load())
	check(true, 1)
}
