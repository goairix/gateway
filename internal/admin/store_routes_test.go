package admin

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	shared "github.com/goairix/config"
	"github.com/goairix/gateway/internal/config"
	"github.com/spf13/viper"
)

func decodedChange(t *testing.T, input string) Change {
	t.Helper()
	var c Change
	if err := json.Unmarshal([]byte(input), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRouteCRUDPreservesFieldsAndAuthRules(t *testing.T) {
	local := []byte("auth_schemes: {ops: {type: jwt, jwt: {header: Authorization, algorithms: [HS256], secret: sample-only}}}\n")
	remote := []byte(`routes:
  - name: api
    service: users
    prefix: /api
    unknown: secret-value # retain
    middleware:
      rate_limit: {enabled: true, qps: 20}
      auth:
        scheme: ops
        rules: [{path: /public, mode: none}]
  - name: other # untouched
    prefix: /other
    service: other
`)
	release := func(input string) (document, string) {
		t.Helper()
		d, err := loadDocument(local, remote, 5)
		if err != nil {
			t.Fatal(err)
		}
		diff, err := d.edit(decodedChange(t, input))
		if err != nil {
			t.Fatal(err)
		}
		msg := strings.Join(diff, "\n")
		if strings.Contains(msg, "secret-value") || strings.Contains(msg, "sample-only") {
			t.Fatal(msg)
		}
		remote, err = d.renderRemote()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(remote), "secret-value # retain") || !strings.Contains(string(remote), "other # untouched") {
			t.Fatal(string(remote))
		}
		next, err := loadDocument(local, remote, 6)
		if err != nil {
			t.Fatal(err)
		}
		return next, msg
	}
	d, _ := release(`{"operation":"create","fields":{"name":"live","prefix":"/live","service":"broadcast","type":"sse","timeout":"90s","strip_prefix":true,"load_balancer":"least_conn","auth_scheme":"ops","auth_mode":"required"}}`)
	if len(d.Routes) != 3 || d.Routes[2].Middleware.Auth.Scheme != "ops" || !d.Routes[2].StripPrefix || d.Routes[2].LoadBalancer != "least_conn" {
		t.Fatal(d.Routes)
	}
	d, _ = release(`{"operation":"update","route":"api","fields":{"name":"accounts","prefix":"/v2","service":"accounts","auth_mode":"optional"}}`)
	r := d.Routes[0]
	if r.Name != "accounts" || r.Prefix != "/v2" || r.Service != "accounts" || r.Middleware.Auth.Mode != "optional" || len(r.Middleware.Auth.Rules) != 1 {
		t.Fatal(r)
	}
	d, msg := release(`{"operation":"update","route":"accounts","fields":{"auth_scheme":""}}`)
	if d.Routes[0].Middleware.Auth != nil || d.Routes[0].Middleware.RateLimit.QPS != 20 || !strings.Contains(msg, "1 条子路径规则") {
		t.Fatal(msg)
	}
	d, _ = release(`{"operation":"delete","route":"live"}`)
	if len(d.Routes) != 2 || d.Routes[1].Name != "other" {
		t.Fatal(d.Routes)
	}
}

func TestRejectInvalidRouteChanges(t *testing.T) {
	local := []byte("routes: [{name: a, prefix: /a, service: x}, {name: b, prefix: /b, service: y}]")
	for _, input := range []string{
		`{"operation":"create","fields":{"prefix":"/x","name":"x"}}`,
		`{"operation":"create","fields":{"prefix":"x","name":"x","service":"sx"}}`,
		`{"operation":"create","fields":{"prefix":"/a","name":"x","service":"sx"}}`,
		`{"operation":"create","fields":{"prefix":"/x","name":"a","service":"sx"}}`,
		`{"operation":"update","route":"a","fields":{"prefix":"/b"}}`,
		`{"operation":"update","route":"a","fields":{"name":"b"}}`,
		`{"operation":"update","route":"a","fields":{"service":"../other"}}`,
		`{"operation":"update","route":"a","fields":{"prefix":"/../other"}}`,
		`{"operation":"update","route":"a","fields":{"type":"grpc"}}`,
		`{"operation":"update","route":"a","fields":{"load_balancer":"fastest"}}`,
		`{"operation":"update","route":"a","fields":{"auth_scheme":"missing"}}`,
		`{"operation":"update","route":"a","fields":{"auth_mode":"none"}}`,
		`{"operation":"update","route":"a","fields":{"auth_mode":"typo"}}`,
		`{"operation":"update","route":"a","fields":{"timeout":"-1s"}}`,
		`{"operation":"update","route":"a","fields":{"name":"a"}}`,
		`{"operation":"delete","route":"a","fields":{"name":"x"}}`,
	} {
		d, err := loadDocument(local, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.edit(decodedChange(t, input)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: %v", input, err)
		}
	}
}

type testRouteSource []byte

func (s testRouteSource) Load(context.Context) ([]byte, error)    { return s, nil }
func (testRouteSource) Watch(context.Context, func([]byte)) error { return nil }
func (testRouteSource) Close() error                              { return nil }

func TestDeleteLastInheritedRouteAndRollbackToEmpty(t *testing.T) {
	source := "crud" + strings.ToLower(rand.Text())
	t.Setenv("CONFIG_CENTER_TYPE", source)
	local := []byte("config_center: {type: " + source + "}\nroutes: [{name: inherited, prefix: /inherited, service: svc}]")
	d, err := loadDocument(local, nil, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.edit(Change{Operation: "delete", Route: "inherited"}); err != nil {
		t.Fatal(err)
	}
	out, err := d.renderRemote()
	if err != nil {
		t.Fatal(err)
	}
	shared.Register(source, func(*viper.Viper) (shared.Source, string, error) { return testRouteSource(out), source, nil })
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	if err = os.WriteFile(path, local, 0600); err != nil {
		t.Fatal(err)
	}
	checkEmpty := func() {
		t.Helper()
		result, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		if result.Source != source || len(result.Config.Routes) != 0 {
			t.Fatalf("gateway loaded %+v from %s", result.Config.Routes, result.Source)
		}
	}
	checkEmpty()
	d, err = loadDocument(local, out, 4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.edit(decodedChange(t, `{"operation":"create","fields":{"name":"x","prefix":"/x","service":"x"}}`)); err != nil {
		t.Fatal(err)
	}
	out, err = d.renderRemote()
	if err != nil {
		t.Fatal(err)
	}
	d, err = loadDocument(local, out, 5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.restore([]byte("[]")); err != nil {
		t.Fatal(err)
	}
	out, err = d.renderRemote()
	if err != nil {
		t.Fatal(err)
	}
	checkEmpty()
}

func TestDeleteOrRemoveReferencedYamlAnchors(t *testing.T) {
	local := []byte("auth_schemes: {ops: {type: jwt, jwt: {header: Authorization, algorithms: [HS256], secret: testing}}}")
	remote := []byte("routes: [{name: a, prefix: /a, service: s, middleware: {auth: &a {scheme: ops}}}, {name: b, prefix: /b, service: s, middleware: {auth: *a}}]")
	for _, input := range []string{
		`{"operation":"delete","route":"a"}`,
		`{"operation":"update","route":"a","fields":{"auth_scheme":""}}`,
		`{"operation":"update","route":"a","fields":{"auth_mode":"none"}}`,
	} {
		d, err := loadDocument(local, remote, 1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = d.edit(decodedChange(t, input)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: %v", input, err)
		}
	}
}
