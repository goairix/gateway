package consul

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/internal/discovery"
	consulapi "github.com/hashicorp/consul/api"
)

func init() {
	discovery.Register("consul", func(raw any) (discovery.Discovery, error) {
		cfg, ok := raw.(*Config)
		if !ok || cfg == nil {
			return nil, errors.New("缺少 consul 服务发现配置")
		}
		return New(cfg)
	})
}

// Config 描述 Consul 服务发现配置。
type Config = discovery.ConsulConfig

// Discovery 基于 Consul Catalog + Health API 的服务发现实现。
type Discovery struct {
	client          *consulapi.Client
	transport       *http.Transport
	cfg             Config
	passingOnly     bool
	waitTime        time.Duration
	refreshInterval time.Duration
	timeout         time.Duration

	cache  *discovery.Cache
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	stopMu sync.Once
}

// New 创建 Consul 服务发现实例并完成首次全量同步。
func New(cfg *Config) (*Discovery, error) {
	if cfg == nil {
		return nil, errors.New("缺少 consul 服务发现配置")
	}
	address := strings.TrimSpace(cfg.Address)
	if address == "" {
		address = "127.0.0.1:8500"
	}
	scheme := strings.TrimSpace(cfg.Scheme)
	if scheme == "" {
		if cfg.TLS != nil && cfg.TLS.Enabled {
			scheme = "https"
		} else {
			scheme = "http"
		}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	waitTime := cfg.WaitTime
	if waitTime <= 0 {
		waitTime = 30 * time.Second
	}
	refreshInterval := cfg.RefreshInterval
	if refreshInterval <= 0 {
		refreshInterval = 5 * time.Second
	}
	passingOnly := true
	if cfg.PassingOnly != nil {
		passingOnly = *cfg.PassingOnly
	}

	apiCfg := consulapi.DefaultConfig()
	apiCfg.Address = address
	apiCfg.Scheme = scheme
	apiCfg.Token = cfg.Token
	apiCfg.Datacenter = cfg.Datacenter
	apiCfg.Namespace = cfg.Namespace
	apiCfg.WaitTime = waitTime

	tlsCfg, err := cfg.TLS.BuildTLSConfig()
	if err != nil {
		return nil, fmt.Errorf("构建 consul TLS 配置失败: %w", err)
	}
	var ownedTransport *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		ownedTransport = base.Clone()
	} else {
		ownedTransport = &http.Transport{}
	}
	if tlsCfg != nil {
		ownedTransport.TLSClientConfig = tlsCfg
	}
	apiCfg.Transport = ownedTransport
	apiCfg.HttpClient = &http.Client{
		Transport: ownedTransport,
		Timeout:   max(waitTime+timeout, 15*time.Second),
	}

	client, err := consulapi.NewClient(apiCfg)
	if err != nil {
		ownedTransport.CloseIdleConnections()
		return nil, fmt.Errorf("初始化 consul 客户端失败: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := &Discovery{
		client:          client,
		transport:       ownedTransport,
		cfg:             *cfg,
		passingOnly:     passingOnly,
		waitTime:        waitTime,
		refreshInterval: refreshInterval,
		timeout:         timeout,
		cache:           discovery.NewCache("consul"),
		ctx:             ctx,
		cancel:          cancel,
		done:            make(chan struct{}),
	}

	initCtx, initCancel := context.WithTimeout(ctx, timeout)
	_, err = d.syncOnce(initCtx, 0)
	initCancel()
	if err != nil {
		cancel()
		close(d.done)
		if ownedTransport != nil {
			ownedTransport.CloseIdleConnections()
		}
		return nil, fmt.Errorf("首次同步 consul 服务失败: %w", err)
	}

	go d.watchLoop()
	return d, nil
}

func (d *Discovery) watchLoop() {
	defer close(d.done)
	var lastIndex uint64
	backoff := 500 * time.Millisecond
	const maxBackoff = 15 * time.Second

	for {
		if d.ctx.Err() != nil {
			return
		}
		nextIndex, err := d.syncOnce(d.ctx, lastIndex)
		if err != nil {
			if d.ctx.Err() != nil {
				return
			}
			d.cache.SetAvailable(false)
			slog.Warn("consul 服务发现同步失败，保留本地缓存", "error", err)
			jitter := time.Duration(rand.Int64N(int64(backoff/2 + 1)))
			if !sleepContext(d.ctx, backoff+jitter) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = 500 * time.Millisecond
		lastIndex = nextIndex
		if !sleepContext(d.ctx, d.refreshInterval) {
			return
		}
	}
}

func (d *Discovery) syncOnce(ctx context.Context, waitIndex uint64) (uint64, error) {
	serviceNames := d.cfg.Services
	var nextIndex uint64
	if len(serviceNames) == 0 {
		// 将 Catalog 阻塞等待上限约束在 refreshInterval 内，并绑定超时上下文，避免半开 TCP 导致 watchLoop 无限挂死。
		pollWait := min(d.waitTime, d.refreshInterval)
		if pollWait <= 0 {
			pollWait = 5 * time.Second
		}
		catCtx, catCancel := context.WithTimeout(ctx, pollWait+d.timeout)
		q := &consulapi.QueryOptions{
			WaitIndex: waitIndex,
			WaitTime:  pollWait,
		}
		q = q.WithContext(catCtx)
		catalog, meta, err := d.client.Catalog().Services(q)
		catCancel()
		if err != nil {
			return waitIndex, err
		}
		if meta != nil {
			nextIndex = meta.LastIndex
		}
		serviceNames = make([]string, 0, len(catalog))
		for name, tags := range catalog {
			if name == "consul" {
				continue
			}
			if d.cfg.Tag != "" && !containsString(tags, d.cfg.Tag) {
				continue
			}
			serviceNames = append(serviceNames, name)
		}
	}

	// 有界并发池拉取各服务健康实例，消除大规模服务目录的串行 N+1 延迟。
	const maxHealthConcurrency = 8
	grouped := make(map[string][]discovery.ServiceInstance, len(serviceNames))
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
		sem      = make(chan struct{}, maxHealthConcurrency)
	)
	for _, name := range serviceNames {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(svcName string) {
			defer wg.Done()
			defer func() { <-sem }()
			reqCtx, cancel := context.WithTimeout(ctx, d.timeout)
			q := (&consulapi.QueryOptions{}).WithContext(reqCtx)
			entries, _, err := d.client.Health().Service(svcName, d.cfg.Tag, false, q)
			cancel()
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("查询 consul 服务 %q 失败: %w", svcName, err)
				}
				mu.Unlock()
				return
			}
			instances := make([]discovery.ServiceInstance, 0, len(entries))
			for _, entry := range entries {
				inst, ok := convertServiceEntry(svcName, entry, d.passingOnly)
				if ok {
					instances = append(instances, inst)
				}
			}
			mu.Lock()
			grouped[svcName] = instances
			mu.Unlock()
		}(name)
	}
	wg.Wait()
	if firstErr != nil {
		return waitIndex, firstErr
	}
	if err := ctx.Err(); err != nil {
		return waitIndex, err
	}

	d.cache.Replace(grouped, true)
	return nextIndex, nil
}

