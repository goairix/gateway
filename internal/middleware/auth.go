package middleware

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/textproto"

	"github.com/goairix/gateway/internal/auth"
	"github.com/goairix/gateway/internal/config"
	"golang.org/x/net/http/httpguts"
)

type verifiedIdentityKey struct{}

// VerifiedIdentity 从已通过 Auth 中间件验证的请求上下文中获取完整可信身份。
func VerifiedIdentity(ctx context.Context) (*auth.Identity, bool) {
	id, ok := ctx.Value(verifiedIdentityKey{}).(*auth.Identity)
	return id, ok && id != nil
}

// VerifiedClaim 从已通过 Auth 中间件验证的请求上下文中读取可信 Claim（支持按原始 claim 名或映射后的 header 名查找）。
// 仅信任网关验证后写入上下文的值，防止客户端伪造请求头绕过 claim 维度限流。
func VerifiedClaim(ctx context.Context, name string) (string, bool) {
	id, ok := VerifiedIdentity(ctx)
	if !ok || len(id.Claims) == 0 {
		return "", false
	}
	if v, exists := id.Claims[name]; exists && v != "" {
		return v, true
	}
	if v, exists := id.Claims[textproto.CanonicalMIMEHeaderKey(name)]; exists && v != "" {
		return v, true
	}
	return "", false
}

// NewAuth 根据认证方案配置构建认证中间件（自动通过 internal/auth 注册表解析内置与自定义驱动）。
func NewAuth(scheme config.AuthSchemeConfig, authCfg config.RouteAuthConfig, routePrefix string) Middleware {
	authenticator, err := auth.Build(scheme)
	if err != nil {
		slog.Error("构建认证器失败", "type", scheme.Type, "error", err)
		return failClosedAuth("认证服务配置错误")
	}
	return NewAuthWithAuthenticator(authenticator, authCfg, routePrefix)
}

// NewAuthWithAuthenticator 使用已构建的 auth.Authenticator 组装认证中间件（便于多路由共享同一认证器与连接池）。
//
// 公共安全不变量由本中间件统一兜底，所有内置与自定义认证驱动均自动受保护：
//  1. 入口无条件清除所有 ManagedHeaders()，无论路由子路径模式是 none / optional / required；
//  2. 统一处理子路径模式解析（required / optional / none）；
//  3. 统一校验并写入 Identity.Headers，同时将 Identity 写入 Context 供 key_by=claim 限流读取；
//  4. 统一错误码与自定义 StatusError 响应输出。
func NewAuthWithAuthenticator(authenticator auth.Authenticator, authCfg config.RouteAuthConfig, routePrefix string) Middleware {
	if authenticator == nil {
		return failClosedAuth("认证器未初始化")
	}
	managedHeaders := authenticator.ManagedHeaders()

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 安全防护：无论 mode 是 none / optional / required，先无条件清除所有将由网关注入的身份头，
			// 防止客户端伪造 X-User-Id / X-Role 等可信头透传至上游。
			for _, headerKey := range managedHeaders {
				r.Header.Del(headerKey)
			}

			mode := authCfg.ResolveMode(r.URL.Path, routePrefix)
			if mode == "none" {
				next.ServeHTTP(w, r)
				return
			}

			identity, err := authenticator.Authenticate(r)
			if err != nil {
				writeAuthError(w, err)
				return
			}
			if identity == nil {
				if mode == "optional" {
					next.ServeHTTP(w, r)
					return
				}
				http.Error(w, "缺少认证信息", http.StatusUnauthorized)
				return
			}

			r = applyIdentity(r, identity)
			next.ServeHTTP(w, r)
		})
	}
}

func applyIdentity(r *http.Request, id *auth.Identity) *http.Request {
	if id == nil {
		return r
	}
	for k, v := range id.Headers {
		if httpguts.ValidHeaderFieldName(k) && httpguts.ValidHeaderFieldValue(v) {
			r.Header.Set(k, v)
		}
	}
	return r.WithContext(context.WithValue(r.Context(), verifiedIdentityKey{}, id))
}

func writeAuthError(w http.ResponseWriter, err error) {
	var statusErr *auth.StatusError
	if errors.As(err, &statusErr) && statusErr.Code > 0 {
		if len(statusErr.Body) > 0 {
			ct := statusErr.ContentType
			if ct == "" {
				ct = "application/json; charset=utf-8"
			}
			w.Header().Set("Content-Type", ct)
			w.WriteHeader(statusErr.Code)
			_, _ = w.Write(statusErr.Body)
			return
		}
		http.Error(w, statusErr.Error(), statusErr.Code)
		return
	}
	switch {
	case errors.Is(err, auth.ErrForbidden):
		http.Error(w, "无权访问", http.StatusForbidden)
	case errors.Is(err, auth.ErrUnavailable):
		http.Error(w, "认证服务不可用", http.StatusServiceUnavailable)
	default:
		http.Error(w, "认证失败", http.StatusUnauthorized)
	}
}

func failClosedAuth(msg string) Middleware {
	return func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, msg, http.StatusInternalServerError)
		})
	}
}

func newJWTAuth(cfg *config.JWTConfig, optional bool) Middleware {
	mode := "required"
	if optional {
		mode = "optional"
	}
	return NewAuth(config.AuthSchemeConfig{Type: "jwt", JWT: cfg}, config.RouteAuthConfig{Mode: mode}, "")
}

func newAPIKeyAuth(cfg *config.APIKeyConfig, optional bool) Middleware {
	mode := "required"
	if optional {
		mode = "optional"
	}
	return NewAuth(config.AuthSchemeConfig{Type: "api_key", APIKey: cfg}, config.RouteAuthConfig{Mode: mode}, "")
}

func newOAuth2Auth(cfg *config.OAuth2Config, optional bool) Middleware {
	mode := "required"
	if optional {
		mode = "optional"
	}
	return NewAuth(config.AuthSchemeConfig{Type: "oauth2", OAuth2: cfg}, config.RouteAuthConfig{Mode: mode}, "")
}
