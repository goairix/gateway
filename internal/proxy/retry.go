package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
)

// ShouldRetry 判断是否应该重试请求。
// 仅幂等方法（GET/HEAD/OPTIONS/PUT）允许重试；非幂等方法（POST/PATCH/DELETE）不重试。
func ShouldRetry(method string, statusCode int, err error, conditions []string) bool {
	if !isIdempotent(method) {
		return false
	}
	for _, cond := range conditions {
		switch cond {
		case "5xx":
			if statusCode >= 500 && statusCode < 600 {
				return true
			}
		case "timeout":
			if isTimeoutError(err) {
				return true
			}
		case "connect_error":
			if isConnectError(err) {
				return true
			}
		}
	}
	return false
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isConnectError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	return false
}

// isIdempotent 判断 HTTP 方法是否为幂等方法
func isIdempotent(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut:
		return true
	}
	return false
}
