package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	webhookTimeout       = 3 * time.Second
	webhookMaxConcurrent = 16
)

// WebhookEvent 管理端配置发布/回滚/服务控制变更事件载荷。
type WebhookEvent struct {
	Event       string    `json:"event"`
	Environment string    `json:"environment"`
	Actor       string    `json:"actor"`
	Operation   string    `json:"operation,omitempty"`
	Target      string    `json:"target,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	RollbackID  string    `json:"rollback_id,omitempty"`
	Changes     []string  `json:"changes,omitempty"`
	Time        time.Time `json:"time"`
}

type webhookNotifier struct {
	url    string
	client *http.Client
	sem    chan struct{}
}

func newWebhookNotifier(rawURL string) *webhookNotifier {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		slog.Warn("无效的 Webhook URL，已禁用通知", "url", rawURL)
		return nil
	}
	return &webhookNotifier{
		url:    rawURL,
		client: &http.Client{Timeout: webhookTimeout},
		sem:    make(chan struct{}, webhookMaxConcurrent),
	}
}

func (n *webhookNotifier) Notify(event WebhookEvent) {
	if n == nil {
		return
	}
	if event.Time.IsZero() {
		event.Time = time.Now().UTC()
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}
	select {
	case n.sem <- struct{}{}:
	default:
		slog.Warn("Webhook 通知队列已满，丢弃事件", "event", event.Event)
		return
	}
	go func() {
		defer func() { <-n.sem }()
		ctx, cancel := context.WithTimeout(context.Background(), webhookTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(payload))
		if err != nil {
			slog.Warn("构造 Webhook 请求失败", "error", err)
			return
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("User-Agent", "goairix-gateway-admin/1.0")
		resp, err := n.client.Do(req)
		if err != nil {
			slog.Warn("发送 Webhook 通知失败", "event", event.Event, "error", err)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			slog.Warn("Webhook 接收端返回非 2xx 状态", "event", event.Event, "status", resp.StatusCode)
		}
	}()
}
