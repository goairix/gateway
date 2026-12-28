package router

import (
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/goairix/gateway/internal/config"
)

type compiledRoute struct {
	config          config.RouteConfig
	hasHosts        bool
	exactHosts      map[string]struct{}
	wildcardSuffix  []string // 已预规范化的 ".example.com" 后缀列表
}

// Router 基于最长前缀、Host 与 HTTP Method 的路由器
type Router struct {
	routes []compiledRoute // 按前缀长度与匹配精确度降序排列
}

// New 创建路由器，预编译规范化 Host 规则，按前缀长度与匹配精确度降序排列
func New(routes []config.RouteConfig) *Router {
	sorted := make([]config.RouteConfig, len(routes))
	copy(sorted, routes)
	sort.SliceStable(sorted, func(i, j int) bool {
		if len(sorted[i].Prefix) != len(sorted[j].Prefix) {
			return len(sorted[i].Prefix) > len(sorted[j].Prefix)
		}
		return routeSpecificity(sorted[i]) > routeSpecificity(sorted[j])
	})
	compiled := make([]compiledRoute, len(sorted))
	for i, r := range sorted {
		cr := compiledRoute{config: r, hasHosts: len(r.Hosts) > 0}
		for _, raw := range r.Hosts {
			p := normalizeHost(raw)
			if p == "" {
				continue
			}
			if strings.HasPrefix(p, "*.") {
				cr.wildcardSuffix = append(cr.wildcardSuffix, p[1:])
			} else {
				if cr.exactHosts == nil {
					cr.exactHosts = make(map[string]struct{})
				}
				cr.exactHosts[p] = struct{}{}
			}
		}
		compiled[i] = cr
	}
	return &Router{routes: compiled}
}

func routeSpecificity(route config.RouteConfig) int {
	score := 0
	if len(route.Hosts) > 0 {
		exact := false
		for _, h := range route.Hosts {
			if !strings.HasPrefix(strings.TrimSpace(h), "*.") {
				exact = true
				break
			}
		}
		if exact {
			score += 4
		} else {
			score += 2
		}
	}
	if len(route.Methods) > 0 {
		score += 1
	}
	return score
}

// Routes 遍历与 Match 使用同一快照的路由，供网关预建请求处理链。
func (r *Router) Routes(yield func(*config.RouteConfig) bool) {
	for i := range r.routes {
		if !yield(&r.routes[i].config) {
			return
		}
	}
}

// Match 对请求路径进行最长前缀匹配，返回匹配的路由配置
func (r *Router) Match(req *http.Request) (*config.RouteConfig, bool) {
	return r.MatchScoped(req, "")
}

// MatchScoped applies the global mount at a path segment boundary. prefix has no trailing slash.
func (r *Router) MatchScoped(req *http.Request, prefix string) (*config.RouteConfig, bool) {
	path := req.URL.Path
	if prefix != "" {
		suffix, ok := strings.CutPrefix(path, prefix)
		if !ok || (suffix != "" && suffix[0] != '/') {
			return nil, false
		}
		if req.URL.RawPath != "" {
			raw := req.URL.EscapedPath()
			end := escapedPrefixEnd(raw, len(prefix))
			if strings.Count(raw[:end], "/") != strings.Count(prefix, "/") || (end < len(raw) && raw[end] != '/') {
				return nil, false
			}
		}
		path = suffix
		if path == "" {
			path = "/"
		}
	}
	var best *config.RouteConfig
	bestPrefixLen := -1
	bestScore := -1
	var normReqHost string
	hostNormalized := false
	for i := range r.routes {
		cr := &r.routes[i]
		route := &cr.config
		// 路由已按前缀长度降序排列：一旦前缀比已命中的更短，可直接结束。
		if best != nil && len(route.Prefix) < bestPrefixLen {
			break
		}
		if !matchPrefixSegment(path, route.Prefix) {
			continue
		}
		hostScore := 0
		if cr.hasHosts {
			if !hostNormalized {
				normReqHost = normalizeHost(req.Host)
				hostNormalized = true
			}
			var ok bool
			hostScore, ok = cr.matchHostScore(normReqHost)
			if !ok {
				continue
			}
		}
		if !matchMethod(req.Method, route.Methods) {
			continue
		}
		score := hostScore
		if len(route.Methods) > 0 {
			score += 1
		}
		if best == nil || score > bestScore {
			best = route
			bestPrefixLen = len(route.Prefix)
			bestScore = score
		}
	}
	if best != nil {
		return best, true
	}
	return nil, false
}

func normalizeHost(raw string) string {
	h := strings.TrimSpace(raw)
	if h == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	// 去除无端口 IPv6 字面量的方括号（如 "[::1]" -> "::1"）
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	h = strings.TrimSuffix(strings.ToLower(h), ".")
	return h
}

// matchHostScore 返回命中精确度：精确 Host = 4、通配符 Host = 2、未限定 Host = 0。
func (cr *compiledRoute) matchHostScore(host string) (int, bool) {
	if !cr.hasHosts {
		return 0, true
	}
	if host == "" {
		return 0, false
	}
	if _, exact := cr.exactHosts[host]; exact {
		return 4, true
	}
	for _, suffix := range cr.wildcardSuffix {
		if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
			sub := host[:len(host)-len(suffix)]
			if sub != "" && !strings.HasPrefix(sub, ".") && !strings.HasSuffix(sub, ".") && !strings.Contains(sub, "..") {
				return 2, true
			}
		}
	}
	return 0, false
}

func matchMethod(reqMethod string, methods []string) bool {
	if len(methods) == 0 {
		return true
	}
	for _, m := range methods {
		if strings.EqualFold(reqMethod, strings.TrimSpace(m)) {
			return true
		}
	}
	return false
}

// matchPrefixSegment 按路径段边界匹配路由前缀，防止 /api/v1/users 误匹配 /api/v1/users-admin。
func matchPrefixSegment(path, prefix string) bool {
	if prefix == "" || prefix == "/" {
		return strings.HasPrefix(path, "/")
	}
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(path, prefix)
	}
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	return len(path) == len(prefix) || path[len(prefix)] == '/'
}

// StripPathPrefix preserves the upstream path's original escapes and its query.
func StripPathPrefix(u *url.URL, prefix string) {
	if prefix == "" {
		return
	}
	path, ok := strings.CutPrefix(u.Path, prefix)
	if !ok {
		return
	}
	raw := ""
	if u.RawPath != "" {
		escaped := u.EscapedPath()
		raw = escaped[escapedPrefixEnd(escaped, len(prefix)):]
		if strings.HasPrefix(path, "/") && raw != "" && raw[0] != '/' {
			// An upstream request-target must begin with a literal slash.
			raw = "/" + raw[3:]
		}
	}
	if path == "" || path[0] != '/' {
		path = "/" + path
		if raw != "" {
			raw = "/" + raw
		}
	}
	u.Path, u.RawPath = path, raw
}

// Each percent triplet represents one byte of the decoded path.
func escapedPrefixEnd(escaped string, decodedBytes int) int {
	pos := 0
	for range decodedBytes {
		if escaped[pos] == '%' {
			pos += 3
		} else {
			pos++
		}
	}
	return pos
}
