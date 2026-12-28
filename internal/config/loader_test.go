package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeLocalConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadGatewayEnvironment(t *testing.T) {
	t.Setenv("CONFIG_CENTER_TYPE", "static")
	t.Setenv("GATEWAY_CONFIG_CENTER_TYPE", "etcd")
	t.Setenv("GATEWAY_SERVER_LISTEN", ":8082")
	t.Setenv("GATEWAY_TELEMETRY_EXPORTER_PROTOCOL", "http")
	t.Setenv("GATEWAY_METRICS_ENABLED", "true")
	t.Setenv("GATEWAY_METRICS_ADMIN_TRAFFIC_ENABLED", "true")
	path := writeLocalConfig(t, "routes: [{name: local}]")
	r, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cfg := r.Config
	if cfg.ConfigCenter == nil || cfg.ConfigCenter.Type != "static" || r.Source != "local" || r.SourcePath != path {
		t.Fatal("expected static config from the local file")
	}
	if cfg.Server.Listen != ":8082" || cfg.Telemetry.Exporter.Protocol != "http" || !cfg.Metrics.Enabled || !cfg.Metrics.AdminTrafficEnabled {
		t.Fatal("gateway environment overrides were not applied")
	}
	if len(cfg.Routes) != 1 || cfg.Routes[0].Timeout != 30*time.Second || cfg.Routes[0].LoadBalancer != "round_robin" {
		t.Fatalf("route defaults: %+v", cfg.Routes)
	}
}

func TestLoadUnavailableEtcdFallsBack(t *testing.T) {
	t.Setenv("CONFIG_CENTER_TYPE", "etcd")
	t.Setenv("CONFIG_CENTER_ETCD_ENDPOINTS", "127.0.0.1:0")
	t.Setenv("CONFIG_CENTER_ETCD_TIMEOUT", "10ms")
	t.Setenv("CONFIG_CENTER_ETCD_KEY", "/gateway/config")
	path := writeLocalConfig(t, "server: {listen: ':7070'}")
	r, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Source != "local" || r.SourcePath != path || r.Config.Server.Listen != ":7070" {
		t.Fatal("expected local configuration after etcd load failed")
	}
}

func TestLoadChecksOnlyActiveRoutePolicies(t *testing.T) {
	t.Setenv("CONFIG_CENTER_TYPE", "static")
	const jwt = "{type: jwt, jwt: {header: Authorization, secret: test-only, algorithms: [HS256]}}"
	for _, tc := range []struct {
		name, storage, scheme, middleware string
		reject                            bool
	}{
		{"active Redis limit", "redis", "{}", "{rate_limit: {enabled: true, qps: 2}}", true},
		{"inactive Redis limit", "redis", "{}", "{rate_limit: {enabled: false}}", false},
		{"active local limit", "local", "{}", "{rate_limit: {enabled: true, qps: 2}}", false},
		{"missing required scheme", "local", "{}", "{auth: {scheme: missing}}", true},
		{"public route", "local", "{}", "{auth: {scheme: missing, mode: none}}", false},
		{"authenticated override", "local", "{}", "{auth: {scheme: missing, mode: none, rules: [{path: /staff, mode: required}]}}", true},
		{"missing optional scheme", "local", "{}", "{auth: {scheme: missing, optional: true}}", true},
		{"unreferenced incomplete scheme", "local", "{type: jwt}", "{}", false},
		{"unknown scheme type", "local", "{type: other}", "{auth: {scheme: example}}", true},
		{"missing JWT settings", "local", "{type: jwt}", "{auth: {scheme: example}}", true},
		{"missing JWT key", "local", "{type: jwt, jwt: {header: Authorization, algorithms: [HS256]}}", "{auth: {scheme: example}}", true},
		{"unsupported JWT algorithm", "local", "{type: jwt, jwt: {header: Authorization, secret: test-only, algorithms: [RS256]}}", "{auth: {scheme: example}}", true},
		{"valid JWT", "local", jwt, "{auth: {scheme: example}}", false},
		{"missing API key input", "local", "{type: api_key, api_key: {}}", "{auth: {scheme: example}}", true},
		{"missing API key secrets", "local", "{type: api_key, api_key: {query: key}}", "{auth: {scheme: example}}", true},
		{"valid API key query", "local", "{type: api_key, api_key: {query: key, keys: [secret-k1]}}", "{auth: {scheme: example}}", false},
		{"zero rate limit qps", "local", "{}", "{rate_limit: {enabled: true, qps: 0}}", true},
		{"bad OAuth endpoint", "local", "{type: oauth2, oauth2: {introspect_endpoint: relative}}", "{auth: {scheme: example}}", true},
		{"valid OAuth endpoint", "local", "{type: oauth2, oauth2: {introspect_endpoint: 'https://issuer.test/introspect'}}", "{auth: {scheme: example}}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := "rate_limit: {storage: " + tc.storage + "}\nauth_schemes: {example: " + tc.scheme +
				"}\nroutes: [{name: test, prefix: /test, middleware: " + tc.middleware + "}]"
			result, err := Load(writeLocalConfig(t, data))
			if result != nil {
				defer result.Close()
			}
			if (err != nil) != tc.reject {
				t.Fatalf("configuration error: %v, want rejection %v", err, tc.reject)
			}
		})
	}
}
