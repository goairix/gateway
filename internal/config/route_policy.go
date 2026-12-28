package config

import (
	"fmt"
	"net"
	"net/url"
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
		if j == nil || j.Secret == "" || !httpguts.ValidHeaderFieldName(j.Header) || len(j.Algorithms) == 0 {
			return false
		}
		for _, alg := range j.Algorithms {
			switch alg {
			case "HS256", "HS384", "HS512":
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
