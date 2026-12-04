package admin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStaticIsReadOnly(t *testing.T) {
	t.Setenv("CONFIG_CENTER_TYPE", "static")
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	data := []byte("routes:\n  - name: api\n    prefix: /api\n    service: users\nauth_schemes:\n  api:\n    jwt:\n      secret: confidential\n")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	h := Console{Store: store, Identity: testIdentity(t, "ops", "secret", "viewer", "")}.Handler()
	for _, tc := range []struct {
		method, path string
		code         int
	}{{"GET", "/api/state", 200}, {"GET", "/", 200}, {"POST", "/api/preview", 403}, {"POST", "/api/publish", 403}, {"POST", "/api/rollback", 403}} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		r.Header.Set("Content-Type", "application/json")
		r.SetBasicAuth("ops", "secret")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code || strings.Contains(w.Body.String(), "confidential") {
			t.Fatalf("%s: %d", tc.path, w.Code)
		}
	}
	got, _ := os.ReadFile(path)
	if string(got) != string(data) {
		t.Fatal("static YAML changed")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
}
