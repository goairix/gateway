package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	"github.com/goairix/gateway/internal/config"
)

func instanceFromServer(t *testing.T, srv *httptest.Server) *discovery.ServiceInstance {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	return &discovery.ServiceInstance{
		ID:   "mirror-1",
		Name: "order-shadow",
		Host: u.Hostname(),
		Port: port,
	}
}

func TestMirrorerAsyncDeliveryAndBodyPreservation(t *testing.T) {
	var gotBody atomic.Value
	var gotHeader atomic.Value
	var gotPath atomic.Value

	shadow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody.Store(string(b))
		gotHeader.Store(r.Header.Get("X-Gateway-Mirror"))
		gotPath.Store(r.URL.Path)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("shadow-response"))
	}))
	defer shadow.Close()

	cfg := config.MirrorConfig{Service: "order-shadow", Ratio: 1.0, Timeout: 2 * time.Second, MaxConcurrent: 4}
	route := &config.RouteConfig{
		Name:        "orders",
		Prefix:      "/api/orders",
		StripPrefix: true,
		Mirror:      &cfg,
	}
	m := NewMirrorer(cfg)

	req := httptest.NewRequest(http.MethodPost, "/api/orders/create", strings.NewReader(`{"sku":"a1"}`))
	m.MaybeMirror(req, route, instanceFromServer(t, shadow))

	// Primary request body must remain completely intact for the main upstream
	primaryBody, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(primaryBody) != `{"sku":"a1"}` {
		t.Fatalf("primary body corrupted: %q", string(primaryBody))
	}

	m.Wait()
	if gotBody.Load() != `{"sku":"a1"}` {
		t.Fatalf("mirror body=%v, want json payload", gotBody.Load())
	}
	if gotHeader.Load() != "true" {
		t.Fatalf("X-Gateway-Mirror=%v, want true", gotHeader.Load())
	}
	if gotPath.Load() != "/create" {
		t.Fatalf("mirror path=%v, want /create", gotPath.Load())
	}
}

func TestMirrorerDropsWhenConcurrencySaturated(t *testing.T) {
	unblock := make(chan struct{})
	var hits atomic.Int32
	shadow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-unblock
		w.WriteHeader(http.StatusOK)
	}))
	defer shadow.Close()

	cfg := config.MirrorConfig{Service: "order-shadow", Ratio: 1.0, Timeout: 2 * time.Second, MaxConcurrent: 1}
	route := &config.RouteConfig{Name: "orders", Prefix: "/api/orders", Mirror: &cfg}
	m := NewMirrorer(cfg)
	inst := instanceFromServer(t, shadow)

	// Fire 5 requests concurrently; only 1 should be accepted while shadow blocks
	for i := 0; i < 5; i++ {
		m.MaybeMirror(httptest.NewRequest(http.MethodGet, "/api/orders/1", nil), route, inst)
	}
	close(unblock)
	m.Wait()
	if hits.Load() != 1 {
		t.Fatalf("expected bounded concurrency to accept 1 mirror request, got %d", hits.Load())
	}
}
