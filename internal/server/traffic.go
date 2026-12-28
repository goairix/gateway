package server

import (
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goairix/gateway/internal/middleware"
)

const (
	trafficInterval = 15 * time.Second
	trafficSlots    = 61 // Sixty completed intervals plus the current one.
)

type TrafficBucket struct {
	Start      time.Time `json:"start"`
	Requests   int64     `json:"requests"`
	Errors     int64     `json:"errors"`
	DurationMS float64   `json:"duration_ms"`
}

type TrafficSnapshot struct {
	StartedAt time.Time       `json:"started_at"`
	Active    int64           `json:"active"`
	Total     int64           `json:"total"`
	Errors    int64           `json:"errors"`
	Buckets   []TrafficBucket `json:"buckets"`
}

type trafficHistory struct {
	startedAt time.Time
	shards    [16]trafficShard
}

type trafficShard struct {
	active        atomic.Int64
	mu            sync.Mutex
	total, errors int64
	buckets       [trafficSlots]TrafficBucket
}

func (h *trafficShard) RequestStarted() { h.active.Add(1) }

// Select once so both events for a stream stay on the same counter shard.
func (h *trafficHistory) accessLog(next http.Handler) http.Handler {
	var handlers [len(h.shards)]http.Handler
	for i := range handlers {
		handlers[i] = middleware.NewAccessLogWithTraffic(&h.shards[i])(next)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers[rand.IntN(len(handlers))].ServeHTTP(w, r)
	})
}

func bucketSlot(t time.Time) int64 {
	return (t.Unix() / int64(trafficInterval/time.Second)) % trafficSlots
}

func (h *trafficShard) RequestFinished(code int, end time.Time, elapsed time.Duration) {
	start := end.UTC().Truncate(trafficInterval)
	failed := code >= 500 && code < 600
	h.mu.Lock()
	defer h.mu.Unlock()
	h.active.Add(-1)
	h.total++
	if failed {
		h.errors++
	}
	b := &h.buckets[bucketSlot(start)]
	// A delayed completion cannot replace a newer rotation of its slot.
	if b.Start.After(start) {
		return
	}
	if b.Start != start {
		*b = TrafficBucket{Start: start}
	}
	b.Requests++
	if failed {
		b.Errors++
	}
	b.DurationMS += float64(elapsed) / float64(time.Millisecond)
}

// Traffic reports lifetime totals and 15-second completion buckets for the past fifteen minutes and the current interval, oldest first.
// It returns an empty snapshot when admin traffic collection is disabled.
func (s *Server) Traffic() TrafficSnapshot {
	if history := s.handler.Load().traffic; history != nil {
		return history.snapshot(time.Now())
	}
	return TrafficSnapshot{}
}

func (h *trafficHistory) snapshot(now time.Time) TrafficSnapshot {
	last := now.UTC().Truncate(trafficInterval)
	first := last.Add(-(trafficSlots - 1) * trafficInterval)
	if startup := h.startedAt.Truncate(trafficInterval); first.Before(startup) {
		first = startup
	}
	result := TrafficSnapshot{StartedAt: h.startedAt, Buckets: make([]TrafficBucket, 0, trafficSlots)}
	for t := first; !t.After(last); t = t.Add(trafficInterval) {
		result.Buckets = append(result.Buckets, TrafficBucket{Start: t})
	}
	for i := range h.shards {
		shard := &h.shards[i]
		shard.mu.Lock()
		result.Active += shard.active.Load()
		result.Total += shard.total
		result.Errors += shard.errors
		for j := range result.Buckets {
			bucket := &result.Buckets[j]
			sample := shard.buckets[bucketSlot(bucket.Start)]
			if sample.Start == bucket.Start {
				bucket.Requests += sample.Requests
				bucket.Errors += sample.Errors
				bucket.DurationMS += sample.DurationMS
			}
		}
		shard.mu.Unlock()
	}
	return result
}
