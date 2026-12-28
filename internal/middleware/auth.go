package middleware

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/net/http/httpguts"
)

const maxIntrospectResponseBytes = 1 << 20 // 1 MiB

type verifiedClaimsKey struct{}

// VerifiedClaim 从已通过 Auth 中间件验证的请求上下文中读取可信 Claim（支持按原始 claim 名或映射后的 header 名查找）。
// 仅信任网关验证后写入上下文的值，防止客户端伪造请求头绕过 claim 维度限流。
func VerifiedClaim(ctx context.Context, name string) (string, bool) {
	claims, ok := ctx.Value(verifiedClaimsKey{}).(map[string]string)
	if !ok || len(claims) == 0 {
		return "", false
	}
	if v, exists := claims[name]; exists && v != "" {
		return v, true
	}
	if v, exists := claims[textproto.CanonicalMIMEHeaderKey(name)]; exists && v != "" {
		return v, true
	}
	return "", false
}

type authVerifier func(w http.ResponseWriter, r *http.Request, optional bool, next http.Handler)

// NewAuth 创建认证中间件。
// 根据路由前缀和子路径规则动态决定鉴权模式（required/optional/none），
// 并在入口无条件清除客户端伪造的 ClaimsToHeaders 目标头；每个路由仅构建一份校验器（共享 JWKS 缓存与连接池）。
func NewAuth(scheme config.AuthSchemeConfig, authCfg config.RouteAuthConfig, routePrefix string) Middleware {
	claimsHeaders := collectClaimsHeaders(scheme)
	verify := buildSchemeVerifier(scheme)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 安全防护：无论 mode 是 none / optional / required，先无条件清除所有将由网关注入的身份头，
			// 防止客户端伪造 X-User-Id / X-Role 等可信头透传至上游。
			for _, headerKey := range claimsHeaders {
				r.Header.Del(headerKey)
			}

			mode := authCfg.ResolveMode(r.URL.Path, routePrefix)
			switch mode {
			case "none":
				next.ServeHTTP(w, r)
			case "optional":
				verify(w, r, true, next)
			default:
				verify(w, r, false, next)
			}
		})
	}
}

func collectClaimsHeaders(scheme config.AuthSchemeConfig) []string {
	var m map[string]string
	switch scheme.Type {
	case "jwt":
		if scheme.JWT != nil {
			m = scheme.JWT.ClaimsToHeaders
		}
	case "oauth2":
		if scheme.OAuth2 != nil {
			m = scheme.OAuth2.ClaimsToHeaders
		}
	}
	if len(m) == 0 {
		return nil
	}
	headers := make([]string, 0, len(m))
	for _, h := range m {
		if h != "" {
			headers = append(headers, h)
		}
	}
	return headers
}

func buildSchemeVerifier(scheme config.AuthSchemeConfig) authVerifier {
	switch scheme.Type {
	case "jwt":
		return newJWTVerifier(scheme.JWT)
	case "api_key":
		return newAPIKeyVerifier(scheme.APIKey)
	case "oauth2":
		return newOAuth2Verifier(scheme.OAuth2)
	default:
		return failClosedVerifier("无效的认证方案配置")
	}
}

func wrapVerifier(v authVerifier, optional bool) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v(w, r, optional, next)
		})
	}
}

func newJWTAuth(cfg *config.JWTConfig, optional bool) Middleware {
	return wrapVerifier(newJWTVerifier(cfg), optional)
}

func newAPIKeyAuth(cfg *config.APIKeyConfig, optional bool) Middleware {
	return wrapVerifier(newAPIKeyVerifier(cfg), optional)
}

func newOAuth2Auth(cfg *config.OAuth2Config, optional bool) Middleware {
	return wrapVerifier(newOAuth2Verifier(cfg), optional)
}

func failClosedVerifier(msg string) authVerifier {
	return func(w http.ResponseWriter, _ *http.Request, _ bool, _ http.Handler) {
		http.Error(w, msg, http.StatusInternalServerError)
	}
}

func formatClaimValue(val any) (string, bool) {
	if val == nil {
		return "", false
	}
	var s string
	switch v := val.(type) {
	case string:
		s = v
	case json.Number:
		s = v.String()
	case bool:
		s = strconv.FormatBool(v)
	case float64:
		if v == float64(int64(v)) {
			s = strconv.FormatInt(int64(v), 10)
		} else {
			s = strconv.FormatFloat(v, 'f', -1, 64)
		}
	default:
		s = fmt.Sprintf("%v", v)
	}
	if s == "" || !httpguts.ValidHeaderFieldValue(s) {
		return "", false
	}
	return s, true
}

