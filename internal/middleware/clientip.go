package middleware

import (
	"net"
	"net/http"
	"strings"
)

// ClientIPExtractor 根据可选的可信代理 CIDR 列表提取真实客户端 IP。
// 未配置 TrustedProxies 时仅信任 r.RemoteAddr，免疫 X-Forwarded-For 伪造。
type ClientIPExtractor struct {
	trustedNets []*net.IPNet
	trustedIPs  []net.IP
}

// NewClientIPExtractor 从 IP/CIDR 字符串列表构造客户端 IP 提取器。
func NewClientIPExtractor(trustedProxies []string) *ClientIPExtractor {
	ex := &ClientIPExtractor{}
	for _, entry := range trustedProxies {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, cidr, err := net.ParseCIDR(entry); err == nil {
			ex.trustedNets = append(ex.trustedNets, cidr)
			continue
		}
		if ip := net.ParseIP(entry); ip != nil {
			ex.trustedIPs = append(ex.trustedIPs, ip)
		}
	}
	return ex
}

func (e *ClientIPExtractor) isTrusted(ip net.IP) bool {
	if e == nil || ip == nil {
		return false
	}
	for _, cidr := range e.trustedNets {
		if cidr.Contains(ip) {
			return true
		}
	}
	for _, trusted := range e.trustedIPs {
		if trusted.Equal(ip) {
			return true
		}
	}
	return false
}

// Extract 返回标准化后的客户端 IP 字符串（不含端口）。
func (e *ClientIPExtractor) Extract(r *http.Request) string {
	remoteHost := remoteAddrHost(r.RemoteAddr)
	if e == nil || (len(e.trustedNets) == 0 && len(e.trustedIPs) == 0) {
		return remoteHost
	}
	remoteIP := net.ParseIP(remoteHost)
	if !e.isTrusted(remoteIP) {
		return remoteHost
	}

	// 从右向左遍历 X-Forwarded-For，返回首个非可信代理 IP。
	xffValues := r.Header.Values("X-Forwarded-For")
	if len(xffValues) == 0 {
		return remoteHost
	}
	var hops []string
	for _, header := range xffValues {
		for _, part := range strings.Split(header, ",") {
			if candidate := strings.TrimSpace(part); candidate != "" {
				hops = append(hops, candidate)
			}
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		ip := net.ParseIP(hops[i])
		if ip == nil {
			return remoteHost
		}
		if !e.isTrusted(ip) {
			return ip.String()
		}
	}
	return remoteHost
}

func remoteAddrHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return strings.TrimSpace(remoteAddr)
	}
	return host
}
