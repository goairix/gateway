package config

import (
	"fmt"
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
		return s.APIKey != nil && (httpguts.ValidHeaderFieldName(s.APIKey.Header) || strings.TrimSpace(s.APIKey.Query) != "")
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

func (cfg *Config) validateRoutePolicies() error {
	for i, route := range cfg.Routes {
		if limit := route.Middleware.RateLimit; limit != nil && limit.Enabled && cfg.RateLimit.Storage == "redis" {
			return fmt.Errorf("routes[%d].middleware.rate_limit: Redis 限流存储尚未实现", i)
		}
		if a := route.Middleware.Auth; a.RequiresScheme() && (a.Scheme == "" || !cfg.AuthSchemes[a.Scheme].Usable()) {
			return fmt.Errorf("routes[%d].middleware.auth.scheme: 认证方案不存在或不可用", i)
		}
	}
	return nil
}
