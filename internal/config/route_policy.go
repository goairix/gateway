package config

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"golang.org/x/net/http/httpguts"
)

type authValidatorEntry struct {
	validate       func(AuthSchemeConfig) bool
	supportsClaims bool
}

var (
	authValidatorMu sync.RWMutex
	authValidators  = make(map[string]authValidatorEntry)
)

// RegisterAuthValidator 注册自定义认证方案类型的配置校验函数（由 internal/auth.Register 自动调用）。
func RegisterAuthValidator(schemeType string, validate func(AuthSchemeConfig) bool, supportsClaims ...bool) {
	key := strings.ToLower(strings.TrimSpace(schemeType))
	if key == "" || validate == nil {
		return
	}
	claims := true
	if len(supportsClaims) > 0 {
		claims = supportsClaims[0]
	}
	authValidatorMu.Lock()
	authValidators[key] = authValidatorEntry{validate: validate, supportsClaims: claims}
	authValidatorMu.Unlock()
}

// SupportsAuthClaims 判断指定认证类型是否产生可信 Claims（供 key_by=claim 限流校验）。
func SupportsAuthClaims(schemeType string) bool {
	key := strings.ToLower(strings.TrimSpace(schemeType))
	switch key {
	case "jwt", "oauth2":
		return true
	case "api_key":
		return false
	default:
		authValidatorMu.RLock()
		entry, ok := authValidators[key]
		authValidatorMu.RUnlock()
		return ok && entry.supportsClaims
	}
}

// RequiresScheme reports whether the route or any subpath uses an authentication handler.
func (a *RouteAuthConfig) RequiresScheme() bool {
	return a != nil && (a.defaultMode() != "none" || slices.ContainsFunc(a.Rules, func(rule AuthRuleConfig) bool {
		return normalizeMode(rule.Mode) != "none"
	}))
}

func isValidPublicKeyPEM(raw string) bool {
	block, _ := pem.Decode([]byte(raw))
	if block == nil {
		return false
	}
	if pub, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		switch pub.(type) {
		case *rsa.PublicKey, *ecdsa.PublicKey, ed25519.PublicKey:
			return true
		default:
			return false
		}
	}
	if _, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return true
	}
	if _, err := x509.ParseCertificate(block.Bytes); err == nil {
		return true
	}
	return false
}

// Usable reports whether this scheme can be evaluated by the gateway's authentication middleware.
func (s AuthSchemeConfig) Usable() bool {
	switch strings.ToLower(strings.TrimSpace(s.Type)) {
	case "jwt":
		j := s.JWT
		if j == nil || (j.Header != "" && !httpguts.ValidHeaderFieldName(j.Header)) || len(j.Algorithms) == 0 {
			return false
		}
		for _, hdr := range j.ClaimsToHeaders {
			if !httpguts.ValidHeaderFieldName(hdr) {
				return false
			}
		}
		hasHMAC := strings.TrimSpace(j.Secret) != ""
		hasAsymmetric := false
		if strings.TrimSpace(j.PublicKeyPEM) != "" {
			if !isValidPublicKeyPEM(j.PublicKeyPEM) {
				return false
			}
			hasAsymmetric = true
		}
		if strings.TrimSpace(j.PublicKeyFile) != "" {
			hasAsymmetric = true
		}
		if strings.TrimSpace(j.JWKSURL) != "" {
			u, err := url.Parse(j.JWKSURL)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
				return false
			}
			hasAsymmetric = true
		}
		for _, alg := range j.Algorithms {
			switch alg {
			case "HS256", "HS384", "HS512":
				if !hasHMAC {
					return false
				}
			case "RS256", "RS384", "RS512", "ES256", "ES384", "ES512", "EdDSA":
				if !hasAsymmetric {
					return false
				}
			default:
				return false
			}
		}
		return true
	case "api_key":
		if s.APIKey == nil {
			return false
		}
		hasLocator := httpguts.ValidHeaderFieldName(s.APIKey.Header) || strings.TrimSpace(s.APIKey.Query) != ""
		hasKey := slices.ContainsFunc(s.APIKey.Keys, func(k string) bool { return strings.TrimSpace(k) != "" })
		return hasLocator && hasKey
	case "oauth2":
		if s.OAuth2 == nil {
			return false
		}
		for _, hdr := range s.OAuth2.ClaimsToHeaders {
			if !httpguts.ValidHeaderFieldName(hdr) {
				return false
			}
		}
		u, err := url.Parse(s.OAuth2.IntrospectEndpoint)
		return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != ""
	default:
		key := strings.ToLower(strings.TrimSpace(s.Type))
		authValidatorMu.RLock()
		entry, ok := authValidators[key]
		authValidatorMu.RUnlock()
		if ok && entry.validate != nil {
			return entry.validate(s)
		}
		return false
	}
}

