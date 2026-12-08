package admin

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOnlyRouteTrial(t *testing.T) {
	const cfg = `server: {route_prefix: /v1}
auth_schemes: {session: {type: jwt, jwt: {header: Authorization, algorithms: [HS256], secret: never-return-me}}}
routes:
  - {name: fallback, prefix: /, service: generic}
  - name: users
    prefix: /users
    service: users
    canary: [{weight: 5, service: users-next}]
    middleware:
      auth: {scheme: session, rules: [{path: /public/*, mode: none}]}
`
	file := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(file, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	store := &Store{path: file}
	snap, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	handler := (Console{Store: store, Identity: testIdentity(t, "admin", "secret")}).Handler()
	trial := func(path, version string, draft any, want int) map[string]trialResult {
		t.Helper()
		body, err := json.Marshal(map[string]any{"path": path, "version": version, "draft": draft})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/api/routes/simulate", strings.NewReader(string(body)))
		req.SetBasicAuth("admin", "secret")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want || strings.Contains(w.Body.String(), "never-return-me") {
			t.Fatalf("%d %s", w.Code, w.Body.String())
		}
		var got map[string]trialResult
		if want == 200 {
			if err = json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
		}
		return got
	}
	v := snap.Version
	update := map[string]any{"route": "users", "operation": "update", "fields": map[string]any{"strip_prefix": true}}
	pair := trial("/v1/users/public/a%2Fb?x=1&x=2", v, update, 200)
	if a, b := pair["current"], pair["draft"]; a.AuthMode != "none" || b.AuthMode != "none" || a.Upstream != "/users/public/a%2Fb?x=1&x=2" || b.Upstream != "/public/a%2Fb?x=1&x=2" || a.Service != "users" || len(a.CanaryServices) != 1 {
		t.Fatal(pair)
	}
	if got := trial("/v1/users/info", v, nil, 200)["current"]; got.AuthMode != "required" || got.AuthScheme != "session" {
		t.Fatal(got)
	}
	if got := trial("/v1/users", v, map[string]string{"route": "users", "operation": "delete"}, 200)["draft"]; got.Route != "fallback" || got.Service != "generic" {
		t.Fatal(got)
	}
	if got := trial("/v1/new", v, map[string]any{"operation": "create", "fields": map[string]string{"prefix": "/new", "name": "new", "service": "catalog"}}, 200)["draft"]; got.Service != "catalog" {
		t.Fatal(got)
	}
	if got := trial("/v10/users", v, nil, 200)["current"]; got.Outcome != "unmatched" {
		t.Fatal(got)
	}
	if got := trial("/%68ealth", v, nil, 200)["current"]; got.Outcome != "health" {
		t.Fatal(got)
	}
	trial("https://example.org/", v, nil, 400)
	trial("/v1/users", "stale", update, 409)
	trial("/v1", v, map[string]string{"operation": "rollback"}, 400)
	raw, err := os.ReadFile(file)
	if err != nil || string(raw) != cfg {
		t.Fatal("trial modified configuration")
	}
}
