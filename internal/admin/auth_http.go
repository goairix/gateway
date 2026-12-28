package admin

import (
	"net/http"
	"time"
)

func (c Console) session(w http.ResponseWriter, r *http.Request) {
	respond(w, 200, map[string]string{"name": c.Identity.name})
}

const cookieName = "gateway_admin_session"
const sessionLifetime = 8 * time.Hour

func (c Console) cookie(r *http.Request, value string, age int) *http.Cookie {
	return &http.Cookie{Name: cookieName, Value: value, Path: "/api/", HttpOnly: true, Secure: r.TLS != nil || c.SecureCookie, SameSite: http.SameSiteStrictMode, MaxAge: age}
}
func (c Console) login(w http.ResponseWriter, r *http.Request) {
	var creds credentials
	if !readJSON(w, r, &creds) {
		return
	}
	ok, err := c.Identity.verifyForIP(r.RemoteAddr, creds.Username, creds.Password)
	if err != nil {
		fail(w, 429, err.Error())
		return
	}
	if !ok {
		fail(w, 401, "账号或密码错误")
		return
	}
	http.SetCookie(w, c.cookie(r, c.Identity.newSession(), int(sessionLifetime.Seconds())))
	c.session(w, r)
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
func (c Console) require(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var valid bool
		cookie, err := r.Cookie(cookieName)
		if err == nil {
			c.Identity.mu.Lock()
			valid = time.Now().Before(c.Identity.sessions[cookie.Value])
			c.Identity.mu.Unlock()
		} else if name, pass, ok := r.BasicAuth(); ok && r.URL.Path != "/api/session" && r.Header.Get("X-Gateway-Console") == "" {
			valid, err = c.Identity.verifyForIP(r.RemoteAddr, name, pass)
			if err != nil {
				fail(w, 429, err.Error())
				return
			}
		}
		if !valid {
			fail(w, 401, "请登录网关运维台")
			return
		}
		next(w, r)
	}
}
