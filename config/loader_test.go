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
