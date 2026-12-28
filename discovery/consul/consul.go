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

	"github.com/goairix/gateway/discovery"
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
type Config struct {
	Address         string               `mapstructure:"address"`
	Scheme          string               `mapstructure:"scheme"`
	Token           string               `mapstructure:"token"`
	Datacenter      string               `mapstructure:"datacenter"`
	Namespace       string               `mapstructure:"namespace"`
	Tag             string               `mapstructure:"tag"`
	Services        []string             `mapstructure:"services"`         // 可选：显式限制订阅的服务列表；为空则自动发现全部非 consul 服务
	PassingOnly     *bool                `mapstructure:"passing_only"`     // 默认 true，仅将健康检查通过的实例标记为 StatusUp
	WaitTime        time.Duration        `mapstructure:"wait_time"`        // Blocking query 长轮询等待时长，默认 30s
	RefreshInterval time.Duration        `mapstructure:"refresh_interval"` // 周期刷新间隔，默认 5s
	Timeout         time.Duration        `mapstructure:"timeout"`          // 单次 API 超时，默认 5s
	TLS             *discovery.TLSConfig `mapstructure:"tls,omitempty"`
}

// Discovery 基于 Consul Catalog + Health API 的服务发现实现。
type Discovery struct {
	client          *consulapi.Client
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
	if tlsCfg != nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = tlsCfg
		apiCfg.Transport = transport
	}

	client, err := consulapi.NewClient(apiCfg)
	if err != nil {
		return nil, fmt.Errorf("初始化 consul 客户端失败: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := &Discovery{
		client:          client,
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
		q := &consulapi.QueryOptions{
			WaitIndex: waitIndex,
			WaitTime:  d.waitTime,
		}
		q = q.WithContext(ctx)
		catalog, meta, err := d.client.Catalog().Services(q)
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

	grouped := make(map[string][]discovery.ServiceInstance, len(serviceNames))
	for _, name := range serviceNames {
		reqCtx, cancel := context.WithTimeout(ctx, d.timeout)
		q := (&consulapi.QueryOptions{}).WithContext(reqCtx)
		entries, _, err := d.client.Health().Service(name, d.cfg.Tag, false, q)
		cancel()
		if err != nil {
			return waitIndex, fmt.Errorf("查询 consul 服务 %q 失败: %w", name, err)
		}
		instances := make([]discovery.ServiceInstance, 0, len(entries))
		for _, entry := range entries {
			inst, ok := convertServiceEntry(name, entry, d.passingOnly)
			if ok {
				instances = append(instances, inst)
			}
		}
		grouped[name] = instances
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
		ID:       id,
		Name:     name,
		Host:     host,
		Port:     port,
		Weight:   weight,
		Version:  entry.Service.Meta["version"],
		Status:   status,
		Metadata: meta,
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

// Ping 检查 Consul 集群 Leader 是否可达。
func (d *Discovery) Ping(ctx context.Context) error {
	if d.client == nil {
		return errors.New("consul client not initialized")
	}
	leader, err := d.client.Status().Leader()
	if err != nil {
		return err
	}
	if leader == "" {
		return errors.New("consul cluster has no leader")
	}
	return nil
}

// Stop 停止后台监听。
func (d *Discovery) Stop() error {
	d.stopMu.Do(func() {
		if d.cancel != nil {
			d.cancel()
		}
		if d.done != nil {
			<-d.done
		}
	})
	return nil
}
