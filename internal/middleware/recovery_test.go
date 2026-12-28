package middleware

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// hijackableWriter 实现 http.Hijacker，用于验证包装器转发 Hijack 调用
type hijackableWriter struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (h *hijackableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h.hijacked = true
	return nil, nil, errors.New("hijack 调用已转发")
}

// TestRecoveryResponseWriter_ForwardsHijack 验证 recoveryResponseWriter 实现
// http.Hijacker 并转发调用，确保 WebSocket 升级能穿透该中间件
func TestRecoveryResponseWriter_ForwardsHijack(t *testing.T) {
	base := &hijackableWriter{ResponseRecorder: httptest.NewRecorder()}
	rw := &recoveryResponseWriter{ResponseWriter: base}

	hj, ok := interface{}(rw).(http.Hijacker)
	if !ok {
		t.Fatal("recoveryResponseWriter 未实现 http.Hijacker")
	}
	if _, _, err := hj.Hijack(); err == nil {
		t.Fatal("期望 Hijack 转发到底层并返回错误，实际为 nil")
	}
	if !base.hijacked {
		t.Error("Hijack 调用未转发到底层 ResponseWriter")
	}
}

// TestRecovery_NoPanic 验证正常请求不受恢复中间件影响，返回 200
func TestRecovery_NoPanic(t *testing.T) {
	handler := NewRecovery()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("期望状态码 %d，实际 %d", http.StatusOK, w.Code)
	}
}

// TestRecovery_CatchesPanic 验证发生 panic 的请求被捕获并返回 500，不会导致服务崩溃
func TestRecovery_CatchesPanic(t *testing.T) {
	handler := NewRecovery()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("模拟 panic 错误")
	}))

	req := httptest.NewRequest(http.MethodGet, "/panic", nil)
	w := httptest.NewRecorder()

	// 此处不应 panic，中间件应捕获并返回 500
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("期望状态码 %d，实际 %d", http.StatusInternalServerError, w.Code)
	}
}

func TestRecoveryPropagatesAbortHandler(t *testing.T) {
	defer func() {
		if got := recover(); got != http.ErrAbortHandler {
			t.Fatalf("期望传播 ErrAbortHandler，实际为 %v", got)
		}
	}()
	handler := NewRecovery()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
}
