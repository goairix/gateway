package proxy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"

	"github.com/goairix/gateway/discovery"
)

const copyBufferSize = 32 * 1024

type copyBufferPool struct{ pool sync.Pool }

var proxyBuffers = copyBufferPool{pool: sync.Pool{New: func() any { return new([copyBufferSize]byte) }}}

func (p *copyBufferPool) Get() []byte { return p.pool.Get().(*[copyBufferSize]byte)[:] }

func (p *copyBufferPool) Put(buf []byte) { p.pool.Put((*[copyBufferSize]byte)(buf)) }

// HTTPProxy HTTP 反向代理
type HTTPProxy struct{}

// NewHTTPProxy 创建 HTTP 反向代理实例
func NewHTTPProxy() *HTTPProxy {
	return &HTTPProxy{}
}

// Forward 将请求转发到后端服务实例
func (p *HTTPProxy) Forward(w http.ResponseWriter, r *http.Request, instance *discovery.ServiceInstance, stripPrefix bool, prefix string) {
	target := &url.URL{
		Scheme: "http",
		Host:   instance.Addr(),
	}

	proxy := &httputil.ReverseProxy{
		BufferPool: &proxyBuffers,
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			if errors.Is(req.Context().Err(), context.DeadlineExceeded) {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			slog.Error("HTTP 后端请求失败", "error", err)
			w.WriteHeader(http.StatusBadGateway)
		},
		Director: func(req *http.Request) {
			req.URL.Scheme = target.Scheme
			req.URL.Host = target.Host
			req.Host = target.Host
			if stripPrefix && prefix != "" {
				req.URL.Path = strings.TrimPrefix(req.URL.Path, prefix)
				if req.URL.Path == "" || req.URL.Path[0] != '/' {
					req.URL.Path = "/" + req.URL.Path
				}
			}
		},
	}

	proxy.ServeHTTP(w, r)
}
