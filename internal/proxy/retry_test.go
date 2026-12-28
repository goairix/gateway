package proxy

import (
	"context"
	"net/http"
	"syscall"
	"testing"
)

func TestShouldRetry_5xx_GET(t *testing.T) {
	if !ShouldRetry(http.MethodGet, 502, nil, []string{"5xx"}) {
		t.Errorf("期望 GET + 502 + [\"5xx\"] 返回 true")
	}
}

func TestShouldRetry_5xx_POST(t *testing.T) {
	if ShouldRetry(http.MethodPost, 502, nil, []string{"5xx"}) {
		t.Errorf("期望 POST + 502 + [\"5xx\"] 返回 false（非幂等方法）")
	}
}

func TestShouldRetry_TimeoutAndConnectErrorDistinction(t *testing.T) {
	if !ShouldRetry(http.MethodGet, 0, context.DeadlineExceeded, []string{"timeout"}) {
		t.Errorf("期望 GET + DeadlineExceeded + [\"timeout\"] 返回 true")
	}
	if ShouldRetry(http.MethodGet, 0, context.DeadlineExceeded, []string{"connect_error"}) {
		t.Errorf("期望 GET + DeadlineExceeded + [\"connect_error\"] 返回 false（超时不属于连接错误）")
	}
	if !ShouldRetry(http.MethodGet, 0, syscall.ECONNREFUSED, []string{"connect_error"}) {
		t.Errorf("期望 GET + ECONNREFUSED + [\"connect_error\"] 返回 true")
	}
	if ShouldRetry(http.MethodGet, 0, syscall.ECONNREFUSED, []string{"timeout"}) {
		t.Errorf("期望 GET + ECONNREFUSED + [\"timeout\"] 返回 false")
	}
}

func TestShouldRetry_200(t *testing.T) {
	if ShouldRetry(http.MethodGet, 200, nil, []string{"5xx"}) {
		t.Errorf("期望 GET + 200 + [\"5xx\"] 返回 false")
	}
}

func TestShouldRetry_NoConditions(t *testing.T) {
	if ShouldRetry(http.MethodGet, 502, nil, []string{}) {
		t.Errorf("期望 GET + 502 + [] 返回 false（无条件）")
	}
}
