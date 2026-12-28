package admin

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"syscall"

	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/config"
	"github.com/goairix/gateway/internal/server"
)

type Node struct{ Name, URL string }

func ParseNodes(value string) ([]Node, error) {
	var nodes []Node
	seenNames, seenURLs := map[string]bool{}, map[string]bool{}
	for entry := range strings.SplitSeq(value, ",") {
		name, address, ok := strings.Cut(strings.TrimSpace(entry), "=")
		u, err := url.Parse(address)
		if !ok || name == "" || err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("节点应为 名称=http(s)://主机:端口")
		}
		u.Path = "/routes/status"
		if seenNames[name] || seenURLs[u.String()] {
			return nil, fmt.Errorf("节点名称或地址重复: %s", name)
		}
		nodes = append(nodes, Node{name, u.String()})
		seenNames[name], seenURLs[u.String()] = true, true
	}
	return nodes, nil
}

// NewNodeSource resolves DNS at observation time so replica changes need no admin restart.
func NewNodeSource(entries, dnsAddress string) (func(context.Context) ([]Node, error), error) {
	if dnsAddress == "" {
		nodes, err := ParseNodes(entries)
		if err != nil {
			return nil, err
		}
		return func(context.Context) ([]Node, error) { return nodes, nil }, nil
	}
	if entries != "" {
		return nil, errors.New("-nodes 与 -nodes-dns 只能设置一个")
	}
	scheme := "http"
	target := dnsAddress
	if s, rest, ok := strings.Cut(dnsAddress, "://"); ok {
		if s != "http" && s != "https" {
			return nil, errors.New("-nodes-dns 仅支持 http 或 https 协议")
		}
		scheme = s
		target = rest
	}
	host, port, err := net.SplitHostPort(target)
	number, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || portErr != nil || number == 0 {
		return nil, errors.New("-nodes-dns 需要服务名和有效端口")
	}
	return func(ctx context.Context) ([]Node, error) {
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		for i, ip := range ips {
			ips[i] = ip.Unmap()
		}
		slices.SortFunc(ips, netip.Addr.Compare)
		nodes := make([]Node, 0, len(ips))
		for _, ip := range slices.Compact(ips) {
			nodes = append(nodes, Node{Name: ip.String(), URL: scheme + "://" + net.JoinHostPort(ip.String(), port) + "/routes/status"})
		}
		return nodes, nil
	}, nil
}

type nodeState struct {
	Diagnostic  string   `json:"diagnostic,omitempty"`
	Differences []string `json:"differences,omitempty"`
	Name        string   `json:"name"`
	State       string   `json:"state"`
	*server.RouteStatus
}

var nodeClient = &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type nodeObservation struct {
	nodes          []nodeState
	discoveryError string
}

