package middleware

import (
	"net/http"
	"strings"
)

// SanitizeHopByHop 在鉴权和请求改写之前清理客户端在 Connection 头中声明的逐跳头，
// 防止恶意客户端通过 `Connection: X-User-Id` 让后续反向代理把网关注入的可信身份头剥离。
// 若客户端请求 WebSocket 升级，保留合法的 `Connection: Upgrade` 与 `Upgrade` 头供下游协议判断。
func SanitizeHopByHop() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			connVals := r.Header.Values("Connection")
			if len(connVals) > 0 {
				keepUpgrade := false
				for _, v := range connVals {
					for _, rawToken := range strings.Split(v, ",") {
						token := strings.TrimSpace(rawToken)
						if token == "" {
							continue
						}
						if strings.EqualFold(token, "upgrade") {
							keepUpgrade = true
							continue
						}
						// 保留 X-Forwarded-For 供可信代理模式下的 ClientIPExtractor 读取；
						// 外发反向代理（SetXForwarded / filterWebSocketHeaders / sanitizeMirrorHeaders）会负责重写发往上游的 X-Forwarded-*。
						if strings.EqualFold(token, "x-forwarded-for") {
							continue
						}
						r.Header.Del(token)
					}
				}
				if keepUpgrade {
					r.Header.Set("Connection", "Upgrade")
				} else {
					r.Header.Del("Connection")
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