func validateIPFilterConfig(field string, cfg IPFilterConfig) error {
	if len(cfg.List) == 0 {
		return nil
	}
	if cfg.Mode != "whitelist" && cfg.Mode != "blacklist" {
		return fmt.Errorf("%s.mode: 无效的 IP 过滤模式 %q（仅支持 whitelist/blacklist）", field, cfg.Mode)
	}
	for _, entry := range cfg.List {
		if _, _, err := net.ParseCIDR(entry); err == nil {
			continue
		}
		if net.ParseIP(entry) != nil {
			continue
		}
		return fmt.Errorf("%s.list: 无效的 IP 或 CIDR %q", field, entry)
	}
	return nil
}

func (cfg *Config) validateRoutePolicies() error {
	if err := validateIPFilterConfig("ip_filter", cfg.IPFilter); err != nil {
		return err
	}
	if cfg.RequestSign.Enabled && strings.TrimSpace(cfg.RequestSign.Secret) == "" {
		return fmt.Errorf("request_sign.secret: 启用请求签名时 secret 不能为空")
	}
	if sr := cfg.Telemetry.Sampler.Ratio; math.IsNaN(sr) || math.IsInf(sr, 0) || sr < 0 || sr > 1 {
		return fmt.Errorf("telemetry.sampler.ratio: 采样比例必须在 [0, 1] 之间")
	}
	for i, route := range cfg.Routes {
		if limit := route.Middleware.RateLimit; limit != nil && limit.Enabled {
			if cfg.RateLimit.Storage == "redis" {
				return fmt.Errorf("routes[%d].middleware.rate_limit: Redis 限流存储尚未实现", i)
			}
			if limit.QPS <= 0 {
				return fmt.Errorf("routes[%d].middleware.rate_limit.qps: 必须大于 0", i)
			}
			switch strings.ToLower(strings.TrimSpace(limit.KeyBy)) {
			case "", "ip":
			case "header":
				if strings.TrimSpace(limit.KeyName) == "" || !httpguts.ValidHeaderFieldName(strings.TrimSpace(limit.KeyName)) {
					return fmt.Errorf("routes[%d].middleware.rate_limit.key_name: key_by=header 时必须指定合法请求头名", i)
				}
			case "claim":
				keyName := strings.TrimSpace(limit.KeyName)
				if keyName == "" {
					return fmt.Errorf("routes[%d].middleware.rate_limit.key_name: key_by=claim 时必须指定 key_name", i)
				}
				if route.Middleware.Auth == nil || !route.Middleware.Auth.RequiresScheme() {
					return fmt.Errorf("routes[%d].middleware.rate_limit: key_by=claim 需要路由启用支持 Claims 的认证方案", i)
				}
				scheme, ok := cfg.AuthSchemes[route.Middleware.Auth.Scheme]
				if !ok || !SupportsAuthClaims(scheme.Type) {
					return fmt.Errorf("routes[%d].middleware.rate_limit: key_by=claim 需要路由配置支持 Claims 的认证方案", i)
				}
			default:
				return fmt.Errorf("routes[%d].middleware.rate_limit.key_by: 无效的限流维度 %q（仅支持 ip/header/claim）", i, limit.KeyBy)
			}
		}
		if conc := route.Middleware.Concurrency; conc != nil && conc.Enabled && conc.MaxConcurrent <= 0 {
			return fmt.Errorf("routes[%d].middleware.concurrency.max_concurrent: 必须大于 0", i)
		}
		if comp := route.Middleware.Compression; comp != nil && comp.Enabled {
			if comp.MinLength < 0 {
				return fmt.Errorf("routes[%d].middleware.compression.min_length: 不能为负", i)
			}
			if comp.Level < -1 || comp.Level > 9 {
				return fmt.Errorf("routes[%d].middleware.compression.level: 必须在 -1..9 之间", i)
			}
		}
		if cache := route.Middleware.Cache; cache != nil && cache.Enabled {
			if route.Type == "websocket" || route.Type == "sse" {
				return fmt.Errorf("routes[%d].middleware.cache: 不支持在 websocket/sse 路由上启用响应缓存", i)
			}
			if cache.TTL < 0 || cache.MaxEntries < 0 || cache.MaxBodySize < 0 {
				return fmt.Errorf("routes[%d].middleware.cache: ttl/max_entries/max_body_size 不能为负", i)
			}
			for _, vh := range cache.VaryHeaders {
				if !httpguts.ValidHeaderFieldName(strings.TrimSpace(vh)) {
					return fmt.Errorf("routes[%d].middleware.cache.vary_headers: 无效的请求头名 %q", i, vh)
				}
			}
		}
		if rw := route.Middleware.Rewrite; rw != nil {
			if rw.PathRegex != "" {
				if _, err := regexp.Compile(rw.PathRegex); err != nil {
					return fmt.Errorf("routes[%d].middleware.rewrite.path_regex: 正则表达式无效: %w", i, err)
				}
			}
			if err := validateHeaderMaps(fmt.Sprintf("routes[%d].middleware.rewrite", i), rw); err != nil {
				return err
			}
		}
		if m := route.Mirror; m != nil {
			if math.IsNaN(m.Ratio) || math.IsInf(m.Ratio, 0) || m.Ratio < 0 || m.Ratio > 1 {
				return fmt.Errorf("routes[%d].mirror.ratio: 采样比例必须在 [0, 1] 之间", i)
			}
			if m.Timeout < 0 || m.MaxConcurrent < 0 || m.MaxBodySize < 0 {
				return fmt.Errorf("routes[%d].mirror: timeout/max_concurrent/max_body_size 不能为负", i)
			}
			if m.Ratio > 0 && strings.TrimSpace(m.Service) == "" {
				return fmt.Errorf("routes[%d].mirror.service: 启用流量镜像时目标服务不能为空", i)
			}
		}
		if route.Retry.Count < 0 {
			return fmt.Errorf("routes[%d].retry.count: 不能为负", i)
		}
		for _, cond := range route.Retry.Conditions {
			switch cond {
			case "5xx", "timeout", "connect_error":
			default:
				return fmt.Errorf("routes[%d].retry.conditions: 不支持的重试条件 %q", i, cond)
			}
		}
		if cb := route.CircuitBreaker; cb != nil {
			if cb.Threshold < 0 || cb.Timeout < 0 {
				return fmt.Errorf("routes[%d].circuit_breaker: threshold/timeout 不能为负", i)
			}
		}
		if route.SlowStart < 0 {
			return fmt.Errorf("routes[%d].slow_start: 慢启动时长不能为负", i)
		}
		if a := route.Middleware.Auth; a.RequiresScheme() && (a.Scheme == "" || !cfg.AuthSchemes[a.Scheme].Usable()) {
			return fmt.Errorf("routes[%d].middleware.auth.scheme: 认证方案不存在或不可用", i)
		}
		if route.Middleware.IPFilter != nil {
			if err := validateIPFilterConfig(fmt.Sprintf("routes[%d].middleware.ip_filter", i), *route.Middleware.IPFilter); err != nil {
				return err
			}
		}
		if route.Middleware.RequestSign != nil && route.Middleware.RequestSign.Enabled {
			if strings.TrimSpace(cfg.RequestSign.Secret) == "" {
				return fmt.Errorf("routes[%d].middleware.request_sign: 启用路由请求签名时全局 request_sign.secret 不能为空", i)
			}
		}
	}
	return nil
}

func validateHeaderMaps(field string, rw *RouteRewriteConfig) error {
	for k, v := range rw.AddHeaders {
		if !httpguts.ValidHeaderFieldName(k) || !httpguts.ValidHeaderFieldValue(v) {
			return fmt.Errorf("%s.add_headers: 无效的请求头 %q", field, k)
		}
	}
	for _, k := range rw.RemoveHeaders {
		if !httpguts.ValidHeaderFieldName(k) {
			return fmt.Errorf("%s.remove_headers: 无效的请求头 %q", field, k)
		}
	}
	for k, v := range rw.AddResponseHeaders {
		if !httpguts.ValidHeaderFieldName(k) || !httpguts.ValidHeaderFieldValue(v) {
			return fmt.Errorf("%s.add_response_headers: 无效的响应头 %q", field, k)
		}
	}
	for _, k := range rw.RemoveResponseHeaders {
		if !httpguts.ValidHeaderFieldName(k) {
			return fmt.Errorf("%s.remove_response_headers: 无效的响应头 %q", field, k)
		}
	}
	return nil
}
