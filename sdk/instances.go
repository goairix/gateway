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
	current []float64     // 仅非等权重时使用。
	next    atomic.Uint64 // 等权重时单独轮询。
	cycle   []uint16      // 按实际选择顺序记录，填满后循环读取。
	cursor  int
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
	type change struct {
		id     string
		index  int
		found  bool
		update *ServiceInstance
	}
	// 先对旧快照定位，跳过重复事件。单项变更直接使用栈上的空间。
	pending := make([]change, 0, 1)
	size := len(previous.instances)
	for id, update := range changes {
		index, found := slices.BinarySearchFunc(previous.instances, id, compareInstanceID)
		if update == nil {
			if !found {
				continue
			}
			size--
		} else if found {
			instance := *update
			instance.ID = id
			if equalInstance(previous.instances[index], instance) {
				continue
			}
		} else {
			size++
		}
		if len(pending) == 1 {
			pending = slices.Grow(pending, len(changes)-1)
		}
		pending = append(pending, change{id, index, found, update})
	}
	if len(pending) == 0 {
		return
	}
	if size == 0 {
		s.state.Store(nil)
		return
	}
	if len(pending) > 1 {
		slices.SortFunc(pending, func(a, b change) int { return cmp.Compare(a.id, b.id) })
	}
	instances := make([]ServiceInstance, 0, size)
	start := 0
	for _, change := range pending {
		instances = append(instances, previous.instances[start:change.index]...)
		start = change.index
		if change.found {
			start++
		}
		if change.update != nil {
			instance := *change.update
			instance.ID = change.id
			if change.found && equalMetadata(previous.instances[change.index].Metadata, instance.Metadata) {
				instance.Metadata = previous.instances[change.index].Metadata
			} else {
				instance.Metadata = maps.Clone(instance.Metadata)
			}
			instances = append(instances, instance)
		}
	}
	instances = append(instances, previous.instances[start:]...)
	s.publish(instances, previous)
}

// 调用方持有 s.mu，所有已发布快照及其中的 Metadata 都保持不可变。
func (s *InstanceSet) publish(instances []ServiceInstance, previous *instanceSnapshot) {
	if len(instances) == 0 {
		s.state.Store(nil)
		return
	}
	weights := previous.weights
	if !slices.EqualFunc(previous.instances, instances, func(a, b ServiceInstance) bool {
		return a.ID == b.ID && max(a.Weight, 1) == max(b.Weight, 1)
	}) {
		weights = &instanceWeights{}
		firstWeight := max(instances[0].Weight, 1)
		for i := 1; i < len(instances); i++ {
			if max(instances[i].Weight, 1) != firstWeight {
				weights.current = make([]float64, len(instances))
				break
			}
		}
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
	instance, err := s.selectInstance(rules)
	if instance == nil {
		return nil, err
	}
	result := *instance
	result.Metadata = maps.Clone(result.Metadata)
	return &result, nil
}

// SelectEndpoint 选择实例并仅返回主机与端口。规则和轮询进度与 Select 共享，空集合返回 ok=false。
func (s *InstanceSet) SelectEndpoint(rules ...BalanceRule) (host string, port int, ok bool, err error) {
	instance, err := s.selectInstance(rules)
	if instance == nil {
		return "", 0, false, err
	}
	return instance.Host, instance.Port, true, nil
}

func (s *InstanceSet) selectInstance(rules []BalanceRule) (*ServiceInstance, error) {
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
		index = snapshot.weights.selectIndex(snapshot.instances)
	}
	return &snapshot.instances[index], nil
}

func (w *instanceWeights) selectIndex(instances []ServiceInstance) int {
	if w.current == nil {
		return int((w.next.Add(1) - 1) % uint64(len(instances)))
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cycle == nil {
		w.cycle = make([]uint16, 0, boundedWeightPeriod(instances))
	}
	if len(w.cycle) > 0 && len(w.cycle) == cap(w.cycle) {
		index := int(w.cycle[w.cursor])
		w.cursor = (w.cursor + 1) % len(w.cycle)
		return index
	}
	// 浮点累积避免多个大权重求和时溢出。
	var total float64
	index := 0
	for i, instance := range instances {
		weight := float64(max(instance.Weight, 1))
		w.current[i] += weight
		total += weight
		if w.current[i] > w.current[index] {
			index = i
		}
	}
	w.current[index] -= total
	if cap(w.cycle) > 0 {
		w.cycle = append(w.cycle, uint16(index))
		// 浮点舍入可能使理论周期结束时未回到起点，仅重放已验证的周期。
		if len(w.cycle) == cap(w.cycle) && slices.ContainsFunc(w.current, func(v float64) bool { return v != 0 }) {
			w.cycle = []uint16{}
		}
	}
	return index
}

// 每个加权状态最多缓存 8 KiB。周期为有效权重除以最大公因数后之和。
func boundedWeightPeriod(instances []ServiceInstance) int {
	const limit = 4096
	if len(instances) > limit {
		return 0
	}
	divisor := max(instances[0].Weight, 1)
	for i := 1; i < len(instances) && divisor > 1; i++ {
		n := max(instances[i].Weight, 1)
		for n != 0 {
			divisor, n = n, divisor%n
		}
	}
	period := 0
	for _, instance := range instances {
		count := max(instance.Weight, 1) / divisor
		if count > limit-period {
			return 0
		}
		period += count
	}
	return period
}

func compareInstanceID(instance ServiceInstance, id string) int {
	return cmp.Compare(instance.ID, id)
}

func equalInstance(a, b ServiceInstance) bool {
	return a.ID == b.ID && a.Name == b.Name && a.Host == b.Host && a.Port == b.Port &&
		a.Weight == b.Weight && a.Version == b.Version && a.Status == b.Status &&
		a.RegisteredAt.Equal(b.RegisteredAt) && equalMetadata(a.Metadata, b.Metadata)
}

func equalMetadata(a, b map[string]string) bool {
	return (a == nil) == (b == nil) && maps.Equal(a, b)
}
