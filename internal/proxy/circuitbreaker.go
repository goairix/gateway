package proxy

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goairix/gateway/internal/metrics"
)

const (
	breakerMaxEntries    = 4096
	breakerIdleEvictTTL  = 10 * time.Minute
	breakerPruneInterval = 2 * time.Minute
)

// CircuitState 熔断器状态
type CircuitState int

const (
	StateClosed   CircuitState = iota // 关闭（正常通过）
	StateOpen                         // 打开（拒绝请求）
	StateHalfOpen                     // 半开（允许探测请求）
)

// String 返回熔断器状态的标准指标标签值。
func (s CircuitState) String() string {
	switch s {
	case StateOpen:
		return "open"
	case StateHalfOpen:
		return "half_open"
	default:
		return "closed"
	}
}

// ErrCircuitOpen 熔断器处于打开状态时返回的错误
var ErrCircuitOpen = errors.New("熔断器已打开")

// CircuitBreaker 按服务实例维度的熔断器
type CircuitBreaker struct {
	mu          sync.Mutex
	state       CircuitState
	failures    int
	threshold   int           // 触发熔断的失败次数阈值
	timeout     time.Duration // 从打开到半开的等待时间
	lastFailure time.Time
	lastAccess  time.Time
	probing     bool // 半开状态下是否已有探测请求在进行
	onChange    func(CircuitState)

	cfgThreshold atomic.Int64 // 无锁快路径检测配置是否变化，避免每请求重复锁 cb.mu
	cfgTimeout   atomic.Int64
}

// NewCircuitBreaker 创建熔断器实例
func NewCircuitBreaker(threshold int, timeout time.Duration) *CircuitBreaker {
	if threshold <= 0 {
		threshold = 5
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cb := &CircuitBreaker{
		state:      StateClosed,
		threshold:  threshold,
		timeout:    timeout,
		lastAccess: time.Now(),
	}
	cb.cfgThreshold.Store(int64(threshold))
	cb.cfgTimeout.Store(int64(timeout))
	return cb
}

// UpdateConfig 支持热更新时动态调整已有熔断器的阈值与超时参数（未变化时零锁快路径返回）。
func (cb *CircuitBreaker) UpdateConfig(threshold int, timeout time.Duration) {
	if threshold <= 0 {
		threshold = 5
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if cb.cfgThreshold.Load() == int64(threshold) && cb.cfgTimeout.Load() == int64(timeout) {
		return
	}
	cb.mu.Lock()
	cb.threshold = threshold
	cb.timeout = timeout
	cb.cfgThreshold.Store(int64(threshold))
	cb.cfgTimeout.Store(int64(timeout))
	cb.mu.Unlock()
}

// Allow 检查是否允许请求通过
func (cb *CircuitBreaker) Allow() error {
	cb.mu.Lock()
	cb.lastAccess = time.Now()
	var changed bool
	var newState CircuitState
	switch cb.state {
	case StateClosed:
		cb.mu.Unlock()
		return nil
	case StateOpen:
		if time.Since(cb.lastFailure) > cb.timeout {
			cb.state = StateHalfOpen
			cb.probing = true
			changed = true
			newState = StateHalfOpen
			cb.mu.Unlock()
			if changed && cb.onChange != nil {
				cb.onChange(newState)
			}
			return nil
		}
		cb.mu.Unlock()
		return ErrCircuitOpen
	case StateHalfOpen:
		if cb.probing {
			cb.mu.Unlock()
			return ErrCircuitOpen
		}
		cb.probing = true
		cb.mu.Unlock()
		return nil
	}
	cb.mu.Unlock()
	return nil
}

// ReleaseProbe 在半开探测请求因客户端取消或 panic 中止（未调用 RecordSuccess/RecordFailure）时释放探测锁，避免永久卡死。
func (cb *CircuitBreaker) ReleaseProbe() {
	cb.mu.Lock()
	if cb.state == StateHalfOpen && cb.probing {
		cb.probing = false
	}
	cb.mu.Unlock()
}

// RecordSuccess 记录请求成功，重置熔断器
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	cb.lastAccess = time.Now()
	changed := cb.state != StateClosed
	cb.failures = 0
	cb.probing = false
	cb.state = StateClosed
	cb.mu.Unlock()
	if changed && cb.onChange != nil {
		cb.onChange(StateClosed)
	}
}

// RecordFailure 记录请求失败
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	now := time.Now()
	cb.lastAccess = now
	cb.failures++
	cb.lastFailure = now
	cb.probing = false
	var changed bool
	if cb.state == StateHalfOpen || cb.failures >= cb.threshold {
		changed = cb.state != StateOpen
		cb.state = StateOpen
	}
	cb.mu.Unlock()
	if changed && cb.onChange != nil {
		cb.onChange(StateOpen)
	}
}

