// Package health 提供网关健康检查、存活探针（/livez）与就绪探针（/readyz）功能。
package health

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

const (
	defaultCheckTimeout   = 5 * time.Second
	publicHealthCacheTTL  = time.Second
)

// Checker 健康检查器接口。
type Checker interface {
	// Name 返回检查器的唯一名称，用于在响应 JSON 的 checks 字段中标识该检查项
	Name() string
	// Check 执行实际的健康检查逻辑，返回 nil 表示健康，返回 error 表示故障
	Check(ctx context.Context) error
}

// response 健康检查响应结构
type response struct {
	Status string            `json:"status"`
	Checks map[string]string `json:"checks"`
}

// PublicHandler 返回对外暴露的健康检查 HTTP Handler。
// 对外不泄露内部组件错误详情（仅返回 "down"），详细错误写入服务端日志；
// 同时内置 1 秒结果缓存与单飞合并，防止公开 /health 端点被高频请求放大打爆注册中心 Ping。
func PublicHandler(checkers ...Checker) http.HandlerFunc {
	return newCheckHandler(true, publicHealthCacheTTL, checkers...)
}

// Handler 返回完整健康检查 HTTP Handler（包含错误明细，适用于内网诊断与测试）。
func Handler(checkers ...Checker) http.HandlerFunc {
	return newCheckHandler(false, 0, checkers...)
}

// LiveHandler 返回进程存活探针（/livez），仅确认网关 HTTP 服务仍在响应，不依赖外部注册中心。
func LiveHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`{"status":"alive"}` + "\n"))
		}
	}
}

// ReadyHandler 返回流量就绪探针（/readyz）。
// 与实时注册中心探活解耦，避免注册中心短暂抖动导致 Kubernetes 同时摘掉所有网关 Pod。
func ReadyHandler(isReady func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if isReady != nil && !isReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(`{"status":"not_ready"}` + "\n"))
			}
			return
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`{"status":"ready"}` + "\n"))
		}
	}
}

type healthResult struct {
	healthy bool
	body    []byte
	expires time.Time
}

type healthFlight struct {
	done   chan struct{}
	result healthResult
}

func newCheckHandler(sanitize bool, cacheTTL time.Duration, checkers ...Checker) http.HandlerFunc {
	var (
		mu       sync.Mutex
		cached   healthResult
		inFlight *healthFlight
	)

	evaluate := func(ctx context.Context) healthResult {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, defaultCheckTimeout)
			defer cancel()
		}

		checks := make(map[string]string, len(checkers))
		allHealthy := true
		for _, checker := range checkers {
			if err := checker.Check(ctx); err != nil {
				if sanitize {
					slog.Warn("健康检查未通过", "check", checker.Name(), "error", err)
					checks[checker.Name()] = "down"
				} else {
					checks[checker.Name()] = fmt.Sprintf("down: %s", err.Error())
				}
				allHealthy = false
			} else {
				checks[checker.Name()] = "up"
			}
		}

		resp := response{Checks: checks}
		if allHealthy {
			resp.Status = "healthy"
		} else {
			resp.Status = "unhealthy"
		}
		body, _ := json.Marshal(resp)
		body = append(body, '\n')
		return healthResult{healthy: allHealthy, body: body}
	}

	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var res healthResult
		if cacheTTL <= 0 || len(checkers) == 0 {
			res = evaluate(r.Context())
		} else {
			now := time.Now()
			mu.Lock()
			if now.Before(cached.expires) && len(cached.body) > 0 {
				res = cached
				mu.Unlock()
			} else if inFlight != nil {
				f := inFlight
				mu.Unlock()
				select {
				case <-f.done:
					res = f.result
				case <-r.Context().Done():
					return
				}
			} else {
				f := &healthFlight{done: make(chan struct{})}
				inFlight = f
				mu.Unlock()

				computed := evaluate(context.WithoutCancel(r.Context()))
				computed.expires = time.Now().Add(cacheTTL)

				mu.Lock()
				cached = computed
				f.result = computed
				inFlight = nil
				close(f.done)
				mu.Unlock()
				res = computed
			}
		}

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if !res.healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		if r.Method != http.MethodHead {
			_, _ = w.Write(res.body)
		}
	}
}
