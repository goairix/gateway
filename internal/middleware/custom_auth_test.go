package middleware

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goairix/gateway/internal/auth"
	"github.com/goairix/gateway/internal/config"
)

type demoProjectAuthConfig struct {
	Header string `mapstructure:"header"`
	Prefix string `mapstructure:"prefix"`
}

type demoProjectDriver struct{}

func (demoProjectDriver) Validate(scheme config.AuthSchemeConfig) error {
	var cfg demoProjectAuthConfig
	if err := auth.DecodeOptions(scheme, &cfg); err != nil {
		return err
	}
	if cfg.Header == "" || cfg.Prefix == "" {
		return errors.New("header 和 prefix 不能为空")
	}
	return nil
}

func (demoProjectDriver) Build(scheme config.AuthSchemeConfig) (auth.Authenticator, error) {
	var cfg demoProjectAuthConfig
	if err := auth.DecodeOptions(scheme, &cfg); err != nil {
		return nil, err
	}
	if cfg.Header == "" || cfg.Prefix == "" {
		return nil, errors.New("demo_project 配置不完整")
	}
	return &demoProjectAuth{cfg: cfg}, nil
}

type demoProjectAuth struct {
	cfg demoProjectAuthConfig
}

func (a *demoProjectAuth) ManagedHeaders() []string     { return []string{"X-Project-User"} }
func (a *demoProjectAuth) BypassCacheHeaders() []string { return []string{a.cfg.Header} }

func (a *demoProjectAuth) Authenticate(r *http.Request) (*auth.Identity, error) {
	raw := r.Header.Get(a.cfg.Header)
	if raw == "" {
		return nil, nil
	}
	user, ok := strings.CutPrefix(raw, a.cfg.Prefix)
	if !ok || user == "" {
		return nil, &auth.StatusError{
			Code:        http.StatusUnauthorized,
			ContentType: "application/json; charset=utf-8",
			Body:        []byte(`{"code":40101,"msg":"invalid project token"}`),
		}
	}
	return &auth.Identity{
		Subject: user,
		Claims:  map[string]string{"uid": user, "X-Project-User": user},
		Headers: map[string]string{"X-Project-User": user},
	}, nil
}

