package auth

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/goairix/gateway/internal/config"
	"github.com/golang-jwt/jwt/v5"
)

func init() {
	Register("jwt", jwtDriver{})
}

type jwtDriver struct{}

func (jwtDriver) Validate(scheme config.AuthSchemeConfig) error {
	scheme.Type = "jwt"
	if !scheme.Usable() {
		return errors.New("JWT 认证配置不完整或无效")
	}
	return nil
}

func (jwtDriver) Build(scheme config.AuthSchemeConfig) (Authenticator, error) {
	cfg := scheme.JWT
	if cfg == nil || len(cfg.Algorithms) == 0 {
		return nil, errors.New("JWT 认证配置不完整")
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
			return nil, fmt.Errorf("不支持的 JWT 签名算法: %s", alg)
		}
	}

	if needsSymmetric && cfg.Secret == "" {
		return nil, errors.New("JWT HMAC 认证缺少 secret")
	}

	var staticPubKey any
	var jwksStore *jwksKeyStore
	if needsAsymmetric {
		if cfg.PublicKeyPEM != "" || cfg.PublicKeyFile != "" {
			pub, err := loadStaticPublicKey(cfg.PublicKeyPEM, cfg.PublicKeyFile)
			if err != nil {
				return nil, fmt.Errorf("JWT 公钥加载失败: %w", err)
			}
			staticPubKey = pub
		}
		if cfg.JWKSURL != "" {
			jwksStore = newJWKSKeyStore(cfg.JWKSURL, cfg.JWKSCacheTTL)
		}
		if staticPubKey == nil && jwksStore == nil {
			return nil, errors.New("JWT 非对称认证缺少公钥或 JWKS 配置")
		}
	}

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

	return &jwtAuthenticator{
		headerName:      headerName,
		secret:          []byte(cfg.Secret),
		allowedAlgs:     allowedAlgs,
		staticPubKey:    staticPubKey,
		jwksStore:       jwksStore,
		parserOpts:      parserOpts,
		claimsToHeaders: cfg.ClaimsToHeaders,
		managedHeaders:  collectMappedHeaders(cfg.ClaimsToHeaders),
	}, nil
}

type jwtAuthenticator struct {
	headerName      string
	secret          []byte
	allowedAlgs     map[string]struct{}
	staticPubKey    any
	jwksStore       *jwksKeyStore
	parserOpts      []jwt.ParserOption
	claimsToHeaders map[string]string
	managedHeaders  []string
}

func (a *jwtAuthenticator) ManagedHeaders() []string { return a.managedHeaders }

func (a *jwtAuthenticator) BypassCacheHeaders() []string {
	out := make([]string, 0, 1+len(a.managedHeaders))
	out = append(out, a.headerName)
	out = append(out, a.managedHeaders...)
	return out
}

func (a *jwtAuthenticator) Close() error {
	a.jwksStore.Close()
	return nil
}

func (a *jwtAuthenticator) Authenticate(r *http.Request) (*Identity, error) {
	authHeader := r.Header.Get(a.headerName)
	if authHeader == "" {
		return nil, nil
	}

	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")
	if tokenStr == authHeader || tokenStr == "" {
		return nil, &StatusError{Code: http.StatusUnauthorized, Message: "认证格式错误"}
	}

	token, err := jwt.Parse(tokenStr, func(token *jwt.Token) (any, error) {
		alg := token.Method.Alg()
		if _, ok := a.allowedAlgs[alg]; !ok {
			return nil, fmt.Errorf("不支持的签名算法: %s", alg)
		}
		switch alg {
		case "HS256", "HS384", "HS512":
			return a.secret, nil
		case "RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "EdDSA":
			if a.jwksStore != nil {
				kid, _ := token.Header["kid"].(string)
				if key, err := a.jwksStore.Lookup(r.Context(), kid, alg); err == nil {
					return key, nil
				} else if a.staticPubKey == nil {
					return nil, err
				}
			}
			if a.staticPubKey != nil && keyMatchesAlgorithm(a.staticPubKey, alg) {
				return a.staticPubKey, nil
			}
			return nil, fmt.Errorf("公钥类型与算法 %s 不匹配", alg)
		default:
			return nil, fmt.Errorf("不支持的密钥类型: %s", alg)
		}
	}, a.parserOpts...)
	if err != nil || !token.Valid {
		return nil, ErrUnauthorized
	}

	if claims, ok := token.Claims.(jwt.MapClaims); ok {
		return BuildIdentityFromClaims(claims, a.claimsToHeaders), nil
	}
	return &Identity{}, nil
}
