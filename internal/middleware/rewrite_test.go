package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goairix/gateway/internal/config"
)

func TestRewritePathRegexAndResponseHeaders(t *testing.T) {
	cfg := config.RouteRewriteConfig{
		AddHeaders:            map[string]string{"X-Gateway": "goairix"},
		RemoveHeaders:         []string{"X-Internal-Secret"},
		PathRegex:             `^/api/v1/users/(\d+)/profile$`,
		PathReplacement:       `/v2/profiles/$1`,
		AddResponseHeaders:    map[string]string{"X-Served-By": "gateway-v1", "X-Frame-Options": "DENY"},
		RemoveResponseHeaders: []string{"Server", "X-Powered-By"},
	}

	var gotPath, gotGW, gotSecret string
	h := NewRewrite(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotGW = r.Header.Get("X-Gateway")
		gotSecret = r.Header.Get("X-Internal-Secret")
		w.Header().Set("Server", "upstream-secret-server")
		w.Header().Set("X-Powered-By", "Go")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/users/987/profile", nil)
	req.Header.Set("X-Internal-Secret", "drop-me")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if gotPath != "/v2/profiles/987" {
		t.Fatalf("rewritten path=%q, want /v2/profiles/987", gotPath)
	}
	if gotGW != "goairix" || gotSecret != "" {
		t.Fatalf("request headers gw=%q secret=%q", gotGW, gotSecret)
	}
	if rec.Header().Get("X-Served-By") != "gateway-v1" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("response add headers missing: %+v", rec.Header())
	}
	if rec.Header().Get("Server") != "" || rec.Header().Get("X-Powered-By") != "" {
		t.Fatalf("response remove headers not stripped: %+v", rec.Header())
	}
}