func TestCustomAuthDriverEndToEnd(t *testing.T) {
	auth.Register("demo_project", demoProjectDriver{})

	// 1. Validate YAML decoding via AuthSchemeConfig.Options + config.Load + key_by=claim
	t.Setenv("CONFIG_CENTER_TYPE", "static")
	yamlBody := `auth_schemes:
  proj:
    type: demo_project
    demo_project:
      header: X-Project-Token
      prefix: "pt_"
routes:
  - name: proj-api
    prefix: /api/proj
    service: proj-svc
    middleware:
      auth:
        scheme: proj
        mode: required
        rules:
          - path: /public
            mode: none
          - path: /opt
            mode: optional
      rate_limit:
        enabled: true
        qps: 1
        key_by: claim
        key_name: uid
`
	cfgPath := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load with custom auth driver failed: %v", err)
	}
	defer res.Close()

	scheme := res.Config.AuthSchemes["proj"]
	route := res.Config.Routes[0]

	h := Chain(
		NewAuth(scheme, *route.Middleware.Auth, route.Prefix),
		NewRateLimit(res.Config.RateLimit, *route.Middleware.RateLimit, route.Name, NewClientIPExtractor(nil)),
	)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Got-User", r.Header.Get("X-Project-User"))
		w.WriteHeader(http.StatusOK)
	}))

	// Spoofed managed header on mode: none subpath must be stripped
	reqPub := httptest.NewRequest(http.MethodGet, "/api/proj/public", nil)
	reqPub.Header.Set("X-Project-User", "spoofed-admin")
	recPub := httptest.NewRecorder()
	h.ServeHTTP(recPub, reqPub)
	if recPub.Code != http.StatusOK || recPub.Header().Get("X-Got-User") != "" {
		t.Fatalf("public route did not strip spoofed header: code=%d got=%q", recPub.Code, recPub.Header().Get("X-Got-User"))
	}

	// Custom JSON StatusError on bad token
	reqBad := httptest.NewRequest(http.MethodGet, "/api/proj/orders", nil)
	reqBad.Header.Set("X-Project-Token", "bad")
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusUnauthorized || !strings.Contains(recBad.Body.String(), `"code":40101`) {
		t.Fatalf("expected custom JSON StatusError, got code=%d body=%q", recBad.Code, recBad.Body.String())
	}

	// Valid token injects header & isolates rate limit by verified claim "uid"
	reqA1 := httptest.NewRequest(http.MethodGet, "/api/proj/orders", nil)
	reqA1.RemoteAddr = "10.0.0.1:1111"
	reqA1.Header.Set("X-Project-Token", "pt_alice")
	recA1 := httptest.NewRecorder()
	h.ServeHTTP(recA1, reqA1)
	if recA1.Code != http.StatusOK || recA1.Header().Get("X-Got-User") != "alice" {
		t.Fatalf("alice #1 code=%d got=%q", recA1.Code, recA1.Header().Get("X-Got-User"))
	}

	reqB1 := httptest.NewRequest(http.MethodGet, "/api/proj/orders", nil)
	reqB1.RemoteAddr = "10.0.0.1:1111"
	reqB1.Header.Set("X-Project-Token", "pt_bob")
	recB1 := httptest.NewRecorder()
	h.ServeHTTP(recB1, reqB1)
	if recB1.Code != http.StatusOK || recB1.Header().Get("X-Got-User") != "bob" {
		t.Fatalf("bob #1 code=%d got=%q", recB1.Code, recB1.Header().Get("X-Got-User"))
	}

	// Alice 2nd request from another IP hits 429 because claim bucket is per-uid
	reqA2 := httptest.NewRequest(http.MethodGet, "/api/proj/orders", nil)
	reqA2.RemoteAddr = "10.0.0.2:2222"
	reqA2.Header.Set("X-Project-Token", "pt_alice")
	recA2 := httptest.NewRecorder()
	h.ServeHTTP(recA2, reqA2)
	if recA2.Code != http.StatusTooManyRequests {
		t.Fatalf("alice #2 expected 429, got %d", recA2.Code)
	}

	// Optional subpath allows missing credentials
	reqOpt := httptest.NewRequest(http.MethodGet, "/api/proj/opt", nil)
	reqOpt.RemoteAddr = "10.0.0.3:3333"
	recOpt := httptest.NewRecorder()
	h.ServeHTTP(recOpt, reqOpt)
	if recOpt.Code != http.StatusOK || recOpt.Header().Get("X-Got-User") != "" {
		t.Fatalf("optional subpath code=%d got=%q", recOpt.Code, recOpt.Header().Get("X-Got-User"))
	}
}

func TestAuthReviewRegressions(t *testing.T) {
	// 1. Uppercase / padded built-in types must NOT cause infinite recursion in Usable() / auth.Validate()
	upperJWT := config.AuthSchemeConfig{
		Type: " JWT ",
		JWT:  &config.JWTConfig{Secret: "s", Algorithms: []string{"HS256"}},
	}
	if !upperJWT.Usable() {
		t.Fatal("expected normalized ' JWT ' scheme to be usable")
	}
	if err := auth.Validate(upperJWT); err != nil {
		t.Fatalf("auth.Validate(' JWT ') unexpected error: %v", err)
	}

	// 2. api_key must be rejected for key_by=claim even when internal/auth is registered
	t.Setenv("CONFIG_CENTER_TYPE", "static")
	apiKeyClaimYAML := `auth_schemes:
  partner:
    type: api_key
    api_key:
      header: X-API-Key
      keys: ["k1"]
routes:
  - name: r1
    prefix: /api/r1
    service: svc
    middleware:
      auth:
        scheme: partner
        mode: required
      rate_limit:
        enabled: true
        qps: 10
        key_by: claim
        key_name: uid
`
	cfgPath := filepath.Join(t.TempDir(), "gateway.yaml")
	if err := os.WriteFile(cfgPath, []byte(apiKeyClaimYAML), 0600); err != nil {
		t.Fatal(err)
	}
	if res, err := config.Load(cfgPath); err == nil {
		res.Close()
		t.Fatal("expected api_key + key_by=claim to be rejected")
	}

	// 3. Flat scalar option matching scheme.Type must decode cleanly instead of unwrapping scalar
	var cookieCfg struct {
		Cookie string `mapstructure:"cookie"`
	}
	err := auth.DecodeOptions(config.AuthSchemeConfig{
		Type:    "cookie",
		Options: map[string]any{"cookie": "session_id"},
	}, &cookieCfg)
	if err != nil || cookieCfg.Cookie != "session_id" {
		t.Fatalf("flat scalar DecodeOptions failed: cfg=%+v err=%v", cookieCfg, err)
	}
}
