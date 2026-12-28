package loadbalancer

import (
	"errors"
	"net/http"
	"sync"

	"github.com/goairix/gateway/internal/discovery"
)

type instanceKey struct {
	service string
	id      string
}

// LeastConn 将请求路由到当前活跃连接数最少的实例。
type LeastConn struct {
	mu       sync.Mutex
	counters map[instanceKey]int64
}

// NewLeastConn 创建最少连接负载均衡器。
func NewLeastConn() *LeastConn {
	return &LeastConn{counters: make(map[instanceKey]int64)}
}

// IncrConn 增加 Select 所使用的实例连接计数。
func (lc *LeastConn) IncrConn(id string) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	lc.counters[instanceKey{id: id}]++
}

// DecrConn 减少 Select 所使用的实例连接计数。
func (lc *LeastConn) DecrConn(id string) {
	lc.decrement(instanceKey{id: id})
}

func (lc *LeastConn) decrement(key instanceKey) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if cur := lc.counters[key]; cur <= 1 {
		delete(lc.counters, key)
	} else {
		lc.counters[key] = cur - 1
	}
}

// Select 按手动维护的连接计数选择实例。
func (lc *LeastConn) Select(instances []discovery.ServiceInstance, req *http.Request) (*discovery.ServiceInstance, error) {
	return lc.SelectSnapshot(discovery.ViewInstances(instances), req)
}

// SelectSnapshot 从只读快照中选择实例。
func (lc *LeastConn) SelectSnapshot(instances discovery.InstanceSnapshot, req *http.Request) (*discovery.ServiceInstance, error) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return lc.selectLocked("", instances)
}

// Acquire 在选择实例的同时计入活跃连接，调用方必须在请求完成时释放一次。
func (lc *LeastConn) Acquire(service string, instances discovery.InstanceSnapshot) (*discovery.ServiceInstance, func(), error) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	inst, err := lc.selectLocked(service, instances)
	if err != nil {
		return nil, nil, err
	}
	key := instanceKey{service: service, id: inst.ID}
	lc.counters[key]++
	return inst, func() { lc.decrement(key) }, nil
}

func (lc *LeastConn) selectLocked(service string, instances discovery.InstanceSnapshot) (*discovery.ServiceInstance, error) {
	if instances.Len() == 0 {
		return nil, errors.New("没有可用的服务实例")
	}
	best := 0
	bestCount := lc.counters[instanceKey{service, instances.ID(0)}]
	for i := 1; i < instances.Len(); i++ {
		count := lc.counters[instanceKey{service, instances.ID(i)}]
		if count < bestCount {
			best, bestCount = i, count
		}
	}
	selected := instances.Instance(best)
	return &selected, nil
}
