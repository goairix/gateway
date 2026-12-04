package admin

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

type identityKey struct{}

func current(r *http.Request) principal { return r.Context().Value(identityKey{}).(principal) }

const cookieName = "gateway_admin_session"
const sessionLifetime = 8 * time.Hour

func (c Console) cookie(r *http.Request, value string, age int) *http.Cookie {
	return &http.Cookie{Name: cookieName, Value: value, Path: "/api/", HttpOnly: true, Secure: r.TLS != nil || c.SecureCookie, SameSite: http.SameSiteStrictMode, MaxAge: age}
}
func (c Console) login(w http.ResponseWriter, r *http.Request) {
	var creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !readJSON(w, r, &creds) {
		return
	}
	p, key, err := c.Identity.passwordLogin(creds.Username, creds.Password, true)
	if err != nil {
		fail(w, 429, err.Error())
		return
	}
	if key == "" {
		fail(w, 401, "账号或密码错误")
		return
	}
	http.SetCookie(w, c.cookie(r, key, int(sessionLifetime.Seconds())))
	respond(w, 200, p)
}
func (c Console) logout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(cookieName); err == nil {
		c.Identity.mu.Lock()
		delete(c.Identity.sessions, cookie.Value)
		c.Identity.mu.Unlock()
	}
	http.SetCookie(w, c.cookie(r, "", -1))
	respond(w, 200, map[string]bool{"ok": true})
}
func (c Console) require(permission string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p principal
		cookie, err := r.Cookie(cookieName)
		if err == nil {
			id := c.Identity
			id.mu.RLock()
			s, ok := id.sessions[cookie.Value]
			if ok && time.Now().Before(s.expires) {
				if user, valid := id.user(s.name); valid {
					p = user
				}
			}
			id.mu.RUnlock()
		} else if name, password, ok := r.BasicAuth(); ok && r.URL.Path != "/api/session" && r.Header.Get("X-Gateway-Console") == "" {
			p, _, err = c.Identity.passwordLogin(name, password, false)
			if errors.Is(err, errLoginBusy) {
				fail(w, 429, err.Error())
				return
			}
		}
		if p.Name == "" {
			fail(w, 401, "请登录网关运维台")
			return
		}
		if permission != "" && !p.can(permission) {
			fail(w, 403, "当前账号缺少操作权限")
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, p)))
	}
}
func (c Console) accessList(w http.ResponseWriter, r *http.Request) {
	id := c.Identity
	id.mu.RLock()
	defer id.mu.RUnlock()
	type row struct {
		Name     string `json:"name"`
		Role     string `json:"role"`
		Disabled bool   `json:"disabled"`
	}
	users := make([]row, 0, len(id.data.Users))
	for name, u := range id.data.Users {
		users = append(users, row{name, u.Role, u.Disabled})
	}
	slices.SortFunc(users, func(a, b row) int { return strings.Compare(a.Name, b.Name) })
	respond(w, 200, map[string]any{"users": users, "roles": id.data.Roles, "revision": id.data.Revision, "builtin": []string{"管理员", "运维", "只读"}, "permissions": grants})
}
func (c Console) accessUpdate(w http.ResponseWriter, r *http.Request) {
	var cmd accessChange
	if !readJSON(w, r, &cmd) {
		return
	}
	if code, err := c.Identity.changeAccess(current(r).Name, cmd); err != nil {
		fail(w, code, err.Error())
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}
