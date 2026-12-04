package admin

import (
	"context"
	"encoding/json"
	"github.com/goairix/gateway/config"
	"github.com/goairix/gateway/server"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNodeConfirmationUsesEachRunningSnapshot(t *testing.T) {
	routes := []config.RouteConfig{{Name: "api", Timeout: 5 * time.Second}}
	digest := config.RouteDigest(routes)
	makeNode := func(reported string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/routes/status" || r.Header.Get("Authorization") != "Bearer token" {
				http.Error(w, "denied", 403)
				return
			}
			_ = json.NewEncoder(w).Encode(server.RouteStatus{Digest: reported, Routes: config.SummarizeRoutes(routes), AppliedAt: time.Now().UTC()})
		}))
	}
	a, b, offline := makeNode(digest), makeNode(config.RouteDigest(nil)), makeNode(digest)
	defer a.Close()
	defer b.Close()
	offline.Close()
	nodes, err := ParseNodes("a=" + a.URL + ",b=" + b.URL + ",c=" + offline.URL)
	if err != nil {
		t.Fatal(err)
	}
	got := (Console{Nodes: nodes, Token: "token"}).pollNodes(context.Background(), digest)
	if got[0].State != "applied" || got[0].Routes[0].Timeout != "5s" || got[1].State != "pending" || got[2].State != "unreachable" || got[2].RouteStatus != nil {
		t.Fatal(got)
	}
}
func TestReadOnlyAccount(t *testing.T) {
	h := (Console{Operator: "ops", Password: "write", Viewer: "viewer", ViewerPassword: "read"}).Handler()
	for _, path := range []string{"/api/preview", "/api/publish", "/api/rollback"} {
		req := httptest.NewRequest("POST", path, nil)
		req.SetBasicAuth("viewer", "read")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 403 {
			t.Fatal(path, w.Code)
		}
	}
}
