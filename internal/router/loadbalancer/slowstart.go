package loadbalancer

import (
	"math"
	"time"

	"github.com/goairix/gateway/internal/discovery"
)

const (
	slowStartMinFactor = 0.1
	// 当存在预热中实例时，统一将所有实例权重放大 100 倍再应用预热比例，
	// 确保默认 Weight=1 的实例也能从 10 平滑爬坡至 100（而不是被 clamp 回 1 导致失效）。
	slowStartScale = 100
)

// ApplySlowStart 根据预解析的实例注册时间与慢启动窗口，将新上线实例的有效权重从 10% 线性爬坡至 100%。
// 当 window <= 0 或快照中没有处于预热期的实例时，零分配（也不做 time.Parse 或克隆 Metadata）直接返回原快照。
func ApplySlowStart(snap discovery.InstanceSnapshot, window time.Duration, now time.Time) discovery.InstanceSnapshot {
	n := snap.Len()
	if window <= 0 || n == 0 {
		return snap
	}

	needsAdjust := false
	for i := 0; i < n; i++ {
		if _, ok := warmingAge(snap.RegisteredAtTime(i), window, now); ok {
			needsAdjust = true
			break
		}
	}
	if !needsAdjust {
		return snap
	}

	adjusted := make([]discovery.ServiceInstance, n)
	windowSec := window.Seconds()
	for i := 0; i < n; i++ {
		inst := snap.Instance(i)
		baseWeight := max(1, inst.Weight)
		scaled := baseWeight * slowStartScale
		if age, ok := warmingAge(snap.RegisteredAtTime(i), window, now); ok {
			progress := age.Seconds() / windowSec
			factor := slowStartMinFactor + (1.0-slowStartMinFactor)*progress
			effWeight := int(math.Round(float64(scaled) * factor))
			if effWeight < 1 {
				effWeight = 1
			}
			if effWeight > scaled {
				effWeight = scaled
			}
			inst.Weight = effWeight
		} else {
			inst.Weight = scaled
		}
		adjusted[i] = inst
	}
	return discovery.ViewInstances(adjusted)
}

func warmingAge(ts time.Time, window time.Duration, now time.Time) (time.Duration, bool) {
	if ts.IsZero() {
		return 0, false
	}
	age := now.Sub(ts)
	if age >= window {
		return 0, false
	}
	if age < 0 {
		age = 0
	}
	return age, true
}
