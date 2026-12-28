package etcd

import (
	"context"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/goairix/registry"
)

type serviceDiscovery struct {
	name   string
	done   chan struct{}
	ready  chan struct{}
	cancel context.CancelFunc
	set    *sdk.InstanceSet

	// pinned 和 subscribers 由 Registry.mu 保护。
	pinned      bool
	subscribers int

	mu     sync.RWMutex
	loaded bool // 至少成功建立过一次订阅；此后重连失败继续保留缓存供读取。
	err    error
}

// GetInstances 按服务名懒加载并建立 Watch，返回持续更新的共享实例集。
// 无可用实例返回空实例集；等待首次查询时支持 ctx 取消。
func (r *Registry) GetInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.RLock()
	d := r.discovery[serviceName]
	pinned := !r.closed && d != nil && d.pinned
	r.mu.RUnlock()
	if pinned {
		return d.waitInstances(ctx)
	}
	set, _, err := r.acquireInstances(ctx, serviceName, true)
	return set, err
}

// SubscribeInstances 共享服务的 Watch。ctx 控制首次加载，成功后调用 release 释放订阅。
// 最后一个订阅释放后停止 Watch，GetInstances 使用过的服务则持续更新至 Close。
func (r *Registry) SubscribeInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return r.acquireInstances(ctx, serviceName, false)
}

func (r *Registry) acquireInstances(ctx context.Context, serviceName string, pin bool) (*sdk.InstanceSet, func(), error) {
	r.mu.Lock()
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return nil, nil, err
	}
	if r.closed {
		r.mu.Unlock()
		return nil, nil, context.Canceled
	}
	if serviceName == "" {
		r.mu.Unlock()
		return sdk.NewInstanceSet(nil), func() {}, nil
	}
	d := r.discovery[serviceName]
	if d == nil {
		watchCtx, cancel := context.WithCancel(r.ctx)
		d = &serviceDiscovery{
			name:   serviceName,
			done:   make(chan struct{}),
			ready:  make(chan struct{}),
			cancel: cancel,
			set:    sdk.NewInstanceSet(nil),
		}
		r.discovery[serviceName] = d
		r.wg.Add(1)
		go r.discoveryLoop(watchCtx, d)
	}
	if pin {
		d.pinned = true
		r.mu.Unlock()
		set, err := d.waitInstances(ctx)
		return set, nil, err
	}
	d.subscribers++
	r.mu.Unlock()
	release := sync.OnceFunc(func() {
		r.mu.Lock()
		d.subscribers--
		if d.subscribers == 0 && !d.pinned && r.discovery[serviceName] == d {
			delete(r.discovery, serviceName)
			d.cancel()
			r.mu.Unlock()
			<-d.done
			return
		}
		r.mu.Unlock()
	})
	set, err := d.waitInstances(ctx)
	if err != nil {
		release()
		return nil, nil, err
	}
	return set, release, nil
}

func (d *serviceDiscovery) waitInstances(ctx context.Context) (*sdk.InstanceSet, error) {
	select {
	case <-d.ready:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if !d.loaded && d.err != nil {
		return nil, d.err
	}
	return d.set, nil
}

const (
	defaultRetryInitialBackoff = time.Second
	defaultRetryMaxBackoff     = 10 * time.Second
)

func (r *Registry) discoveryLoop(ctx context.Context, d *serviceDiscovery) {
	defer r.wg.Done()
	defer close(d.done)
	scope := registry.Scope{Namespace: r.opts.prefix, Protocol: registry.HTTP, Name: d.name}
	first := true
	initialBackoff := r.retryInitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = defaultRetryInitialBackoff
	}
	maxBackoff := r.retryMaxBackoff
	if maxBackoff < initialBackoff {
		maxBackoff = max(defaultRetryMaxBackoff, initialBackoff)
	}
	backoff := initialBackoff
	prevSubscribeFailed := false
	for {
		read, cancel := context.WithTimeout(ctx, r.opts.dialTimeout)
		sub, err := r.backend.Subscribe(read, scope)
		cancel()
		if err == nil {
			d.apply(sub.Initial())
		}
		d.mu.Lock()
		if err == nil {
			d.loaded = true
			d.err = nil
		} else if !d.loaded {
			// 仅在尚未完成过首次同步时暴露错误；已加载过则保留本地缓存继续服务。
			d.err = err
		}
		d.mu.Unlock()
		if first {
			close(d.ready)
			first = false
		}
		if err == nil {
			if prevSubscribeFailed {
				backoff = initialBackoff
				prevSubscribeFailed = false
			}
			closed := false
			receivedUpdate := false
			for !closed {
				select {
				case <-ctx.Done():
					sub.Close()
					return
				case snapshot, ok := <-sub.Updates():
					if !ok {
						closed = true
						continue
					}
					receivedUpdate = true
					backoff = initialBackoff
					d.apply(snapshot)
				}
			}
			sub.Close()
			if ctx.Err() != nil {
				return
			}
			if receivedUpdate {
				backoff = initialBackoff
			}
		} else {
			prevSubscribeFailed = true
		}
		// 首次加载失败或订阅通道异常关闭后，按指数退避 + 抖动重试，避免集群重连风暴。
		jitter := time.Duration(rand.Int64N(int64(backoff/4 + 1)))
		timer := time.NewTimer(backoff + jitter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (d *serviceDiscovery) apply(s registry.Snapshot) {
	if s.Err != nil && s.Instances == nil {
		return
	}
	instances := make([]sdk.ServiceInstance, 0, len(s.Instances))
	for _, v := range s.Instances {
		if v.Status != "" && v.Status != sdk.StatusUp {
			continue
		}
		host, raw, err := net.SplitHostPort(v.Address)
		if err != nil {
			continue
		}
		if v.HTTPHost != "" {
			host = v.HTTPHost
		}
		port, err := strconv.Atoi(raw)
		if err != nil {
			continue
		}
		instances = append(instances, sdk.ServiceInstance{
			Name:         v.Name,
			ID:           v.ID,
			Host:         host,
			Port:         port,
			Weight:       v.Weight,
			Version:      v.Version,
			Status:       v.Status,
			RegisteredAt: v.RegisteredAt,
			Metadata:     v.Metadata,
		})
	}
	d.set.Update(instances)
}
