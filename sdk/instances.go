package sdk

import (
	"cmp"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
)

// BalanceRule 实例选择的负载均衡规则。
type BalanceRule string

const (
	RoundRobin         BalanceRule = "round_robin"          // 轮询
	Random             BalanceRule = "random"               // 随机
	WeightedRoundRobin BalanceRule = "weighted_round_robin" // 平滑加权轮询
)

type instanceWeights struct {
	mu      sync.Mutex
	current []float64
}

type instanceSnapshot struct {
	instances []ServiceInstance
	weights   *instanceWeights
}

var emptyInstanceSnapshot instanceSnapshot

// InstanceSet 可并发使用的动态实例集，同一实例集共享负载均衡状态。
// 注册中心通过 Update 或 Apply 同步变更，调用方通过 All 和 Select 读取实例副本。
type InstanceSet struct {
	mu    sync.Mutex // 串行化写入，快照发布后保持不可变。
	state atomic.Pointer[instanceSnapshot]
	next  atomic.Uint64
}

// NewInstanceSet 创建实例集，复制传入的实例数据。
func NewInstanceSet(instances []ServiceInstance) *InstanceSet {
	set := &InstanceSet{}
	set.Update(instances)
	return set
}

func (s *InstanceSet) snapshot() *instanceSnapshot {
	if snapshot := s.state.Load(); snapshot != nil {
		return snapshot
	}
	return &emptyInstanceSnapshot
}

// Update 供服务发现实现替换全部可用实例，实例 ID 应唯一。
// 未变化的实例复用不可变元数据，实例和权重未变时保留负载均衡状态。
func (s *InstanceSet) Update(instances []ServiceInstance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.snapshot()
	if slices.EqualFunc(previous.instances, instances, equalInstance) {
		return
	}
	instances = slices.Clone(instances)
	slices.SortFunc(instances, func(a, b ServiceInstance) int { return cmp.Compare(a.ID, b.ID) })
	for i := range instances {
		index, found := slices.BinarySearchFunc(previous.instances, instances[i].ID, compareInstanceID)
		if found && equalMetadata(previous.instances[index].Metadata, instances[i].Metadata) {
			instances[i].Metadata = previous.instances[index].Metadata
		} else {
			instances[i].Metadata = maps.Clone(instances[i].Metadata)
		}
	}
	if !slices.EqualFunc(previous.instances, instances, equalInstance) {
		s.publish(instances, previous)
	}
}

// Apply 供服务发现实现原子应用一批增量变更，map 的 key 为实例 ID，nil 表示删除。
// 仅复制变化实例的元数据，返回的实例数据仍与调用方隔离。
func (s *InstanceSet) Apply(changes map[string]*ServiceInstance) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.snapshot()
	instances := previous.instances
	changed := false
	for id, update := range changes {
		index, found := slices.BinarySearchFunc(instances, id, compareInstanceID)
		var instance ServiceInstance
		if update == nil {
			if !found {
				continue
			}
		} else {
			instance = *update
			instance.ID = id
			if found && equalInstance(instances[index], instance) {
				continue
			}
		}
		if !changed {
			instances = slices.Clone(instances)
			changed = true
		}
		if update == nil {
			instances = slices.Delete(instances, index, index+1)
			continue
		}
		if found && equalMetadata(instances[index].Metadata, instance.Metadata) {
			instance.Metadata = instances[index].Metadata
		} else {
			instance.Metadata = maps.Clone(instance.Metadata)
		}
		if found {
			instances[index] = instance
		} else {
			instances = slices.Insert(instances, index, instance)
		}
	}
	if changed {
		s.publish(instances, previous)
	}
}

// 调用方持有 s.mu，所有已发布快照及其中的 Metadata 都保持不可变。
func (s *InstanceSet) publish(instances []ServiceInstance, previous *instanceSnapshot) {
	if len(instances) == 0 {
		s.state.Store(nil)
		return
	}
	weights := previous.weights
	if !slices.EqualFunc(previous.instances, instances, func(a, b ServiceInstance) bool {
		return a.ID == b.ID && a.Weight == b.Weight
	}) {
		weights = &instanceWeights{current: make([]float64, len(instances))}
	}
	s.state.Store(&instanceSnapshot{instances: instances, weights: weights})
}

// All 返回当前全部可用实例的深拷贝，空集合返回非 nil 的空列表。
func (s *InstanceSet) All() []ServiceInstance {
	instances := s.snapshot().instances
	result := make([]ServiceInstance, len(instances))
	for i, instance := range instances {
		instance.Metadata = maps.Clone(instance.Metadata)
		result[i] = instance
	}
	return result
}

// Select 选择一个实例并返回深拷贝，省略规则时默认轮询，空集合返回 nil, nil。
// 最多指定一个规则，不支持的规则返回错误；加权轮询中非正权重按 1 处理。
func (s *InstanceSet) Select(rules ...BalanceRule) (*ServiceInstance, error) {
	if len(rules) > 1 {
		return nil, fmt.Errorf("最多指定一个负载均衡规则")
	}
	rule := RoundRobin
	if len(rules) == 1 {
		rule = rules[0]
	}
	if rule != RoundRobin && rule != Random && rule != WeightedRoundRobin {
		return nil, fmt.Errorf("不支持的负载均衡规则 %q", rule)
	}
	snapshot := s.snapshot()
	if len(snapshot.instances) == 0 {
		return nil, nil
	}
	index := 0
	switch rule {
	case RoundRobin:
		index = int((s.next.Add(1) - 1) % uint64(len(snapshot.instances)))
	case Random:
		index = rand.IntN(len(snapshot.instances))
	case WeightedRoundRobin:
		weights := snapshot.weights
		weights.mu.Lock()
		// 浮点累积避免多个大权重求和时溢出。
		var total float64
		for i, instance := range snapshot.instances {
			weight := float64(max(instance.Weight, 1))
			weights.current[i] += weight
			total += weight
			if weights.current[i] > weights.current[index] {
				index = i
			}
		}
		weights.current[index] -= total
		weights.mu.Unlock()
	}
	instance := snapshot.instances[index]
	instance.Metadata = maps.Clone(instance.Metadata)
	return &instance, nil
}

func compareInstanceID(instance ServiceInstance, id string) int {
	return cmp.Compare(instance.ID, id)
}

func equalInstance(a, b ServiceInstance) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Host == b.Host && a.Port == b.Port &&
		a.Weight == b.Weight && a.Version == b.Version && equalMetadata(a.Metadata, b.Metadata)
}

func equalMetadata(a, b map[string]string) bool {
	return (a == nil) == (b == nil) && maps.Equal(a, b)
}
