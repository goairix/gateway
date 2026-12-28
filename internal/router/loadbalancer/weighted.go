package loadbalancer

import (
	"errors"
	"net/http"
	"sync"

	"github.com/goairix/gateway/internal/discovery"
)

// weightedInstance 记录平滑加权轮询所需的每个实例状态
type weightedInstance struct {
	index         int
	currentWeight int
}

// WeightedRoundRobin 平滑加权轮询负载均衡策略（Nginx 风格）
// 算法: 每次选择当前权重最高的实例，选中后减去总权重；其余实例各加上自身有效权重
type WeightedRoundRobin struct {
	mu      sync.Mutex
	weights map[string]*weightedInstance // key 为实例 ID
}

// NewWeightedRoundRobin 创建一个新的平滑加权轮询负载均衡器
func NewWeightedRoundRobin() *WeightedRoundRobin {
	return &WeightedRoundRobin{
		weights: make(map[string]*weightedInstance),
	}
}

// Select 使用平滑加权轮询算法从实例列表中选择一个实例
func (w *WeightedRoundRobin) Select(instances []discovery.ServiceInstance, req *http.Request) (*discovery.ServiceInstance, error) {
	return w.SelectSnapshot(discovery.ViewInstances(instances), req)
}

// SelectSnapshot 从只读快照中选择实例。
func (w *WeightedRoundRobin) SelectSnapshot(instances discovery.InstanceSnapshot, req *http.Request) (*discovery.ServiceInstance, error) {
	if instances.Len() == 0 {
		return nil, errors.New("没有可用的服务实例")
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	totalWeight := 0
	var best *weightedInstance
	for i := 0; i < instances.Len(); i++ {
		id := instances.ID(i)
		wi := w.weights[id]
		if wi == nil {
			wi = &weightedInstance{}
			w.weights[id] = wi
		}
		wi.index = i
		weight := max(1, instances.Weight(i))
		wi.currentWeight += weight
		totalWeight += weight
		if best == nil || wi.currentWeight > best.currentWeight {
			best = wi
		}
	}

	// 活跃实例的索引已更新；直接按索引核对，避免每次选择分配临时 ID 集合。
	for id, wi := range w.weights {
		if wi.index >= instances.Len() || instances.ID(wi.index) != id {
			delete(w.weights, id)
		}
	}
	best.currentWeight -= totalWeight
	selected := instances.Instance(best.index)
	return &selected, nil
}

// SelectSnapshotExcluding 在故障转移/重试场景下跳过已尝试实例，同时保留其余实例的平滑加权状态不被清空。
func (w *WeightedRoundRobin) SelectSnapshotExcluding(instances discovery.InstanceSnapshot, exclude map[string]struct{}) (*discovery.ServiceInstance, error) {
	if instances.Len() == 0 {
		return nil, errors.New("没有可用的服务实例")
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	totalWeight := 0
	var best *weightedInstance
	bestIdx := -1
	for i := 0; i < instances.Len(); i++ {
		id := instances.ID(i)
		if _, skip := exclude[id]; skip {
			continue
		}
		wi := w.weights[id]
		if wi == nil {
			wi = &weightedInstance{}
			w.weights[id] = wi
		}
		wi.index = i
		weight := max(1, instances.Weight(i))
		wi.currentWeight += weight
		totalWeight += weight
		if best == nil || wi.currentWeight > best.currentWeight {
			best = wi
			bestIdx = i
		}
	}
	if best == nil || bestIdx < 0 {
		return nil, errors.New("没有可用的备用服务实例")
	}
	best.currentWeight -= totalWeight
	selected := instances.Instance(bestIdx)
	return &selected, nil
}
