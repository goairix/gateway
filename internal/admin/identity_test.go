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
)

func testIdentity(t *testing.T, user, pwd, viewer, vpwd string) *Identity {
	t.Helper()
	id, err := OpenIdentity(filepath.Join(t.TempDir(), "accounts.json"), user, pwd, viewer, vpwd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { id.Close() })
	return id
}

func TestAccessLifecycle(t *testing.T) {
	id := testIdentity(t, "ops", "bootstrap", "viewer", "reader")
	h := Console{Identity: id, Store: &Store{path: filepath.Join(t.TempDir(), "missing")}}.Handler()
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
	request("GET", "access", nil, nil, 401)
	request("POST", "login", map[string]string{"username": "ops", "password": "wrong"}, nil, 401)
	admin := login("ops", "bootstrap")
	if !admin.HttpOnly || admin.SameSite != http.SameSiteStrictMode || admin.Path != "/api/" {
		t.Fatal("unexpected cookie flags")
	}
	viewer := login("viewer", "reader")
	request("POST", "access", accessChange{}, viewer, 403)
	request("GET", "access", nil, viewer, 403)
	change := func(cmd accessChange, code int) {
		t.Helper()
		cmd.Revision = id.data.Revision
		request("POST", "access", cmd, admin, code)
	}
	change(accessChange{Action: "create_role", Name: "发布员", Permissions: []string{routesWrite}}, 200)
	change(accessChange{Action: "create_user", Name: "alex", Role: "发布员", Password: "initial-password"}, 200)
	change(accessChange{Action: "delete_role", Name: "发布员"}, 409)
	token := login("alex", "initial-password")
	request("POST", "cases/save", nil, token, 403)
	d := request("GET", "session", nil, token, 200)
	if !strings.Contains(d.Body.String(), routesWrite) {
		t.Fatal(d.Body)
	}
	change(accessChange{Action: "update_role", Name: "发布员", Permissions: []string{casesWrite}}, 200)
	request("POST", "publish", nil, token, 403)
	d = request("GET", "session", nil, token, 200)
	if strings.Contains(d.Body.String(), routesWrite) || !strings.Contains(d.Body.String(), casesWrite) {
		t.Fatal(d.Body)
	}
	change(accessChange{Action: "update_user", Name: "alex", Role: "发布员", Password: "replacement-password"}, 200)
	request("GET", "session", nil, token, 401)
	request("POST", "login", map[string]string{"username": "alex", "password": "initial-password"}, nil, 401)
	token = login("alex", "replacement-password")
	change(accessChange{Action: "update_user", Name: "alex", Role: "只读", Disabled: true}, 200)
	request("GET", "session", nil, token, 401)
	request("POST", "login", map[string]string{"username": "alex", "password": "replacement-password"}, nil, 401)
	change(accessChange{Action: "delete_user", Name: "alex"}, 200)
	change(accessChange{Action: "delete_role", Name: "发布员"}, 200)
	change(accessChange{Action: "delete_user", Name: "ops"}, 409)
	change(accessChange{Action: "update_role", Name: "只读", Permissions: grants}, 400)
	request("POST", "access", accessChange{Revision: "old"}, admin, 409)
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
	s := id.sessions[viewer.Value]
	s.expires = time.Now().Add(-time.Minute)
	id.sessions[viewer.Value] = s
	request("GET", "session", nil, viewer, 401)
}
func TestIdentityReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	id, err := OpenIdentity(path, "ops", "first-secret", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenIdentity(path, "ops", "second", "", ""); err == nil {
		t.Fatal("same database concurrently opened")
	}
	_, err = id.changeAccess("ops", accessChange{Revision: id.data.Revision, Action: "update_user", Name: "ops", Role: "管理员", Password: "new-secret-password"})
	if err != nil {
		t.Fatal(err)
	}
	if err := id.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("new-secret-password")) {
		t.Fatal("bad password storage", err)
	}
	id, err = OpenIdentity(path, "ops", "first-secret", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer id.Close()
	p, _, _ := id.passwordLogin("ops", "first-secret", false)
	if p.Name != "" {
		t.Fatal("bootstrap reset password")
	}
	p, _, _ = id.passwordLogin("ops", "new-secret-password", false)
	if p.Name != "ops" {
		t.Fatal("account not persisted")
	}
}
