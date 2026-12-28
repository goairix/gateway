package config

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// RequiresScheme reports whether the route or any subpath uses an authentication handler.
func (a *RouteAuthConfig) RequiresScheme() bool {
	return a != nil && (a.defaultMode() != "none" || slices.ContainsFunc(a.Rules, func(rule AuthRuleConfig) bool {
		return normalizeMode(rule.Mode) != "none"
	}))
}

// Usable reports whether this scheme can be evaluated by the gateway's authentication middleware.
func (s AuthSchemeConfig) Usable() bool {
	switch s.Type {
	case "jwt":
		j := s.JWT
		if j == nil || (j.Header != "" && !httpguts.ValidHeaderFieldName(j.Header)) || len(j.Algorithms) == 0 {
			return false
		}
		hasHMAC := strings.TrimSpace(j.Secret) != ""
		hasAsymmetric := strings.TrimSpace(j.PublicKeyPEM) != "" || strings.TrimSpace(j.PublicKeyFile) != ""
		if strings.TrimSpace(j.JWKSURL) != "" {
			u, err := url.Parse(j.JWKSURL)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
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
		u, err := url.Parse(s.OAuth2.IntrospectEndpoint)
		return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != ""
	default:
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
			case "header", "claim":
				if strings.TrimSpace(limit.KeyName) == "" {
					return fmt.Errorf("routes[%d].middleware.rate_limit.key_name: key_by=%s 时必须指定 key_name", i, limit.KeyBy)
				}
			default:
				return fmt.Errorf("routes[%d].middleware.rate_limit.key_by: 无效的限流维度 %q（仅支持 ip/header/claim）", i, limit.KeyBy)
			}
		}
		if conc := route.Middleware.Concurrency; conc != nil && conc.Enabled && conc.MaxConcurrent <= 0 {
			return fmt.Errorf("routes[%d].middleware.concurrency.max_concurrent: 必须大于 0", i)
		}
		if rw := route.Middleware.Rewrite; rw != nil && rw.PathRegex != "" {
			if _, err := regexp.Compile(rw.PathRegex); err != nil {
				return fmt.Errorf("routes[%d].middleware.rewrite.path_regex: 正则表达式无效: %w", i, err)
			}
		}
		if m := route.Mirror; m != nil && m.Ratio > 0 {
			if strings.TrimSpace(m.Service) == "" {
				return fmt.Errorf("routes[%d].mirror.service: 启用流量镜像时目标服务不能为空", i)
			}
			if m.Ratio > 1 {
				return fmt.Errorf("routes[%d].mirror.ratio: 采样比例必须在 (0, 1] 之间", i)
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
			if cfg.RequestSign.Enabled && strings.TrimSpace(cfg.RequestSign.Secret) == "" {
				return fmt.Errorf("routes[%d].middleware.request_sign: 全局 request_sign.secret 不能为空", i)
			}
		}
	}
	return nil
}
