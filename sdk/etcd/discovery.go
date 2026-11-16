package etcd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/dysodeng/gateway/sdk"
	clientv3 "go.etcd.io/etcd/client/v3"
)

type serviceDiscovery struct {
	name   string
	prefix string
	ready  chan struct{}
	cancel context.CancelFunc
	set    *sdk.InstanceSet

	mu        sync.RWMutex
	instances map[string]sdk.ServiceInstance
	err       error
}

// GetInstances 按服务名懒加载并建立 Watch，返回持续更新的共享实例集。
// 无可用实例返回空实例集；等待首次查询时支持 ctx 取消。
func (r *Registry) GetInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	d, closed := r.discovery[serviceName], r.closed
	r.mu.RUnlock()
	if closed {
		return nil, context.Canceled
	}
	if serviceName == "" {
		return sdk.NewInstanceSet(nil), nil
	}
	if d == nil {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, context.Canceled
		}
		d = r.discovery[serviceName]
		if d == nil {
			watchCtx, cancel := context.WithCancel(r.client.Ctx())
			d = &serviceDiscovery{
				name:   serviceName,
				prefix: r.opts.prefix + serviceName + "/",
				ready:  make(chan struct{}),
				cancel: cancel,
				set:    sdk.NewInstanceSet(nil),
			}
			if r.discovery == nil {
				r.discovery = make(map[string]*serviceDiscovery)
			}
			r.discovery[serviceName] = d
			// 与 Close 共用锁，确保 Wait 开始后不会再添加后台任务。
			r.discoveryWG.Add(1)
			go r.discoveryLoop(watchCtx, d)
		}
		r.mu.Unlock()
	}

	select {
	case <-d.ready:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.err != nil {
		return nil, d.err
	}
	return d.set, nil
}

func (r *Registry) discoveryLoop(ctx context.Context, d *serviceDiscovery) {
	defer r.discoveryWG.Done()
	initial := true
	timeout := r.opts.dialTimeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	for {
		queryCtx, cancel := context.WithTimeout(ctx, timeout)
		resp, err := r.client.Get(queryCtx, d.prefix, clientv3.WithPrefix())
		cancel()
		if err == nil {
			instances := make(map[string]sdk.ServiceInstance)
			for _, kv := range resp.Kvs {
				d.updateCache(instances, string(kv.Key), kv.Value)
			}
			d.mu.Lock()
			d.instances, d.err = instances, nil
			d.publishInstances()
			d.mu.Unlock()
		} else {
			d.mu.Lock()
			// 已有快照时保留缓存，查询故障由后台限速重试。
			if d.instances == nil {
				d.err = fmt.Errorf("查询 etcd 服务 %q 实例失败: %w", d.name, err)
			}
			d.mu.Unlock()
			slog.WarnContext(ctx, "同步服务发现缓存失败", "service", d.name, "error", err)
		}
		if initial {
			close(d.ready)
			initial = false
		}
		if err == nil {
			r.watchDiscovery(ctx, d, resp.Header.Revision+1)
		}
		if !r.sleepOrDone(ctx, time.Second) {
			return
		}
	}
}

func (r *Registry) watchDiscovery(ctx context.Context, d *serviceDiscovery, revision int64) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// 从快照下一版本开始，覆盖 Get 与 Watch 建立之间发生的变更。
	ch := r.client.Watch(ctx, d.prefix, clientv3.WithPrefix(), clientv3.WithRev(revision))
	for {
		select {
		case <-ctx.Done():
			return
		case resp, ok := <-ch:
			if !ok {
				return
			}
			if err := resp.Err(); err != nil {
				slog.WarnContext(ctx, "服务发现 Watch 中断，重新同步缓存", "service", d.name, "error", err)
				return
			}
			d.applyEvents(resp.Events)
		}
	}
}

func (d *serviceDiscovery) applyEvents(events []*clientv3.Event) {
	if len(events) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	changes := make(map[string]*sdk.ServiceInstance, len(events))
	for _, ev := range events {
		value := ev.Kv.Value
		if ev.Type == clientv3.EventTypeDelete {
			value = nil
		}
		id := d.updateCache(d.instances, string(ev.Kv.Key), value)
		if id == "" {
			continue
		}
		changes[id] = nil
		if instance, ok := d.instances[id]; ok {
			changes[id] = &instance
		}
	}
	d.set.Apply(changes)
}

// 调用方持有 d.mu，确保发布的实例集与缓存一致。
func (d *serviceDiscovery) publishInstances() {
	instances := make([]sdk.ServiceInstance, 0, len(d.instances))
	for _, instance := range d.instances {
		instances = append(instances, instance)
	}
	d.set.Update(instances)
}

func (d *serviceDiscovery) updateCache(instances map[string]sdk.ServiceInstance, key string, data []byte) string {
	id, ok := strings.CutPrefix(key, d.prefix)
	if !ok || id == "" {
		return ""
	}
	delete(instances, id)
	if len(data) == 0 {
		return id
	}
	var value instanceValue
	if err := json.Unmarshal(data, &value); err != nil {
		slog.Warn("解析 etcd 服务实例失败", "key", key, "error", err)
		return id
	}
	if value.ServiceName != "" && value.ServiceName != d.name {
		return id
	}
	// 兼容未写入状态字段的旧实例。
	if value.Status != "" && value.Status != statusUp {
		return id
	}
	if strings.TrimSpace(value.Host) == "" || value.Port < 1 || value.Port > 65535 {
		slog.Warn("忽略无效服务实例地址", "key", key, "host", value.Host, "port", value.Port)
		return id
	}
	instances[id] = sdk.ServiceInstance{
		Name:     d.name,
		ID:       id,
		Host:     value.Host,
		Port:     value.Port,
		Weight:   value.Weight,
		Version:  value.Version,
		Metadata: value.Metadata,
	}
	return id
}
