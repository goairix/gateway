package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/golang-jwt/jwt/v5"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestAPIKeyAuth_RejectsWrongKeyAndEmptyConfig(t *testing.T) {
	// Wrong key must be rejected with 401
	cfg := &config.APIKeyConfig{Header: "X-API-Key", Keys: []string{"valid-key-1", "valid-key-2"}}
	h := newAPIKeyAuth(cfg, false)(okHandler)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-API-Key", "arbitrary-attacker-key")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong API key got %d, want 401", w.Code)
	}

	// Empty Keys list must fail closed with 500
	emptyH := newAPIKeyAuth(&config.APIKeyConfig{Header: "X-API-Key"}, false)(okHandler)
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Header.Set("X-API-Key", "anything")
	w2 := httptest.NewRecorder()
	emptyH.ServeHTTP(w2, req2)
	if w2.Code != http.StatusInternalServerError {
		t.Fatalf("empty API key config got %d, want 500", w2.Code)
	}
}

func TestAuth_StripsSpoofedClaimsHeadersAcrossAllModes(t *testing.T) {
	scheme := config.AuthSchemeConfig{
		Type: "jwt",
		JWT: &config.JWTConfig{
			Secret:     testJWTSecret,
			Algorithms: []string{"HS256"},
			Header:     "Authorization",
			ClaimsToHeaders: map[string]string{
				"user_id": "X-User-Id",
				"role":    "X-User-Role",
			},
		},
	}
	authCfg := config.RouteAuthConfig{
		Scheme: "app",
		Mode:   "required",
		Rules: []config.AuthRuleConfig{
			{Path: "/public", Mode: "none"},
			{Path: "/optional", Mode: "optional"},
		},
	}
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Got-User", r.Header.Get("X-User-Id"))
		w.Header().Set("Got-Role", r.Header.Get("X-User-Role"))
		w.WriteHeader(http.StatusOK)
	})
	h := NewAuth(scheme, authCfg, "/api")(echo)

	// 1. none mode must strip spoofed headers
	req := httptest.NewRequest(http.MethodGet, "/api/public", nil)
	req.Header.Set("X-User-Id", "admin")
	req.Header.Set("X-User-Role", "superadmin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get("Got-User") != "" || w.Header().Get("Got-Role") != "" {
		t.Fatalf("none mode leaked spoofed headers: user=%q role=%q", w.Header().Get("Got-User"), w.Header().Get("Got-Role"))
	}

	// 2. optional mode without token must strip spoofed headers
	req2 := httptest.NewRequest(http.MethodGet, "/api/optional", nil)
	req2.Header.Set("X-User-Id", "admin")
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK || w2.Header().Get("Got-User") != "" {
		t.Fatalf("optional mode leaked spoofed header: %q", w2.Header().Get("Got-User"))
	}

	// 3. required mode with valid token missing `role` claim must strip spoofed `X-User-Role`
	tok, err := signToken(jwt.MapClaims{"user_id": "u42", "exp": time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodGet, "/api/private", nil)
	req3.Header.Set("Authorization", "Bearer "+tok)
	req3.Header.Set("X-User-Id", "attacker")
	req3.Header.Set("X-User-Role", "superadmin")
	w3 := httptest.NewRecorder()
	h.ServeHTTP(w3, req3)
	if w3.Code != http.StatusOK || w3.Header().Get("Got-User") != "u42" || w3.Header().Get("Got-Role") != "" {
		t.Fatalf("required mode failed header isolation: user=%q role=%q", w3.Header().Get("Got-User"), w3.Header().Get("Got-Role"))
	}
}

func TestOAuth2_FormEncodingAndStatusCheck(t *testing.T) {
	var receivedToken string
	var extraParam string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		receivedToken = r.Form.Get("token")
		extraParam = r.Form.Get("injected")
		_ = json.NewEncoder(w).Encode(map[string]any{"active": true})
	}))
	defer srv.Close()

	cfg := &config.OAuth2Config{IntrospectEndpoint: srv.URL, ClientID: "id", ClientSecret: "sec"}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer abc&injected=evil")
	w := httptest.NewRecorder()
	newOAuth2Auth(cfg, false)(okHandler).ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status %d", w.Code)
	}
	if receivedToken != "abc&injected=evil" || extraParam != "" {
		t.Fatalf("form parameter injection occurred: token=%q injected=%q", receivedToken, extraParam)
	}
}