// State 获取当前熔断器状态
func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.state
}

type breakerKey struct {
	service    string
	instanceID string
}

// BreakerPool 维护按 (service, instanceID) 维度的有界熔断器池，支持热更新参数同步与空闲清理。
type BreakerPool struct {
	mu        sync.RWMutex
	breakers  map[breakerKey]*CircuitBreaker
	nextPrune time.Time
}

// NewBreakerPool 创建熔断器池。
func NewBreakerPool() *BreakerPool {
	return &BreakerPool{
		breakers:  make(map[breakerKey]*CircuitBreaker),
		nextPrune: time.Now().Add(breakerPruneInterval),
	}
}

// Get 获取或创建指定服务实例对应的熔断器，并在配置热更新后同步最新阈值与超时。
func (p *BreakerPool) Get(service, instanceID string, threshold int, timeout time.Duration) *CircuitBreaker {
	key := breakerKey{service: service, instanceID: instanceID}
	p.mu.RLock()
	cb := p.breakers[key]
	p.mu.RUnlock()
	if cb != nil {
		cb.UpdateConfig(threshold, timeout)
		return cb
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if cb = p.breakers[key]; cb != nil {
		cb.UpdateConfig(threshold, timeout)
		return cb
	}

	now := time.Now()
	if !now.Before(p.nextPrune) || len(p.breakers) >= breakerMaxEntries {
		p.pruneLocked(now)
	}
	if len(p.breakers) >= breakerMaxEntries {
		p.evictOldestClosedLocked()
	}

	cb = NewCircuitBreaker(threshold, timeout)
	cb.onChange = func(state CircuitState) {
		metrics.SetCircuitBreakerState(service, state.String())
	}
	metrics.SetCircuitBreakerState(service, StateClosed.String())
	p.breakers[key] = cb
	return cb
}

func (p *BreakerPool) pruneLocked(now time.Time) {
	for k, cb := range p.breakers {
		cb.mu.Lock()
		evict := cb.state == StateClosed && now.Sub(cb.lastAccess) > breakerIdleEvictTTL
		cb.mu.Unlock()
		if evict {
			delete(p.breakers, k)
		}
	}
	p.nextPrune = now.Add(breakerPruneInterval)
}

func (p *BreakerPool) evictOldestClosedLocked() {
	var oldestKey breakerKey
	var oldestTime time.Time
	found := false
	for k, cb := range p.breakers {
		cb.mu.Lock()
		isClosed := cb.state == StateClosed
		last := cb.lastAccess
		cb.mu.Unlock()
		if isClosed && (!found || last.Before(oldestTime)) {
			oldestKey = k
			oldestTime = last
			found = true
		}
	}
	if found {
		delete(p.breakers, oldestKey)
	}
}

// BreakerSnapshot 描述单个服务实例的实时熔断器状态，供状态端点与管理端展示。
type BreakerSnapshot struct {
	Service    string `json:"service"`
	InstanceID string `json:"instance_id"`
	State      string `json:"state"`
	Failures   int    `json:"failures"`
	Threshold  int    `json:"threshold"`
}

// Snapshot 返回当前所有已初始化熔断器的有序状态快照。
func (p *BreakerPool) Snapshot() []BreakerSnapshot {
	p.mu.RLock()
	out := make([]BreakerSnapshot, 0, len(p.breakers))
	for k, cb := range p.breakers {
		cb.mu.Lock()
		state := cb.state
		if state == StateOpen && time.Since(cb.lastFailure) > cb.timeout {
			state = StateHalfOpen
		}
		out = append(out, BreakerSnapshot{
			Service:    k.service,
			InstanceID: k.instanceID,
			State:      state.String(),
			Failures:   cb.failures,
			Threshold:  cb.threshold,
		})
		cb.mu.Unlock()
	}
	p.mu.RUnlock()
	slices.SortFunc(out, func(a, b BreakerSnapshot) int {
		if c := strings.Compare(a.Service, b.Service); c != 0 {
			return c
		}
		return strings.Compare(a.InstanceID, b.InstanceID)
	})
	return out
}
