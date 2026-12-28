package loadbalancer

import (
	"math"
	"time"

	"github.com/goairix/gateway/discovery"
)

const slowStartMinFactor = 0.1

// ApplySlowStart 根据实例的 RegisteredAt（RFC3339 / RFC3339Nano）与慢启动窗口，
// 将新上线实例的有效权重从 10% 线性爬坡至 100%。
// 当 window <= 0 或快照中没有处于预热期的实例时，零分配直接返回原快照。
func ApplySlowStart(snap discovery.InstanceSnapshot, window time.Duration, now time.Time) discovery.InstanceSnapshot {
	n := snap.Len()
	if window <= 0 || n == 0 {
		return snap
	}

	needsAdjust := false
	for i := 0; i < n; i++ {
		if _, ok := warmingAge(snap.Instance(i).RegisteredAt, window, now); ok {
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
		if age, ok := warmingAge(inst.RegisteredAt, window, now); ok {
			baseWeight := max(1, inst.Weight)
			progress := age.Seconds() / windowSec
			factor := slowStartMinFactor + (1.0-slowStartMinFactor)*progress
			effWeight := int(math.Round(float64(baseWeight) * factor))
			if effWeight < 1 {
				effWeight = 1
			}
			if effWeight > baseWeight {
				effWeight = baseWeight
			}
			inst.Weight = effWeight
		}
		adjusted[i] = inst
	}
	return discovery.ViewInstances(adjusted)
}

func warmingAge(registeredAt string, window time.Duration, now time.Time) (time.Duration, bool) {
	if registeredAt == "" {
		return 0, false
	}
	ts, err := time.Parse(time.RFC3339Nano, registeredAt)
	if err != nil {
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
