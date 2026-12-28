package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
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

// ValidateWebhookURL 校验管理端 Webhook 地址合法性，拒绝凭据内嵌、非 HTTP(S) 协议及云元数据/链路本地地址。
func ValidateWebhookURL(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("webhook URL 必须为有效的 http(s):// 地址")
	}
	if u.User != nil {
		return errors.New("webhook URL 不允许包含内嵌用户名或密码")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		if isBlockedWebhookIP(ip) {
			return errors.New("webhook URL 不允许指向链路本地、多播或未指定地址")
		}
	}
	return nil
}

func isBlockedWebhookIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()
}

type webhookNotifier struct {
	url        string
	safeTarget string
	client     *http.Client
	baseCtx    context.Context
	cancel     context.CancelFunc
	sem        chan struct{}
	mu         sync.Mutex
	closed     bool
	wg         sync.WaitGroup
}

func newWebhookNotifier(rawURL string) *webhookNotifier {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	if err := ValidateWebhookURL(rawURL); err != nil {
		slog.Warn("无效的 Webhook URL，已禁用通知", "error", err)
		return nil
	}
	u, _ := url.Parse(rawURL)
	safeTarget := u.Scheme + "://" + u.Host

	dialer := &net.Dialer{
		Timeout: 2 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return err
			}
			if isBlockedWebhookIP(ip) {
				return fmt.Errorf("拒绝连接受限目标 IP: %s", ip)
			}
			return nil
		},
	}
	tr := &http.Transport{
		DialContext:         dialer.DialContext,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 2 * time.Second,
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &webhookNotifier{
		url:        rawURL,
		safeTarget: safeTarget,
		baseCtx:    ctx,
		cancel:     cancel,
		client: &http.Client{
			Timeout:       webhookTimeout,
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		sem: make(chan struct{}, webhookMaxConcurrent),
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
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return
	}
	select {
	case n.sem <- struct{}{}:
	default:
		n.mu.Unlock()
		slog.Warn("Webhook 通知队列已满，丢弃事件", "event", event.Event)
		return
	}
	n.wg.Add(1)
	n.mu.Unlock()
	go func() {
		defer n.wg.Done()
		defer func() { <-n.sem }()
		ctx, cancel := context.WithTimeout(n.baseCtx, webhookTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(payload))
		if err != nil {
			slog.Warn("构造 Webhook 请求失败", "target", n.safeTarget)
			return
		}
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("User-Agent", "goairix-gateway-admin/1.0")
		resp, err := n.client.Do(req)
		if err != nil {
			// 剥离 *url.Error 中可能包含密钥参数的完整 URL，仅记录底层原因与脱敏目标主机。
			var ue *url.Error
			cause := err
			if errors.As(err, &ue) && ue.Err != nil {
				cause = ue.Err
			}
			slog.Warn("发送 Webhook 通知失败", "event", event.Event, "target", n.safeTarget, "error", cause)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			slog.Warn("Webhook 接收端返回非 2xx 状态", "event", event.Event, "target", n.safeTarget, "status", resp.StatusCode)
		}
	}()
}

// Close 等待在途 Webhook 通知在超时内完成，随后释放底层连接池。
func (n *webhookNotifier) Close(ctx context.Context) {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.closed = true
	n.mu.Unlock()
	done := make(chan struct{})
	go func() {
		n.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		n.cancel()
		<-done
	}
	n.cancel()
	if tr, ok := n.client.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
}
