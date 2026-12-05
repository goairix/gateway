package etcd

import (
	"context"
	"testing"
	"time"
)

func TestDefaultOptions(t *testing.T) {
	opts := defaultOptions()
	if opts.prefix != "/services/" {
		t.Errorf("默认 prefix 应为 /services/，实际为 %s", opts.prefix)
	}
	if opts.ttl != 10*time.Second {
		t.Errorf("默认 ttl 应为 10s，实际为 %v", opts.ttl)
	}
	if opts.dialTimeout != 5*time.Second {
		t.Errorf("默认 dialTimeout 应为 5s，实际为 %v", opts.dialTimeout)
	}
	if opts.healthInterval != 5*time.Second {
		t.Errorf("默认 healthInterval 应为 5s，实际为 %v", opts.healthInterval)
	}
}

func TestWithOptions(t *testing.T) {
	opts := defaultOptions()
	WithPrefix("/custom/")(opts)
	WithTTL(30 * time.Second)(opts)
	WithDialTimeout(10 * time.Second)(opts)
	WithAuth("user", "pass")(opts)

	if opts.prefix != "/custom/" {
		t.Errorf("prefix 应为 /custom/，实际为 %s", opts.prefix)
	}
	if opts.ttl != 30*time.Second {
		t.Errorf("ttl 应为 30s，实际为 %v", opts.ttl)
	}
	if opts.dialTimeout != 10*time.Second {
		t.Errorf("dialTimeout 应为 10s，实际为 %v", opts.dialTimeout)
	}
	if opts.username != "user" || opts.password != "pass" {
		t.Error("认证信息设置不正确")
	}
}

func TestWithHealthChecker(t *testing.T) {
	opts := defaultOptions()
	checker := func(ctx context.Context) error { return nil }
	WithHealthChecker(checker, 3*time.Second)(opts)

	if opts.healthChecker == nil {
		t.Error("healthChecker 不应为 nil")
	}
	if opts.healthInterval != 3*time.Second {
		t.Errorf("healthInterval 应为 3s，实际为 %v", opts.healthInterval)
	}
}

func TestWithHealthCheckerDefaultInterval(t *testing.T) {
	opts := defaultOptions()
	checker := func(ctx context.Context) error { return nil }
	// interval <= 0 时保持默认值
	WithHealthChecker(checker, 0)(opts)

	if opts.healthInterval != 5*time.Second {
		t.Errorf("healthInterval 应保持默认 5s，实际为 %v", opts.healthInterval)
	}
}
