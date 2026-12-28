package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/discovery"
)

func TestGlobalRoutePrefixForwardAndReload(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.RequestURI) }))
	defer backend.Close()
	host, port := parseHostPort(t, backend.URL)
	disc := &mockDiscovery{instances: map[string][]discovery.ServiceInstance{"users": {{Host: host, Port: port, Weight: 1}}}}
	cfg := &config.Config{Server: config.ServerConfig{RoutePrefix: "/v1///"}, Health: config.HealthConfig{Path: "/health"}, Metrics: config.MetricsConfig{Enabled: true}, Routes: []config.RouteConfig{{Name: "users", Prefix: "/users", Service: "users"}}}
	srv := New(cfg, disc)
	gateway := httptest.NewServer(srv.httpServer.Handler)
	defer gateway.Close()
	check := func(path string, code int, want string) {
		t.Helper()
		res, err := gateway.Client().Get(gateway.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != code || (want != "" && string(body) != want) {
			t.Errorf("%s: %d %q, want %d %q (%v)", path, res.StatusCode, body, code, want, err)
		}
	}
	check("/v1/users/info", 200, "/users/info")
	check("/v1/usersX", 404, "")
	check("/%76%31/users/a%2Fb?tag=one&tag=a%2Bb", 200, "/users/a%2Fb?tag=one&tag=a%2Bb")
	check("/health", 200, "")
	for _, path := range []string{"/users/info", "/v10/users/info", "/v1%2Fusers/info", "/v1/v1/users/info", "/v1/health"} {
		check(path, 404, "")
	}

	next := *cfg
	next.Server.RoutePrefix = "/v2"
	next.Routes = []config.RouteConfig{{Name: "users", Prefix: "/users", StripPrefix: true, Service: "users"}}
	srv.Reload(&next)
	check("/v1/users/info", 404, "")
	check("/v2/users/info", 200, "/info")
	check("/v2/us%65rs/a%2Fb?q=1", 200, "/a%2Fb?q=1")
	check("/v2/users", 200, "/")

	next.Routes[0].Middleware.Auth = &config.RouteAuthConfig{Scheme: "test", Mode: "required", Rules: []config.AuthRuleConfig{{Path: "/free", Mode: "none"}}}
	next.AuthSchemes = map[string]config.AuthSchemeConfig{"test": {Type: "jwt", JWT: &config.JWTConfig{Header: "Authorization", Secret: "test-secret", Algorithms: []string{"HS256"}}}}
	srv.Reload(&next)
	check("/v2/users/free", 200, "/free")
	check("/v2/users/private", 401, "")

	next.Routes = []config.RouteConfig{{Name: "root", Prefix: "/", Service: "users"}}
	srv.Reload(&next)
	check("/v2", 200, "/")
	check("/v2/", 200, "/")
	check("/v2/v2/users", 200, "/v2/users")
	check("/other", 404, "")
	next.Server.RoutePrefix = "/"
	srv.Reload(&next)
	check("/users/info", 200, "/users/info")
}

func TestGlobalRoutePrefixEnvWithoutYAMLField(t *testing.T) {
	t.Setenv("GATEWAY_SERVER_ROUTE_PREFIX", "/env")
	t.Setenv("CONFIG_CENTER_TYPE", "static")
	file := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(file, []byte("routes: []\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	defer result.Close()
	if got := result.Config.Server.RoutePrefix; got != "/env" {
		t.Fatalf("route_prefix = %q", got)
	}
}
