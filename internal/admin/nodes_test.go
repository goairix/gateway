package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/server"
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
	nodes, err := NewNodeSource("a="+a.URL+",b="+b.URL+",c="+offline.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	got := (Console{Nodes: nodes, Token: "token"}).pollNodes(context.Background()).nodes
	for i := range got {
		got[i].confirm(Snapshot{Digest: digest}, config.SummarizeRoutes(routes))
	}
	if got[0].State != "applied" || got[0].Routes[0].Timeout != "5s" || got[1].State != "pending" || got[2].State != "unreachable" || got[2].RouteStatus != nil {
		t.Fatal(got)
	}
}
func TestUnconfiguredAccountRejected(t *testing.T) {
	h := (Console{Identity: testIdentity(t, "ops", "write")}).Handler()
	for _, path := range []string{"/api/preview", "/api/publish", "/api/rollback"} {
		req := httptest.NewRequest("POST", path, nil)
		req.SetBasicAuth("viewer", "read")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 401 {
			t.Fatal(path, w.Code)
		}
	}
}

func TestConfigReadFailureStillShowsLiveNodes(t *testing.T) {
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(server.RouteStatus{Digest: config.RouteDigest(nil), AppliedAt: time.Now().UTC(), Traffic: &server.TrafficSnapshot{Active: 4}})
	}))
	defer live.Close()
	targets, err := NewNodeSource("edge="+live.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	console := Console{Store: &Store{path: t.TempDir() + "/missing.yaml"}, Identity: testIdentity(t, "ops", "test"), Nodes: targets}
	req := httptest.NewRequest("GET", "/api/state", nil)
	req.SetBasicAuth("ops", "test")
	w := httptest.NewRecorder()
	console.Handler().ServeHTTP(w, req)
	var state struct {
		ConfigurationError string `json:"configuration_error"`
		Writable           bool
		Version            string
		Nodes              []nodeState
	}
	if err = json.Unmarshal(w.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if w.Code != 200 || state.ConfigurationError == "" || state.Writable || state.Version != "" || len(state.Nodes) != 1 || state.Nodes[0].State != "unknown" || state.Nodes[0].Traffic.Active != 4 {
		t.Fatalf("unexpected state: %+v", state)
	}
}

func TestNodeDiagnosticsIdentifyCauseWithoutReturningResponseBody(t *testing.T) {
	for _, tc := range []struct {
		status        int
		body, message string
	}{
		{401, "test-secret", "令牌"}, {404, "test-secret", "404"}, {503, "test-secret", "503"},
		{200, "test-secret", "JSON"}, {200, `{"digest":"test-secret"}`, "生效时间"},
		{200, `{"digest":"test-secret","applied_at":"2026-01-01T00:00:00Z"}`, "摘要无效"},
	} {
		n := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		got := (Console{}).inspectNode(context.Background(), Node{Name: "test", URL: n.URL})
		n.Close()
		if got.State != "unreachable" || !strings.Contains(got.Diagnostic, tc.message) || strings.Contains(got.Diagnostic, "test-secret") {
			t.Fatal(got)
		}
	}
	if nodeReadError(context.DeadlineExceeded) == nodeReadError(syscall.ECONNREFUSED) {
		t.Fatal("timeout and connection refusal have identical diagnostics")
	}
}

func TestNodeDifferencesIncludeVisibleFieldsAndProtectedChanges(t *testing.T) {
	target := Snapshot{Digest: "new", RoutePrefix: "/v2"}
	want := []config.RouteSummary{{Name: "users", Timeout: "8s"}, {Name: "added"}}
	oldPrefix := "/v1"
	observed := nodeState{RouteStatus: &server.RouteStatus{Digest: "old", RoutePrefix: &oldPrefix,
		Routes: []config.RouteSummary{{Name: "users", Timeout: "5s"}, {Name: "old"}}}}
	observed.confirm(target, want)
	info := strings.Join(observed.Differences, ";")
	for _, word := range []string{"/v1", "/v2", "5s", "8s", "users", "节点额外加载路由 old", "节点缺少路由 added"} {
		if !strings.Contains(info, word) {
			t.Fatalf("missing %s in %s", word, info)
		}
	}
	protected := nodeState{RouteStatus: &server.RouteStatus{Digest: "old", RoutePrefix: &target.RoutePrefix, Routes: want}}
	protected.confirm(target, want)
	if protected.State != "pending" || len(protected.Differences) != 1 || !strings.Contains(protected.Differences[0], "无法定位") {
		t.Fatal(protected)
	}
}

func TestCanaryDiffDistinguishesUnknownAndKnownEmpty(t *testing.T) {
	want := []config.RouteSummary{{Name: "api", CanaryServices: []string{"beta"}}}
	for _, tc := range []struct {
		candidates []string
		message    string
	}{
		{nil, "未上报灰度候选"},
		{[]string{}, "实际 []"},
		{[]string{"beta"}, ""},
	} {
		got := routeDifferences(want, []config.RouteSummary{{Name: "api", CanaryServices: tc.candidates}})
		if tc.message == "" && len(got) != 0 || tc.message != "" && (len(got) != 1 || !strings.Contains(got[0], tc.message)) {
			t.Fatalf("candidates %#v: %v", tc.candidates, got)
		}
	}
}

func TestDNSNodeSource(t *testing.T) {
	for _, tc := range []struct{ address, name string }{
		{"127.0.0.1:9101", "127.0.0.1"}, {"[::1]:9101", "::1"},
	} {
		resolve, err := NewNodeSource("", tc.address)
		if err != nil {
			t.Fatal(err)
		}
		nodes, err := resolve(t.Context())
		if err != nil || len(nodes) != 1 || nodes[0] != (Node{Name: tc.name, URL: "http://" + tc.address + "/routes/status"}) {
			t.Fatalf("%s: %v, %v", tc.address, nodes, err)
		}
	}
	for _, tc := range [][2]string{{"", ""}, {"a=http://localhost", "gateway:9101"}, {"", "gateway"}, {"", ":9101"}, {"", "gateway:65536"}} {
		if _, err := NewNodeSource(tc[0], tc[1]); err == nil {
			t.Errorf("accepted %q", tc)
		}
	}
}
