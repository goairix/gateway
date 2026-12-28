package middleware

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/goairix/gateway/internal/config"
)

const defaultCompressionMinLength = 1024

// NewCompression 创建路由级 Gzip 响应压缩中间件。
// 自动跳过 SSE、WebSocket、已编码响应、小响应体（< min_length）及媒体二进制流；
// 正确处理 1xx 信息响应、强 ETag 弱化及 panic/ErrAbortHandler 中止防截断损坏。
func NewCompression(cfg config.RouteCompressionConfig) Middleware {
	if !cfg.Enabled {
		return func(next http.Handler) http.Handler { return next }
	}
	minLen := cfg.MinLength
	if minLen <= 0 {
		minLen = defaultCompressionMinLength
	}
	level := cfg.Level
	if level < gzip.BestSpeed || level > gzip.BestCompression {
		level = gzip.DefaultCompression
	}

	pool := &sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, level)
			return w
		},
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead || !acceptsGzip(r.Header.Get("Accept-Encoding")) || isUpgradeRequest(r) {
				next.ServeHTTP(w, r)
				return
			}

			addVaryHeader(w.Header(), "Accept-Encoding")
			gw := &gzipResponseWriter{
				ResponseWriter: w,
				pool:           pool,
				minLen:         minLen,
				statusCode:     http.StatusOK,
			}
			completed := false
			defer func() {
				gw.finish(completed)
			}()

			next.ServeHTTP(gw, r)
			completed = true
		})
	}
}

func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		name, params, hasParams := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		if hasParams {
			for _, param := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
					if err != nil || q <= 0 {
						return false
					}
				}
			}
		}
		return true
	}
	return false
}

func isUpgradeRequest(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("Upgrade")) != ""
}

func addVaryHeader(h http.Header, value string) {
	for _, existing := range h.Values("Vary") {
		for _, item := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(item), value) {
				return
			}
		}
	}
	h.Add("Vary", value)
}

func isCompressibleResponse(statusCode int, h http.Header) bool {
	if (statusCode >= 100 && statusCode < 200) || statusCode == http.StatusNoContent || statusCode == http.StatusNotModified {
		return false
	}
	if h.Get("Content-Encoding") != "" {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(h.Get("Content-Type")))
	if ct == "" {
		return true
	}
	switch {
	case strings.HasPrefix(ct, "text/event-stream"),
		strings.HasPrefix(ct, "image/"),
		strings.HasPrefix(ct, "video/"),
		strings.HasPrefix(ct, "audio/"),
		strings.HasPrefix(ct, "application/gzip"),
		strings.HasPrefix(ct, "application/zip"),
		strings.HasPrefix(ct, "application/x-gzip"),
		strings.HasPrefix(ct, "application/octet-stream"):
		return false
	default:
		return true
	}
}

type gzipResponseWriter struct {
	http.ResponseWriter
	pool        *sync.Pool
	minLen      int
	statusCode  int
	wroteHeader bool
	decided     bool
	compressing bool
	gz          *gzip.Writer
	buf         bytes.Buffer
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	// 1xx 信息响应直接透传，不锁定后续最终响应头决策。
	if code >= 100 && code < 200 {
		g.ResponseWriter.WriteHeader(code)
		return
	}
	if g.wroteHeader {
		return
	}
	g.statusCode = code
	g.wroteHeader = true
	if !isCompressibleResponse(code, g.Header()) {
		g.decided = true
		g.compressing = false
		g.ResponseWriter.WriteHeader(code)
	}
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.statusCode = http.StatusOK
		g.wroteHeader = true
	}
	if !g.decided {
		if !isCompressibleResponse(g.statusCode, g.Header()) {
			g.decided = true
			g.compressing = false
			g.ResponseWriter.WriteHeader(g.statusCode)
			return g.ResponseWriter.Write(p)
		}
		if g.buf.Len()+len(p) < g.minLen {
			return g.buf.Write(p)
		}
		// 若上游未设置 Content-Type，对缓冲样本做 MIME 嗅探，避免误压缩图片/二进制流。
		if g.Header().Get("Content-Type") == "" {
			sample := g.buf.Bytes()
			if len(sample) < 512 {
				combined := make([]byte, 0, min(512, len(sample)+len(p)))
				combined = append(combined, sample...)
				combined = append(combined, p[:min(512-len(sample), len(p))]...)
				sample = combined
			}
			g.Header().Set("Content-Type", http.DetectContentType(sample))
			if !isCompressibleResponse(g.statusCode, g.Header()) {
				g.decided = true
				g.compressing = false
				g.ResponseWriter.WriteHeader(g.statusCode)
				if g.buf.Len() > 0 {
					if _, err := g.ResponseWriter.Write(g.buf.Bytes()); err != nil {
						return 0, err
					}
					g.buf.Reset()
				}
				return g.ResponseWriter.Write(p)
			}
		}
		// 超过最小压缩阈值，开启 Gzip 流式压缩。
		g.startGzip()
		if g.buf.Len() > 0 {
			if _, err := g.gz.Write(g.buf.Bytes()); err != nil {
				return 0, err
			}
			g.buf.Reset()
		}
	}
	if g.compressing {
		return g.gz.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

func (g *gzipResponseWriter) startGzip() {
	g.decided = true
	g.compressing = true
	h := g.Header()
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	// RFC 9110 §8.8.3.3：变更表示编码时必须将强 ETag 弱化，避免缓存校验冲突。
	if etag := h.Get("ETag"); strings.HasPrefix(etag, `"`) {
		h.Set("ETag", "W/"+etag)
	}
	h.Set("Content-Encoding", "gzip")
	g.ResponseWriter.WriteHeader(g.statusCode)
	gz := g.pool.Get().(*gzip.Writer)
	gz.Reset(g.ResponseWriter)
	g.gz = gz
}

func (g *gzipResponseWriter) finish(completed bool) {
	if g.compressing && g.gz != nil {
		// 仅在正常完成时写出 Gzip EOF 尾帧；若上游触发 ErrAbortHandler/panic，绝不写出完整尾帧掩盖截断。
		if completed {
			_ = g.gz.Close()
		}
		g.gz.Reset(io.Discard)
		g.pool.Put(g.gz)
		g.gz = nil
		return
	}
	if completed && !g.decided && (g.wroteHeader || g.buf.Len() > 0) {
		g.decided = true
		g.ResponseWriter.WriteHeader(g.statusCode)
		if g.buf.Len() > 0 {
			_, _ = g.ResponseWriter.Write(g.buf.Bytes())
			g.buf.Reset()
		}
	}
}

func (g *gzipResponseWriter) Flush() {
	if !g.decided {
		// 显式 Flush（如流式推送）且尚未达到阈值时，直接透传未压缩缓冲，避免卡住流。
		g.decided = true
		g.compressing = false
		g.ResponseWriter.WriteHeader(g.statusCode)
		if g.buf.Len() > 0 {
			_, _ = g.ResponseWriter.Write(g.buf.Bytes())
			g.buf.Reset()
		}
	} else if g.compressing && g.gz != nil {
		_ = g.gz.Flush()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := g.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}
