package etcd

import (
	"context"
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

	mu  sync.RWMutex
	err error
}

// GetInstances 按服务名懒加载并建立 Watch，返回持续更新的共享实例集。
// 无可用实例返回空实例集；等待首次查询时支持 ctx 取消。
func (r *Registry) GetInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, error) {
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
	if d.err != nil {
		return nil, d.err
	}
	return d.set, nil
}

func (r *Registry) discoveryLoop(ctx context.Context, d *serviceDiscovery) {
	defer r.wg.Done()
	defer close(d.done)
	scope := registry.Scope{Namespace: r.opts.prefix, Protocol: registry.HTTP, Name: d.name}
	first := true
	for {
		read, cancel := context.WithTimeout(ctx, r.opts.dialTimeout)
		sub, err := r.backend.Subscribe(read, scope)
		cancel()
		if err == nil {
			d.apply(sub.Initial())
		}
		d.mu.Lock()
		d.err = err
		d.mu.Unlock()
		if first {
			close(d.ready)
			first = false
		}
		if err == nil {
			defer sub.Close()
			for {
				select {
				case <-ctx.Done():
					return
				case snapshot, ok := <-sub.Updates():
					if !ok {
						return
					}
					d.apply(snapshot)
				}
			}
		}
		// GetInstances 保留首次加载错误，后台重试直到取得可用快照。
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (d *serviceDiscovery) apply(s registry.Snapshot) {
	if s.Err != nil && s.Instances == nil {
		return
	}
	instances := make([]sdk.ServiceInstance, 0, len(s.Instances))
	for _, v := range s.Instances {
		if v.Status != "" && v.Status != "up" {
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
		instances = append(instances, sdk.ServiceInstance{Name: v.Name, ID: v.ID, Host: host, Port: port, Weight: v.Weight, Version: v.Version, Metadata: v.Metadata})
	}
	d.set.Update(instances)
}
