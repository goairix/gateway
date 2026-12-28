package admin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func TestInheritedRoutesOnlyCopiedIntoRemoteConfig(t *testing.T) {
	local := []byte("local_secret: bootstrap-only\nroutes:\n  - NAME: api\n    timeout: 15s\n    future_setting: keep\n")
	for _, remote := range []string{"", "server: {listen: ':9000'}\n"} {
		d, err := loadDocument(local, []byte(remote), 12)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.edit(Change{Route: "api", Timeout: "25s"}); err != nil {
			t.Fatal(err)
		}
		data, err := d.renderRemote()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "bootstrap-only") || !strings.Contains(string(data), "future_setting: keep") ||
			(remote != "" && !strings.Contains(string(data), ":9000")) {
			t.Fatalf("published document %s", data)
		}
		next, err := loadDocument(local, data, 13)
		if err != nil || next.Routes[0].Timeout.String() != "25s" || next.Version == d.Version {
			t.Fatalf("%v %v", next.Routes, err)
		}
	}
}

func TestRollbackShowsProtectedChangesAndRequiresValidAuth(t *testing.T) {
	local := []byte("auth_schemes: {users: {type: jwt, jwt: {header: Authorization, algorithms: [HS256], secret: auth-secret}}}\n")
	remote := []byte("routes:\n  - name: api\n    middleware: {auth: {scheme: users}}\n    future_setting: current-secret\nserver: {listen: ':9001'}\n")
	d, err := loadDocument(local, remote, 3)
	if err != nil {
		t.Fatal(err)
	}
	before, err := yaml.Marshal(d.rawRoutes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.restore(before); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := d.restore([]byte(strings.Replace(string(before), "users", "missing", 1))); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	target := []byte(strings.Replace(string(before), "current-secret", "old-secret", 1))
	diff, err := d.restore(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(diff) != 1 || !strings.Contains(diff[0], "api") || strings.Contains(diff[0], "secret") {
		t.Fatal(diff)
	}
	out, err := d.renderRemote()
	if err != nil || !strings.Contains(string(out), ":9001") {
		t.Fatal("unrelated config changed")
	}
	restored, err := yaml.Marshal(d.rawRoutes)
	if err != nil || string(restored) != string(target) {
		t.Fatal(string(restored), err)
	}
}

func TestInvalidTimeoutEdits(t *testing.T) {
	d, err := loadDocument([]byte("routes: [{name: api}]"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range []Change{{Route: "api", Timeout: "30s"}, {Route: "api", Timeout: "0s"}, {Route: "api", Timeout: "-3s"}, {Route: "api", Timeout: "xx"}, {Route: "missing", Timeout: "1s"}} {
		if _, err := d.edit(edit); !errors.Is(err, ErrInvalid) {
			t.Fatal(edit, err)
		}
	}
	d.Routes = append(d.Routes, d.Routes[0])
	if _, err := d.edit(Change{Route: "api", Timeout: "1s"}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestEtcdUnavailableFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	local := []byte("routes: [{name: fallback}]\n")
	if err := os.WriteFile(path, local, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_CENTER_TYPE", "etcd")
	t.Setenv("CONFIG_CENTER_ETCD_ENDPOINTS", "http://127.0.0.1:1")
	t.Setenv("CONFIG_CENTER_ETCD_KEY", "/test/gateway")
	t.Setenv("CONFIG_CENTER_ETCD_TIMEOUT", "100ms")
	t.Setenv("CONFIG_CENTER_ETCD_USERNAME", "")
	t.Setenv("CONFIG_CENTER_ETCD_PASSWORD", "")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Mode() != "etcd" {
		t.Fatal(s.Mode())
	}
	if _, err := s.Read(context.Background()); err == nil {
		t.Fatal("read fallback as authoritative")
	}
	if _, err := s.Change(context.Background(), Change{Route: "fallback", Timeout: "20s", Reason: "test"}, "ops", true); err == nil {
		t.Fatal("committed with unavailable etcd")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != string(local) {
		t.Fatal("bootstrap modified")
	}
	t.Setenv("CONFIG_CENTER_ETCD_USERNAME", "user")
	t.Setenv("CONFIG_CENTER_ETCD_PASSWORD", "pass")
	t.Setenv("CONFIG_CENTER_ETCD_ALLOW_INSECURE_AUTH", "false")
	if insecure, err := Open(path); err == nil {
		insecure.Close()
		t.Fatal("plaintext credentials accepted")
	}
}

func TestRenderPreservesUnrelatedYAML(t *testing.T) {
	const remote = "# 上游配置\nupstream: &upstream !vendor {retries: 002} # 供应商设置\nbackup: *upstream\nroutes: [{name: api}]\n"
	d, err := loadDocument([]byte("{}"), []byte(remote), 11)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.edit(Change{Route: "api", Timeout: "14s"}); err != nil {
		t.Fatal(err)
	}
	out, err := d.renderRemote()
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{"# 上游配置", "&upstream", "!vendor", "002", "# 供应商设置", "*upstream", "14s"} {
		if !strings.Contains(string(out), fragment) {
			t.Fatal(string(out))
		}
	}
	d.remoteYAML = []byte("routes: &shared [{name: api}]\nbackup: *shared\n")
	if _, err := d.renderRemote(); !errors.Is(err, ErrInvalid) {
		t.Fatal("dangling alias not rejected", err)
	}
	d.remoteYAML = []byte("routes: [{name: api}]\n---\nother: document\n")
	if _, err := d.renderRemote(); !errors.Is(err, ErrInvalid) {
		t.Fatal("additional document not protected", err)
	}
}

func TestPublishPatchesOnlyTimeoutNode(t *testing.T) {
	const remote = `auth_schemes: {users: {type: api_key, api_key: {header: X-Api-Key, keys: [demo-key]}}}
defaults: &defaults {auth: {scheme: users}}
routes:
  - name: api # route comment
    middleware: *defaults
    timeout: '1s' # timeout comment
  - name: another
    middleware: *defaults
    future_value: !vendor 003 # untouched
`
	d, err := loadDocument([]byte("{}"), []byte(remote), 12)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.edit(Change{Route: "api", Timeout: "5s"}); err != nil {
		t.Fatal(err)
	}
	out, err := d.renderRemote()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(out), "*defaults") != 2 {
		t.Fatal(string(out))
	}
	for _, want := range []string{"&defaults", "# route comment", "'5s' # timeout comment", "!vendor 003 # untouched"} {
		if !strings.Contains(string(out), want) {
			t.Fatal(string(out))
		}
	}
}

func TestPublishRejectsIndirectOrSharedTimeout(t *testing.T) {
	for _, remote := range []string{
		"defaults: &list [{name: api}]\nroutes: *list",
		"defaults: &route {name: api}\nroutes: [*route]",
		"defaults: &defaults {routes: [{name: api}]}\n<<: *defaults",
		"routes: [{name: api, timeout: &t 1s}, {name: another, timeout: *t}]",
		"routes: [ &r {name: api, timeout: 1s}]\nother: *r",
	} {
		d, err := loadDocument([]byte("{}"), []byte(remote), 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.edit(Change{Route: "api", Timeout: "5s"}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unsafe alias edit %v: %s", err, remote)
		}
	}
}

func TestSnapshotUsesEffectiveGlobalRoutePrefix(t *testing.T) {
	local := []byte("server: {route_prefix: /local}\nroutes: [{name: users, prefix: /users}]")
	remote := []byte("server: {route_prefix: /v1/}")
	d, err := loadDocument(local, remote, 12)
	if err != nil || d.RoutePrefix != "/v1" {
		t.Fatalf("etcd prefix %q: %v", d.RoutePrefix, err)
	}
	t.Setenv("GATEWAY_SERVER_ROUTE_PREFIX", "/from-env")
	d, err = loadDocument(local, remote, 12)
	if err != nil || d.RoutePrefix != "/from-env" {
		t.Fatalf("environment prefix %q: %v", d.RoutePrefix, err)
	}
}