func applyVerifiedClaims(r *http.Request, rawClaims map[string]any, mapping map[string]string) *http.Request {
	verified := make(map[string]string, len(mapping)*2)
	for claimKey, val := range rawClaims {
		if formatted, ok := formatClaimValue(val); ok {
			verified[claimKey] = formatted
		}
	}
	for claimKey, headerKey := range mapping {
		val, exists := rawClaims[claimKey]
		if !exists {
			continue
		}
		formatted, ok := formatClaimValue(val)
		if !ok {
			continue
		}
		r.Header.Set(headerKey, formatted)
		verified[textproto.CanonicalMIMEHeaderKey(headerKey)] = formatted
	}
	if len(verified) == 0 {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), verifiedClaimsKey{}, verified))
}

// newJWTVerifier 创建 JWT 校验器，支持对称（HS256/384/512）和非对称（RS256/384/512、ES256/384/512、EdDSA + PEM/JWKS）验签。
func newJWTVerifier(cfg *config.JWTConfig) authVerifier {
	if cfg == nil || len(cfg.Algorithms) == 0 {
		return failClosedVerifier("JWT 认证配置不完整")
	}

	allowedAlgs := make(map[string]struct{}, len(cfg.Algorithms))
	needsSymmetric := false
	needsAsymmetric := false
	for _, alg := range cfg.Algorithms {
		allowedAlgs[alg] = struct{}{}
		switch alg {
		case "HS256", "HS384", "HS512":
			needsSymmetric = true
		case "RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "EdDSA":
			needsAsymmetric = true
		default:
			return failClosedVerifier(fmt.Sprintf("不支持的 JWT 签名算法: %s", alg))
		}
	}

	if needsSymmetric && cfg.Secret == "" {
		return failClosedVerifier("JWT HMAC 认证缺少 secret")
	}

	var staticPubKey any
	var jwksStore *jwksKeyStore
	if needsAsymmetric {
		if cfg.PublicKeyPEM != "" || cfg.PublicKeyFile != "" {
			pub, err := loadStaticPublicKey(cfg.PublicKeyPEM, cfg.PublicKeyFile)
			if err != nil {
				return failClosedVerifier(fmt.Sprintf("JWT 公钥加载失败: %v", err))
			}
			staticPubKey = pub
		}
		if cfg.JWKSURL != "" {
			jwksStore = newJWKSKeyStore(cfg.JWKSURL, cfg.JWKSCacheTTL)
		}
		if staticPubKey == nil && jwksStore == nil {
			return failClosedVerifier("JWT 非对称认证缺少公钥或 JWKS 配置")
		}
	}

	secret := []byte(cfg.Secret)
	headerName := cfg.Header
	if headerName == "" {
		headerName = "Authorization"
	}

	parserOpts := []jwt.ParserOption{
		jwt.WithValidMethods(cfg.Algorithms),
		jwt.WithJSONNumber(),
	}
	if cfg.Issuer != "" {
		parserOpts = append(parserOpts, jwt.WithIssuer(cfg.Issuer))
	}
	if cfg.Audience != "" {
		parserOpts = append(parserOpts, jwt.WithAudience(cfg.Audience))
	}

	return func(w http.ResponseWriter, r *http.Request, optional bool, next http.Handler) {
		for _, headerKey := range cfg.ClaimsToHeaders {
			r.Header.Del(headerKey)
		}

		authHeader := r.Header.Get(headerName)
		if authHeader == "" {
			if optional {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "缺少认证信息", http.StatusUnauthorized)
			return
		}

		tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
		if tokenStr == authHeader || tokenStr == "" {
			http.Error(w, "认证格式错误", http.StatusUnauthorized)
			return
		}

		token, err := jwt.Parse(tokenStr, func(token *jwt.Token) (any, error) {
			alg := token.Method.Alg()
			if _, ok := allowedAlgs[alg]; !ok {
				return nil, fmt.Errorf("不支持的签名算法: %s", alg)
			}
			switch alg {
			case "HS256", "HS384", "HS512":
				return secret, nil
			case "RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "EdDSA":
				if jwksStore != nil {
					kid, _ := token.Header["kid"].(string)
					if key, err := jwksStore.Lookup(r.Context(), kid, alg); err == nil {
						return key, nil
					} else if staticPubKey == nil {
						return nil, err
					}
				}
				if staticPubKey != nil && keyMatchesAlgorithm(staticPubKey, alg) {
					return staticPubKey, nil
				}
				return nil, fmt.Errorf("公钥类型与算法 %s 不匹配", alg)
			default:
				return nil, fmt.Errorf("不支持的密钥类型: %s", alg)
			}
		}, parserOpts...)

		if err != nil || !token.Valid {
			http.Error(w, "认证失败", http.StatusUnauthorized)
			return
		}

		if claims, ok := token.Claims.(jwt.MapClaims); ok {
			r = applyVerifiedClaims(r, claims, cfg.ClaimsToHeaders)
		}

		next.ServeHTTP(w, r)
	}
}

