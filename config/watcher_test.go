package config

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// Set CONFIG_TEST_ETCD_ENDPOINT to a disposable etcd server to exercise the gateway.
func TestGatewayEtcdReload(t *testing.T) {
	endpoint := os.Getenv("CONFIG_TEST_ETCD_ENDPOINT")
	if endpoint == "" {
		t.Skip("set CONFIG_TEST_ETCD_ENDPOINT to run the etcd integration")
	}
	client, err := clientv3.New(clientv3.Config{Endpoints: []string{endpoint}, DialTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	key := fmt.Sprintf("/gateway-config-test/%d", time.Now().UnixNano())
	for _, suffix := range []string{"TYPE", "ETCD_ENDPOINTS", "ETCD_KEY"} {
		for _, prefix := range []string{"CONFIG_CENTER_", "GATEWAY_CONFIG_CENTER_"} {
			name := prefix + suffix
			t.Setenv(name, "")
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Chdir(t.TempDir())
	dotenv := fmt.Sprintf("GATEWAY_CONFIG_CENTER_TYPE=etcd\nGATEWAY_CONFIG_CENTER_ETCD_ENDPOINTS=%s\nGATEWAY_CONFIG_CENTER_ETCD_KEY=%s\n", endpoint, key)
	if err := os.WriteFile(".env", []byte(dotenv), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GATEWAY_LOG_LEVEL", "warn")
	path := writeLocalConfig(t, "server: {listen: ':8088'}\nroutes: [{name: local}]")
	if _, err := client.Put(ctx, key, "routes: [{name: remote}]"); err != nil {
		t.Fatal(err)
	}
	defer client.Delete(ctx, key)
	r, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Source != "etcd" || r.SourcePath != key {
		t.Fatalf("source = %s, path = %s", r.Source, r.SourcePath)
	}
	check := func(cfg *Config, name string) {
		t.Helper()
		if cfg.Server.Listen != ":8088" || cfg.Log.Level != "warn" || len(cfg.Routes) != 1 ||
			cfg.Routes[0].Name != name || cfg.Routes[0].LoadBalancer != "round_robin" || cfg.Routes[0].Timeout != 30*time.Second {
			t.Fatalf("unexpected snapshot for %s: server=%+v, routes=%+v", name, cfg.Server, cfg.Routes)
		}
	}
	check(r.Config, "remote")
	updates := make(chan *Config, 4)
	if err := r.Watch(ctx, func(cfg *Config) { updates <- cfg }); err != nil {
		t.Fatal(err)
	}
	next := func(want string) {
		t.Helper()
		select {
		case cfg := <-updates:
			check(cfg, want)
		case <-ctx.Done():
			t.Fatalf("waiting for route %q: %v", want, ctx.Err())
		}
	}
	if _, err := client.Put(ctx, key, "routes: [{name: updated}]"); err != nil {
		t.Fatal(err)
	}
	next("updated")
	if _, err := client.Put(ctx, key, "routes: ["); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	next("local")
}
