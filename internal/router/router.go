package router

import (
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/goairix/gateway/internal/config"
)

// Router 基于最长前缀匹配的路由器
type Router struct {
	routes []config.RouteConfig // 按前缀长度降序排列
}

// New 创建路由器，路由按前缀长度降序排列以支持最长前缀匹配
func New(routes []config.RouteConfig) *Router {
	sorted := make([]config.RouteConfig, len(routes))
	copy(sorted, routes)
	sort.Slice(sorted, func(i, j int) bool {
		return len(sorted[i].Prefix) > len(sorted[j].Prefix)
	})
	return &Router{routes: sorted}
}

// Routes 遍历与 Match 使用同一快照的路由，供网关预建请求处理链。
func (r *Router) Routes(yield func(*config.RouteConfig) bool) {
	for i := range r.routes {
		if !yield(&r.routes[i]) {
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
	for i := range r.routes {
		if matchPrefixSegment(path, r.routes[i].Prefix) {
			return &r.routes[i], true
		}
	}
	return nil, false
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
