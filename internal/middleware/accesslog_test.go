package middleware

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// hijackableRecorder 在 httptest.ResponseRecorder 基础上实现 http.Hijacker，
// 用于验证包装器能正确转发 Hijack 调用（WebSocket 升级依赖此能力）
type hijackableRecorder struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (h *hijackableRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return nil, nil, errors.New("hijack 调用已转发")
}

// TestStatusWriter_ForwardsHijack 验证 statusWriter 实现 http.Hijacker 并转发调用，
// 否则 WebSocket 升级会失败：response does not implement http.Hijacker
func TestStatusWriter_ForwardsHijack(t *testing.T) {
	base := &hijackableRecorder{ResponseRecorder: httptest.NewRecorder()}
	sw := &statusWriter{ResponseWriter: base, statusCode: http.StatusOK}

	hj, ok := interface{}(sw).(http.Hijacker)
	if !ok {
		t.Fatal("statusWriter 未实现 http.Hijacker")
	}
	if _, _, err := hj.Hijack(); err == nil {
		t.Fatal("期望 Hijack 转发到底层并返回错误，实际为 nil")
	}
	if !base.hijacked {
		t.Error("Hijack 调用未转发到底层 ResponseWriter")
	}
}

func TestStatusWriterKeepsFirstFinalStatus(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*statusWriter)
		want  int
	}{
		{"implicit_ok", func(w *statusWriter) { _, _ = w.Write([]byte("ok")); w.WriteHeader(500) }, 200},
		{"explicit_error", func(w *statusWriter) { w.WriteHeader(502); w.WriteHeader(200) }, 502},
		{"flush", func(w *statusWriter) { w.Flush(); w.WriteHeader(500) }, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := httptest.NewRecorder()
			w := &statusWriter{ResponseWriter: base, statusCode: http.StatusOK}
			tc.write(w)
			if w.statusCode != tc.want || base.Code != tc.want {
				t.Fatalf("记录状态 %d 与真实状态 %d 不符，期望 %d", w.statusCode, base.Code, tc.want)
			}
		})
	}
}

// TestAccessLog_LogsRequest 验证访问日志中间件不破坏正常请求流程，
// 并能正确捕获响应状态码
func TestAccessLog_LogsRequest(t *testing.T) {
	// 测试正常请求返回 200
	t.Run("正常请求返回200", func(t *testing.T) {
		handler := NewAccessLog()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("期望状态码 %d，实际 %d", http.StatusOK, w.Code)
		}
	})

	// 测试 statusWriter 正确捕获非 200 状态码
	t.Run("正确捕获非200状态码", func(t *testing.T) {
		capturedCode := 0
		handler := NewAccessLog()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			// 从包装的 ResponseWriter 中读取已捕获的状态码
			if sw, ok := w.(*statusWriter); ok {
				capturedCode = sw.statusCode
			}
		}))

		req := httptest.NewRequest(http.MethodGet, "/missing", nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Errorf("期望响应状态码 %d，实际 %d", http.StatusNotFound, w.Code)
		}
		if capturedCode != http.StatusNotFound {
			t.Errorf("statusWriter 期望捕获状态码 %d，实际 %d", http.StatusNotFound, capturedCode)
		}
	})

	// 测试未显式调用 WriteHeader 时默认状态码为 200
	t.Run("默认状态码为200", func(t *testing.T) {
		handler := NewAccessLog()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// 不显式调用 WriteHeader
			_, _ = w.Write([]byte("ok"))
		}))

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("期望默认状态码 %d，实际 %d", http.StatusOK, w.Code)
		}
	})
}