func convertServiceEntry(name string, entry *consulapi.ServiceEntry, passingOnly bool) (discovery.ServiceInstance, bool) {
	if entry == nil || entry.Service == nil {
		return discovery.ServiceInstance{}, false
	}
	host := strings.TrimSpace(entry.Service.Address)
	if host == "" && entry.Node != nil {
		host = strings.TrimSpace(entry.Node.Address)
	}
	port := entry.Service.Port
	if host == "" || port <= 0 || port > 65535 {
		return discovery.ServiceInstance{}, false
	}

	status := discovery.StatusUp
	agg := entry.Checks.AggregatedStatus()
	if passingOnly {
		if agg != consulapi.HealthPassing {
			status = discovery.StatusDown
		}
	} else if agg == consulapi.HealthCritical || agg == consulapi.HealthMaint {
		status = discovery.StatusDown
	}
	if entry.Service.Meta["status"] == discovery.StatusDraining {
		status = discovery.StatusDraining
	}

	weight := 1
	if entry.Service.Weights.Passing > 0 {
		weight = entry.Service.Weights.Passing
	}
	if wStr := entry.Service.Meta["weight"]; wStr != "" {
		if w, err := strconv.Atoi(wStr); err == nil && w > 0 {
			weight = w
		}
	}

	id := entry.Service.ID
	if id == "" {
		id = fmt.Sprintf("%s-%s-%d", name, host, port)
	}

	meta := maps.Clone(entry.Service.Meta)
	return discovery.ServiceInstance{
		ID:           id,
		Name:         name,
		Host:         host,
		Port:         port,
		Weight:       weight,
		Version:      entry.Service.Meta["version"],
		Status:       status,
		RegisteredAt: entry.Service.Meta["registered_at"],
		Metadata:     meta,
	}, true
}

func containsString(items []string, target string) bool {
	for _, s := range items {
		if s == target {
			return true
		}
	}
	return false
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// GetSnapshot 获取当前可用实例快照。
func (d *Discovery) GetSnapshot(serviceName string) (discovery.InstanceSnapshot, error) {
	return d.cache.GetSnapshot(serviceName)
}

// GetInstances 返回可用实例副本。
func (d *Discovery) GetInstances(serviceName string) ([]discovery.ServiceInstance, error) {
	return d.cache.GetInstances(serviceName)
}

// Inventory 返回管理面只读服务清单。
func (d *Discovery) Inventory() discovery.Inventory {
	return d.cache.Inventory()
}

// Ping 检查 Consul 集群连通性（受 ctx 与 timeout 约束，不会无限挂起）。
func (d *Discovery) Ping(ctx context.Context) error {
	if d.client == nil {
		return errors.New("consul client not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pingCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	q := (&consulapi.QueryOptions{}).WithContext(pingCtx)
	_, _, err := d.client.Catalog().Services(q)
	return err
}

// Stop 停止后台监听并关闭自有 TLS 连接池。
func (d *Discovery) Stop() error {
	d.stopMu.Do(func() {
		if d.cancel != nil {
			d.cancel()
		}
		if d.done != nil {
			<-d.done
		}
		if d.transport != nil {
			d.transport.CloseIdleConnections()
		}
	})
	return nil
}