func TestSanitizeHopByHop_ProtectsGatewayHeaders(t *testing.T) {
	h := SanitizeHopByHop()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Evil-Hop") != "" {
			t.Error("client hop-by-hop header was not stripped")
		}
		if r.Header.Get("Connection") != "" {
			t.Errorf("unexpected Connection header: %q", r.Header.Get("Connection"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Connection", "X-Evil-Hop, X-User-Id")
	req.Header.Set("X-Evil-Hop", "1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
}

func TestRequestSign_RejectsMethodPathQueryReplayAndEmptySecret(t *testing.T) {
	cfg := newRequestSignConfig(true)
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	sig, ok := ComputeRequestSignature("hmac-sha256", cfg.Secret, http.MethodGet, "/api/public", "a=1", timestamp, nil)
	if !ok {
		t.Fatal("failed to compute signature")
	}

	h := NewRequestSign(cfg)(okHandler)

	// Replaying GET /api/public?a=1 signature against DELETE /api/admin must fail
	req := httptest.NewRequest(http.MethodDelete, "/api/admin?a=1", nil)
	req.Header.Set(cfg.SignHeader, sig)
	req.Header.Set(cfg.TimestampHeader, timestamp)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-method/path replay got %d, want 403", w.Code)
	}

	// Empty secret must fail closed with 500
	badCfg := cfg
	badCfg.Secret = ""
	w2 := httptest.NewRecorder()
	NewRequestSign(badCfg)(okHandler).ServeHTTP(w2, req)
	if w2.Code != http.StatusInternalServerError {
		t.Fatalf("empty secret got %d, want 500", w2.Code)
	}
}

func TestRateLimit_BoundedMaxKeysAndInvalidQPS(t *testing.T) {
	// QPS <= 0 must not panic and must fail closed
	h := NewRateLimit(config.RateLimitConfig{}, config.RouteRateLimitConfig{Enabled: true, QPS: -1}, "bad")(okHandler)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("invalid QPS got %d, want 500", w.Code)
	}

	// MaxKeys caps total stored limiters
	rl := newRateLimiter(config.RateLimitConfig{MaxKeys: 64}, config.RouteRateLimitConfig{Enabled: true, QPS: 100}, nil)
	now := time.Now()
	for i := 0; i < 500; i++ {
		rl.getLimiter("10.0.0."+strconv.Itoa(i), now)
	}
	total := 0
	for i := range rl.shards {
		rl.shards[i].mu.Lock()
		total += len(rl.shards[i].entries)
		rl.shards[i].mu.Unlock()
	}
	if total > 64 {
		t.Fatalf("rate limiter exceeded maxKeys cap: got %d > 64", total)
	}
}

func TestClientIPExtractor_TrustedProxies(t *testing.T) {
	ex := NewClientIPExtractor([]string{"10.0.0.0/8"})

	// From trusted proxy: right-most untrusted XFF wins
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.1.2.3:12345"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9, 10.9.9.9")
	if got := ex.Extract(req); got != "203.0.113.9" {
		t.Fatalf("got %q, want 203.0.113.9", got)
	}

	// From untrusted direct peer: ignore spoofed XFF
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "198.51.100.5:5555"
	req2.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := ex.Extract(req2); got != "198.51.100.5" {
		t.Fatalf("got %q, want 198.51.100.5", got)
	}
}

func TestTracing_IgnoresUntrustedLegacyTraceIDByDefault(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.NeverSample())),
		sdktrace.WithSpanProcessor(rec),
	)
	defer tp.Shutdown(t.Context())
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer otel.SetTracerProvider(prev)

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set("X-Trace-Id", "abcdef1111111111abcdef1111111111")
	NewTracing()(okHandler).ServeHTTP(httptest.NewRecorder(), req)
	if len(rec.Ended()) != 0 {
		t.Fatalf("untrusted X-Trace-Id bypassed NeverSample sampler: recorded %d spans", len(rec.Ended()))
	}
}

func TestCORS_WildcardAndNonPreflightOptions(t *testing.T) {
	called := false
	h := NewCORS(config.CORSConfig{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "OPTIONS"},
	})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	// OPTIONS without Access-Control-Request-Method is NOT a CORS preflight
	req := httptest.NewRequest(http.MethodOptions, "/api", nil)
	req.Header.Set("Origin", "https://foo.test")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if !called || w.Code != http.StatusOK {
		t.Fatalf("non-preflight OPTIONS should pass through: called=%v code=%d", called, w.Code)
	}
	if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("wildcard CORS reflected origin %q instead of '*'", got)
	}
}
