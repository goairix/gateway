package middleware

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/goairix/gateway/internal/config"
)

// NewRewrite 创建请求与响应重写中间件。
// 支持请求头增删、路径正则替换（path_regex / path_replacement，防路径穿越）以及响应头增删。
func NewRewrite(cfg config.RouteRewriteConfig) Middleware {
	var pathRe *regexp.Regexp
	if cfg.PathRegex != "" {
		re, err := regexp.Compile(cfg.PathRegex)
		if err != nil {
			slog.Error("编译路由路径重写正则失败，已忽略该规则", "pattern", cfg.PathRegex, "error", err)
		} else {
			pathRe = re
		}
	}

	hasRespRewrite := len(cfg.AddResponseHeaders) > 0 || len(cfg.RemoveResponseHeaders) > 0

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, header := range cfg.RemoveHeaders {
				r.Header.Del(header)
			}
			for key, value := range cfg.AddHeaders {
				r.Header.Set(key, value)
			}

			if pathRe != nil {
				rewritten := pathRe.ReplaceAllString(r.URL.Path, cfg.PathReplacement)
				if rewritten != r.URL.Path {
					cleaned := sanitizeRewrittenPath(rewritten)
					r.URL.Path = cleaned
					r.URL.RawPath = ""
				}
			}

			if !hasRespRewrite {
				next.ServeHTTP(w, r)
				return
			}

			rw := &responseHeaderWriter{
				ResponseWriter: w,
				addHeaders:     cfg.AddResponseHeaders,
				removeHeaders:  cfg.RemoveResponseHeaders,
			}
			next.ServeHTTP(rw, r)
			rw.applyHeaders()
		})
	}
}

// sanitizeRewrittenPath 规范化正则替换后的路径，消除 ".." 段穿越与双斜杠，同时尽量保留尾斜杠语义。
func sanitizeRewrittenPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	hasTrailingSlash := len(p) > 1 && strings.HasSuffix(p, "/")
	cleaned := path.Clean(p)
	if hasTrailingSlash && cleaned != "/" && !strings.HasSuffix(cleaned, "/") {
		cleaned += "/"
	}
	return cleaned
}

type responseHeaderWriter struct {
	http.ResponseWriter
	addHeaders    map[string]string
	removeHeaders []string
	applied       bool
}

func (rw *responseHeaderWriter) applyHeaders() {
	if rw.applied {
		return
	}
	rw.applied = true
	h := rw.Header()
	for _, k := range rw.removeHeaders {
		h.Del(k)
	}
	for k, v := range rw.addHeaders {
		h.Set(k, v)
	}
}

func (rw *responseHeaderWriter) WriteHeader(code int) {
	// 1xx 信息响应直接透传，不提前锁定最终响应的 RemoveResponseHeaders / AddResponseHeaders。
	if code >= 100 && code < 200 {
		rw.ResponseWriter.WriteHeader(code)
		return
	}
	rw.applyHeaders()
	rw.ResponseWriter.WriteHeader(code)
}

func (rw *responseHeaderWriter) Write(p []byte) (int, error) {
	rw.applyHeaders()
	return rw.ResponseWriter.Write(p)
}

func (rw *responseHeaderWriter) Flush() {
	rw.applyHeaders()
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (rw *responseHeaderWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := rw.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

func (rw *responseHeaderWriter) Unwrap() http.ResponseWriter {
	return rw.ResponseWriter
}
