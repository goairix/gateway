package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/viper"
)

// DecodeRoutes decodes route-only history using runtime defaults. Its caller resolves scheme references.
func DecodeRoutes(document []byte) ([]RouteConfig, error) {
	cfg, err := decodeDocument(document, false)
	if err != nil {
		return nil, err
	}
	return cfg.Routes, nil
}

// DecodeDocument decodes a merged gateway document using the runtime defaults and environment.
func DecodeDocument(document []byte) (*Config, error) {
	return decodeDocument(document, true)
}

func decodeDocument(document []byte, fullDocument bool) (*Config, error) {
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(bytes.NewReader(document)); err != nil {
		return nil, err
	}
	return decodeSettings(v, fullDocument)
}

func (s ServerConfig) EffectiveRoutePrefix() string {
	return strings.TrimRight(s.RoutePrefix, "/")
}

func RouteDigest(routes []RouteConfig) string {
	if routes == nil {
		routes = []RouteConfig{}
	}
	return stateDigest(routes)
}

// RouteStateDigest preserves existing node digests when no service overrides are active.
func RouteStateDigest(routes []RouteConfig, controls []ServiceControl) string {
	if len(controls) == 0 {
		return RouteDigest(routes)
	}
	return stateDigest(struct {
		Routes   string
		Controls []ServiceControl
	}{RouteDigest(routes), controls})
}

func stateDigest(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// RouteSummary contains the route fields that may be returned to the console.
// In particular, rewrite headers and authentication credentials are private.
type RouteSummary struct {
	CanaryServices          []string `json:"canary_services"`
	Name                    string   `json:"name"`
	Prefix                  string   `json:"prefix"`
	Hosts                   []string `json:"hosts,omitempty"`
	Methods                 []string `json:"methods,omitempty"`
	Service                 string   `json:"service"`
	Timeout                 string   `json:"timeout"`
	Auth                    string   `json:"auth"`
	Type                    string   `json:"type"`
	LoadBalancer            string   `json:"load_balancer"`
	SlowStart               string   `json:"slow_start,omitempty"`
	StripPrefix             bool     `json:"strip_prefix"`
	AuthScheme              string   `json:"auth_scheme"`
	AuthMode                string   `json:"auth_mode"`
	RateLimitQPS            int      `json:"rate_limit_qps,omitempty"`
	RateLimitKeyBy          string   `json:"rate_limit_key_by,omitempty"`
	MaxConcurrent           int      `json:"max_concurrent,omitempty"`
	MirrorService           string   `json:"mirror_service,omitempty"`
	MirrorRatio             float64  `json:"mirror_ratio,omitempty"`
	CompressionEnabled      bool     `json:"compression_enabled,omitempty"`
	CacheTTL                string   `json:"cache_ttl,omitempty"`
	RetryCount              int      `json:"retry_count,omitempty"`
	RetryConditions         []string `json:"retry_conditions,omitempty"`
	CircuitBreakerEnabled   bool     `json:"circuit_breaker_enabled,omitempty"`
	CircuitBreakerThreshold int      `json:"circuit_breaker_threshold,omitempty"`
	CircuitBreakerTimeout   string   `json:"circuit_breaker_timeout,omitempty"`
}

func SummarizeRoutes(routes []RouteConfig) []RouteSummary {
	result := make([]RouteSummary, 0, len(routes))
	for _, r := range routes {
		route := RouteSummary{
			CanaryServices: []string{},
			Name:           r.Name, Prefix: r.Prefix, Hosts: slices.Clone(r.Hosts), Methods: slices.Clone(r.Methods),
			Service: r.Service, Timeout: r.Timeout.String(),
			Type: r.Type, LoadBalancer: r.LoadBalancer, StripPrefix: r.StripPrefix, Auth: "未配置",
		}
		if r.SlowStart > 0 {
			route.SlowStart = r.SlowStart.String()
		}
		for _, rule := range r.Canary {
			if rule.Service != "" && !slices.Contains(route.CanaryServices, rule.Service) {
				route.CanaryServices = append(route.CanaryServices, rule.Service)
			}
		}
		if route.Type == "" {
			route.Type = "http"
		}
		if a := r.Middleware.Auth; a != nil {
			route.AuthScheme, route.AuthMode = a.Scheme, a.defaultMode()
			route.Auth = route.AuthScheme + " / " + route.AuthMode
			if len(a.Rules) > 0 {
				route.Auth += fmt.Sprintf("（%d 条子路径规则）", len(a.Rules))
			}
		}
		if rl := r.Middleware.RateLimit; rl != nil && rl.Enabled && rl.QPS > 0 {
			route.RateLimitQPS = rl.QPS
			if rl.KeyBy != "" && rl.KeyBy != "ip" {
				route.RateLimitKeyBy = rl.KeyBy
			}
		}
		if conc := r.Middleware.Concurrency; conc != nil && conc.Enabled && conc.MaxConcurrent > 0 {
			route.MaxConcurrent = conc.MaxConcurrent
		}
		if r.Mirror != nil && r.Mirror.Ratio > 0 && r.Mirror.Service != "" {
			route.MirrorService = r.Mirror.Service
			route.MirrorRatio = r.Mirror.Ratio
		}
		if comp := r.Middleware.Compression; comp != nil && comp.Enabled {
			route.CompressionEnabled = true
		}
		if cache := r.Middleware.Cache; cache != nil && cache.Enabled {
			ttl := cache.TTL
			if ttl <= 0 {
				ttl = 30 * 1e9
			}
			route.CacheTTL = ttl.String()
		}
		if r.Retry.Count > 0 {
			route.RetryCount = r.Retry.Count
			route.RetryConditions = slices.Clone(r.Retry.Conditions)
		}
		if cb := r.CircuitBreaker; cb != nil && cb.Enabled {
			route.CircuitBreakerEnabled = true
			route.CircuitBreakerThreshold = cb.Threshold
			if route.CircuitBreakerThreshold <= 0 {
				route.CircuitBreakerThreshold = 5
			}
			timeout := cb.Timeout
			if timeout <= 0 {
				timeout = 30 * 1e9
			}
			route.CircuitBreakerTimeout = timeout.String()
		}
		result = append(result, route)
	}
	return result
}