func (c Console) pollNodes(ctx context.Context) nodeObservation {
	result := nodeObservation{nodes: []nodeState{}}
	if c.Nodes == nil {
		return result
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	nodes, err := c.Nodes(lookupCtx)
	cancel()
	if err != nil {
		slog.Warn("管理端节点发现失败", "error", err)
		result.discoveryError = "无法获取节点地址，请检查网关副本数和状态服务的 DNS。"
		return result
	}
	states := make([]nodeState, len(nodes))
	var group sync.WaitGroup
	for i, node := range nodes {
		group.Go(func() { states[i] = c.inspectNode(ctx, node) })
	}
	group.Wait()
	result.nodes = states
	return result
}

func (c Console) inspectNode(ctx context.Context, node Node) nodeState {
	result := nodeState{Name: node.Name, State: "unreachable"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, node.URL, nil)
	if err != nil {
		result.Diagnostic = "状态端点地址无效"
		return result
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	resp, err := nodeClient.Do(req)
	if err != nil {
		result.Diagnostic = nodeReadError(err)
		return result
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		switch resp.StatusCode {
		case 401, 403:
			result.Diagnostic = fmt.Sprintf("状态端点拒绝访问（HTTP %d），请核对状态令牌和访问权限", resp.StatusCode)
		case 404:
			result.Diagnostic = "未找到状态端点（HTTP 404），请核对地址和节点版本"
		default:
			result.Diagnostic = fmt.Sprintf("状态端点返回 HTTP %d", resp.StatusCode)
		}
		return result
	}
	var status server.RouteStatus
	const limit = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	switch {
	case err != nil:
		result.Diagnostic = nodeReadError(err)
	case len(body) > limit:
		result.Diagnostic = "状态响应超过 4 MiB"
	case json.Unmarshal(body, &status) != nil:
		result.Diagnostic = "状态响应不是有效的节点 JSON"
	case status.AppliedAt.IsZero():
		result.Diagnostic = "状态响应缺少有效的配置生效时间"
	default:
		sum, err := hex.DecodeString(status.Digest)
		if err != nil || len(sum) != 32 {
			result.Diagnostic = "状态响应中的配置摘要无效"
			return result
		}
		result.RouteStatus = &status
		result.State = "unknown"
	}
	return result
}

func nodeReadError(err error) string {
	var timeout net.Error
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	switch {
	case errors.As(err, &timeout) && timeout.Timeout():
		return "读取节点状态超时"
	case errors.As(err, &dns):
		return "无法解析节点域名"
	case errors.As(err, &cert):
		return "节点 TLS 证书验证失败"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "节点拒绝连接，请检查状态端口是否监听"
	default:
		return "无法从节点读取状态，请检查网络连接"
	}
}

// confirm compares observations from the data plane with the independently read configuration.
func (n *nodeState) confirm(want Snapshot, routes []config.RouteSummary) {
	if n.RouteStatus == nil {
		return
	}
	if want.Digest == "" {
		n.Diagnostic = "配置源不可用，无法核对已上报的配置"
		return
	}
	prefix := ""
	if n.RoutePrefix != nil {
		prefix = *n.RoutePrefix
	}
	if n.Digest == want.Digest && prefix == want.RoutePrefix {
		n.State = "applied"
		return
	}
	n.State = "pending"
	if prefix != want.RoutePrefix {
		n.Differences = append(n.Differences, fmt.Sprintf("全局路径前缀：期望 %q，实际 %q", want.RoutePrefix, prefix))
	}
	if n.Digest != want.Digest {
		before := len(n.Differences)
		if n.Routes == nil {
			n.Differences = append(n.Differences, "节点未上报路由详情")
		} else {
			n.Differences = append(n.Differences, routeDifferences(routes, n.Routes)...)
		}
		if n.ServiceControls != nil {
			for _, item := range controlDiff(n.ServiceControls, want.ServiceControls) {
				n.Differences = append(n.Differences, "服务控制（实际 → 期望）："+item)
			}
		} else if len(want.ServiceControls) > 0 {
			n.Differences = append(n.Differences, "节点未上报服务控制，无法核对")
		}
		if len(n.Differences) == before {
			n.Differences = append(n.Differences, "配置摘要不同，已上报的字段无法定位具体差异")
		}
	}
}

func routeDifferences(expected, reported []config.RouteSummary) []string {
	type pair struct{ want, actual *config.RouteSummary }
	byName := make(map[string]*pair, len(expected))
	for i := range expected {
		k := expected[i].Name
		if byName[k] != nil {
			return []string{"目标配置存在同名路由，无法按名称核对"}
		}
		byName[k] = &pair{want: &expected[i]}
	}
	for i := range reported {
		k := reported[i].Name
		if byName[k] == nil {
			byName[k] = &pair{}
		}
		if byName[k].actual != nil {
			return []string{"节点上报了同名路由，无法按名称核对"}
		}
		byName[k].actual = &reported[i]
	}
	var result []string
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		entry := byName[name]
		w, a := entry.want, entry.actual
		switch {
		case w == nil:
			result = append(result, "节点额外加载路由 "+name)
		case a == nil:
			result = append(result, "节点缺少路由 "+name)
		default:
			fields := [][3]string{
				{"路径前缀", w.Prefix, a.Prefix}, {"目标服务", w.Service, a.Service}, {"超时", w.Timeout, a.Timeout},
				{"鉴权", w.Auth, a.Auth}, {"协议", w.Type, a.Type}, {"负载均衡", w.LoadBalancer, a.LoadBalancer},
				{"移除前缀", strconv.FormatBool(w.StripPrefix), strconv.FormatBool(a.StripPrefix)},
				{"限流 QPS", strconv.Itoa(w.RateLimitQPS), strconv.Itoa(a.RateLimitQPS)},
				{"限流维度", w.RateLimitKeyBy, a.RateLimitKeyBy},
				{"并发上限", strconv.Itoa(w.MaxConcurrent), strconv.Itoa(a.MaxConcurrent)},
				{"重试次数", strconv.Itoa(w.RetryCount), strconv.Itoa(a.RetryCount)},
				{"重试条件", strings.Join(w.RetryConditions, ","), strings.Join(a.RetryConditions, ",")},
				{"熔断", strconv.FormatBool(w.CircuitBreakerEnabled), strconv.FormatBool(a.CircuitBreakerEnabled)},
				{"熔断阈值", strconv.Itoa(w.CircuitBreakerThreshold), strconv.Itoa(a.CircuitBreakerThreshold)},
				{"熔断超时", w.CircuitBreakerTimeout, a.CircuitBreakerTimeout},
				{"Hosts", strings.Join(w.Hosts, ","), strings.Join(a.Hosts, ",")},
				{"Methods", strings.Join(w.Methods, ","), strings.Join(a.Methods, ",")},
				{"慢启动", w.SlowStart, a.SlowStart},
				{"流量镜像", fmt.Sprintf("%s/%.2f", w.MirrorService, w.MirrorRatio), fmt.Sprintf("%s/%.2f", a.MirrorService, a.MirrorRatio)},
				{"Gzip压缩", strconv.FormatBool(w.CompressionEnabled), strconv.FormatBool(a.CompressionEnabled)},
				{"缓存 TTL", w.CacheTTL, a.CacheTTL},
			}
			if a.CanaryServices == nil {
				if len(w.CanaryServices) > 0 {
					result = append(result, fmt.Sprintf("路由 %s · 节点未上报灰度候选，无法核对", name))
				}
			} else if !slices.Equal(w.CanaryServices, a.CanaryServices) {
				result = append(result, fmt.Sprintf("路由 %s · 灰度候选：期望 %q，实际 %q", name, w.CanaryServices, a.CanaryServices))
			}
			for _, f := range fields {
				if f[1] != f[2] {
					result = append(result, fmt.Sprintf("路由 %s · %s：期望 %q，实际 %q", name, f[0], f[1], f[2]))
				}
			}
		}
	}
	return result
}
