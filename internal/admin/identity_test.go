package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func testIdentity(t *testing.T, user, password string) *Identity {
	t.Helper()
	path := filepath.Join(t.TempDir(), "account.json")
	data, err := json.Marshal(credentials{Username: user, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0400); err != nil {
		t.Fatal(err)
	}
	id, err := OpenIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func TestSessionLifecycle(t *testing.T) {
	id := testIdentity(t, "ops", "bootstrap")
	h := Console{Identity: id}.Handler()
	request := func(method, path string, body any, cookie *http.Cookie, code int) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "/api/"+path, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: got %d want %d %s", method, path, w.Code, code, w.Body)
		}
		return w
	}
	login := func(name, pwd string) *http.Cookie {
		return request("POST", "login", map[string]string{"username": name, "password": pwd}, nil, 200).Result().Cookies()[0]
	}
	request("GET", "session", nil, nil, 401)
	request("POST", "login", map[string]string{"username": "ops", "password": "wrong"}, nil, 401)
	admin := login("ops", "bootstrap")
	if !admin.HttpOnly || admin.SameSite != http.SameSiteStrictMode || admin.Path != "/api/" {
		t.Fatal("unexpected cookie flags")
	}
	session := request("GET", "session", nil, admin, 200)
	if strings.TrimSpace(session.Body.String()) != `{"name":"ops"}` {
		t.Fatal(session.Body)
	}
	request("GET", "access", nil, admin, 404)
	request("POST", "access", nil, admin, 405)
	request("POST", "login", credentials{Username: "viewer", Password: "bootstrap"}, nil, 401)
	id.sessions[admin.Value] = time.Now().Add(-time.Minute)
	request("GET", "session", nil, admin, 401)
	admin = login("ops", "bootstrap")
	r := httptest.NewRequest("POST", "https://ops.example/api/logout", nil)
	r.Header.Set("Origin", "https://other.example")
	r.AddCookie(admin)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
	request("GET", "session", nil, admin, 200)
	request("POST", "logout", nil, admin, 200)
	request("GET", "session", nil, admin, 401)
}
func TestAccountFileRequiredAndReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	if _, err := OpenIdentity(path); err == nil {
		t.Fatal("missing account accepted")
	}
	for _, raw := range []string{`{}`, `{"username":"ops","password":" "}`, `{"roles":{},"users":{}}`, `{"username":"ops","password":"pw"} {}`} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenIdentity(path); err == nil {
			t.Fatal("invalid configuration accepted")
		}
	}
	raw := []byte(`{"username":"ops","password":"configured-secret"}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	for range 2 {
		if _, err := OpenIdentity(path); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatal("unexpected files", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, got) {
		t.Fatal("account file changed", err)
	}
}

func TestIdentityPasswordHashAndHealthzAndRateLimit(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("super-secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "account.json")
	data, _ := json.Marshal(credentials{Username: "ops", PasswordHash: string(hash)})
	if err := os.WriteFile(path, data, 0400); err != nil {
		t.Fatal(err)
	}
	id, err := OpenIdentity(path)
	if err != nil {
		t.Fatalf("OpenIdentity(password_hash) error: %v", err)
	}
	h := Console{Identity: id}.Handler()

	// /healthz returns 200 without auth
	hw := httptest.NewRecorder()
	h.ServeHTTP(hw, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hw.Code != http.StatusOK || hw.Header().Get("Content-Security-Policy") == "" {
		t.Fatalf("unexpected /healthz response: %d headers=%v", hw.Code, hw.Header())
	}

	// Login with pre-hashed password succeeds
	body := strings.NewReader(`{"username":"ops","password":"super-secret"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/login", body)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("hashed login got %d, want 200", w.Code)
	}

	// Exceeding per-IP attempt cap triggers 429 before bcrypt
	got429 := false
	for i := 0; i < adminMaxAttemptsPerIP+2; i++ {
		r := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"ops","password":"bad"}`))
		r.RemoteAddr = "10.0.0.99:4321"
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected per-IP rate limit 429 on admin login")
	}
}
