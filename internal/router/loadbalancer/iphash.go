package loadbalancer

import (
	"errors"
	"net"
	"net/http"

	"github.com/goairix/gateway/internal/discovery"
)

// IPHash 基于客户端 IP 哈希的负载均衡策略
// 相同 IP 始终路由到同一实例，保证会话粘性
type IPHash struct {
	extractIP func(*http.Request) string
}

// NewIPHash 创建一个新的 IP 哈希负载均衡器。可传入自定义客户端 IP 提取函数（如支持可信代理）。
func NewIPHash(extractor ...func(*http.Request) string) *IPHash {
	h := &IPHash{}
	if len(extractor) > 0 {
		h.extractIP = extractor[0]
	}
	return h
}

// Select 根据客户端 IP 的 FNV-32a 哈希值选择实例
func (h *IPHash) Select(instances []discovery.ServiceInstance, req *http.Request) (*discovery.ServiceInstance, error) {
	return h.SelectSnapshot(discovery.ViewInstances(instances), req)
}

// SelectSnapshot 从只读快照中选择实例（零堆分配内联 FNV-32a）。
func (h *IPHash) SelectSnapshot(instances discovery.InstanceSnapshot, req *http.Request) (*discovery.ServiceInstance, error) {
	if instances.Len() == 0 {
		return nil, errors.New("没有可用的服务实例")
	}

	var ip string
	if h.extractIP != nil {
		ip = h.extractIP(req)
	} else {
		ip = extractIP(req.RemoteAddr)
	}

	hash := fnv32aString(ip)
	idx := int(hash % uint32(instances.Len()))
	selected := instances.Instance(idx)
	return &selected, nil
}

// fnv32aString 零分配计算 FNV-1a 32-bit 哈希，与 hash/fnv.New32a 结果完全一致。
func fnv32aString(s string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	var h uint32 = offset32
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= prime32
	}
	return h
}

func extractIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}