// newAPIKeyVerifier 创建 API Key 校验器（常量时间密钥比对，未配置密钥时 fail-closed）
func newAPIKeyVerifier(cfg *config.APIKeyConfig) authVerifier {
	if cfg == nil {
		return failClosedVerifier("API Key 认证配置不完整")
	}
	validKeys := make([][]byte, 0, len(cfg.Keys))
	for _, k := range cfg.Keys {
		if k != "" {
			validKeys = append(validKeys, []byte(k))
		}
	}
	if len(validKeys) == 0 {
		return failClosedVerifier("API Key 认证未配置有效密钥")
	}

	return func(w http.ResponseWriter, r *http.Request, optional bool, next http.Handler) {
		var apiKey string
		if cfg.Header != "" {
			apiKey = r.Header.Get(cfg.Header)
		}
		if apiKey == "" && cfg.Query != "" {
			apiKey = r.URL.Query().Get(cfg.Query)
		}

		if apiKey == "" {
			if optional {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "缺少 API Key", http.StatusUnauthorized)
			return
		}

		candidate := []byte(apiKey)
		matched := false
		for _, k := range validKeys {
			if subtle.ConstantTimeCompare(candidate, k) == 1 {
				matched = true
			}
		}
		if !matched {
			http.Error(w, "无效的 API Key", http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r)
	}
}

// newOAuth2Verifier 创建 OAuth2 Token 内省校验器 (RFC 7662)
func newOAuth2Verifier(cfg *config.OAuth2Config) authVerifier {
	if cfg == nil || cfg.IntrospectEndpoint == "" {
		return failClosedVerifier("OAuth2 认证配置不完整")
	}

	var transport http.RoundTripper = http.DefaultTransport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.MaxIdleConnsPerHost = 32
		transport = cloned
	}
	httpClient := &http.Client{
		Timeout:       5 * time.Second,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	return func(w http.ResponseWriter, r *http.Request, optional bool, next http.Handler) {
		for _, headerKey := range cfg.ClaimsToHeaders {
			r.Header.Del(headerKey)
		}

		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			if optional {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "缺少认证信息", http.StatusUnauthorized)
			return
		}

		tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
		if tokenStr == authHeader || tokenStr == "" {
			http.Error(w, "认证格式错误", http.StatusUnauthorized)
			return
		}

		form := url.Values{"token": {tokenStr}}.Encode()
		introspectReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, cfg.IntrospectEndpoint, strings.NewReader(form))
		if err != nil {
			http.Error(w, "内部错误", http.StatusInternalServerError)
			return
		}
		introspectReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		introspectReq.SetBasicAuth(cfg.ClientID, cfg.ClientSecret)

		resp, err := httpClient.Do(introspectReq)
		if err != nil {
			http.Error(w, "认证服务不可用", http.StatusServiceUnavailable)
			return
		}
		defer func() {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}()

		if resp.StatusCode != http.StatusOK {
			http.Error(w, "认证服务响应异常", http.StatusServiceUnavailable)
			return
		}

		dec := json.NewDecoder(io.LimitReader(resp.Body, maxIntrospectResponseBytes))
		dec.UseNumber()
		var result map[string]any
		if err := dec.Decode(&result); err != nil {
			http.Error(w, "认证响应解析失败", http.StatusInternalServerError)
			return
		}

		active, _ := result["active"].(bool)
		if !active {
			http.Error(w, "Token 已失效", http.StatusUnauthorized)
			return
		}

		r = applyVerifiedClaims(r, result, cfg.ClaimsToHeaders)
		next.ServeHTTP(w, r)
	}
}
