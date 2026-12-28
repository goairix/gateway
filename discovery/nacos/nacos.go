package nacos

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/discovery"
	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

func init() {
	discovery.Register("nacos", func(raw any) (discovery.Discovery, error) {
		cfg, ok := raw.(*Config)
		if !ok || cfg == nil {
			return nil, errors.New("缺少 nacos 服务发现配置")
		}
		return New(cfg)
	})
}

// Config 描述 Nacos 服务发现配置（兼容 Nacos v2 / v3 gRPC 协议）。
type Config struct {
	Addresses       []string      `mapstructure:"addresses"`        // 例如 ["127.0.0.1:8848"]
	NamespaceID     string        `mapstructure:"namespace_id"`     // 命名空间 ID，默认 public（空串）
	GroupName       string        `mapstructure:"group_name"`       // 分组名，默认 DEFAULT_GROUP
	Clusters        []string      `mapstructure:"clusters"`         // 可选集群筛选
	Services        []string      `mapstructure:"services"`         // 可选显式订阅的服务列表；为空时自动扫描分组内全部服务
	Username        string        `mapstructure:"username"`
	Password        string        `mapstructure:"password"`
	AccessKey       string        `mapstructure:"access_key"`
	SecretKey       string        `mapstructure:"secret_key"`
	Timeout         time.Duration `mapstructure:"timeout"`          // 单次 RPC 超时，默认 5s
	RefreshInterval time.Duration `mapstructure:"refresh_interval"` // 服务目录刷新间隔，默认 10s
	LogLevel        string        `mapstructure:"log_level"`        // 默认 warn
	LogDir          string        `mapstructure:"log_dir"`          // 默认 os.TempDir()/gateway-nacos/log
	CacheDir        string        `mapstructure:"cache_dir"`        // 默认 os.TempDir()/gateway-nacos/cache
}

// Discovery 基于 Nacos NamingClient 的服务发现实现（实时 Subscribe 推送 + 服务列表自动刷新）。
type Discovery struct {
	client          naming_client.INamingClient
	groupName       string
	clusters        []string
	staticServices  []string
	refreshInterval time.Duration

	cache *discovery.Cache

	subMu      sync.Mutex
	subscribed map[string]*vo.SubscribeParam

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	stopMu sync.Once
}

// New 创建 Nacos 服务发现实例并完成首次同步与订阅。
func New(cfg *Config) (*Discovery, error) {
	if cfg == nil || len(cfg.Addresses) == 0 {
		return nil, errors.New("nacos addresses 不能为空")
	}
	serverConfigs, err := parseServerConfigs(cfg.Addresses)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	logLevel := strings.TrimSpace(cfg.LogLevel)
	if logLevel == "" {
		logLevel = "warn"
	}
	logDir := cfg.LogDir
	if logDir == "" {
		logDir = filepath.Join(os.TempDir(), "gateway-nacos", "log")
	}
	cacheDir := cfg.CacheDir
	if cacheDir == "" {
		cacheDir = filepath.Join(os.TempDir(), "gateway-nacos", "cache")
	}

	clientCfg := constant.NewClientConfig(
		constant.WithNamespaceId(cfg.NamespaceID),
		constant.WithTimeoutMs(uint64(timeout.Milliseconds())),
		constant.WithNotLoadCacheAtStart(true),
		constant.WithUsername(cfg.Username),
		constant.WithPassword(cfg.Password),
		constant.WithAccessKey(cfg.AccessKey),
		constant.WithSecretKey(cfg.SecretKey),
		constant.WithLogLevel(logLevel),
		constant.WithLogDir(logDir),
		constant.WithCacheDir(cacheDir),
	)

	client, err := clients.NewNamingClient(vo.NacosClientParam{
		ClientConfig:  clientCfg,
		ServerConfigs: serverConfigs,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 nacos 客户端失败: %w", err)
	}
	return newWithClient(client, cfg)
}

func newWithClient(client naming_client.INamingClient, cfg *Config) (*Discovery, error) {
	groupName := strings.TrimSpace(cfg.GroupName)
	if groupName == "" {
		groupName = constant.DEFAULT_GROUP
	}
	refreshInterval := cfg.RefreshInterval
	if refreshInterval <= 0 {
		refreshInterval = 10 * time.Second
	}

	ctx, cancel := context.WithCancel(context.Background())
	d := &Discovery{
		client:          client,
		groupName:       groupName,
		clusters:        append([]string(nil), cfg.Clusters...),
		staticServices:  append([]string(nil), cfg.Services...),
		refreshInterval: refreshInterval,
		cache:           discovery.NewCache("nacos"),
		subscribed:      make(map[string]*vo.SubscribeParam),
		ctx:             ctx,
		cancel:          cancel,
		done:            make(chan struct{}),
	}

	if err := d.syncServices(); err != nil {
		cancel()
		close(d.done)
		client.CloseClient()
		return nil, fmt.Errorf("首次同步 nacos 服务失败: %w", err)
	}

	go d.refreshLoop()
	return d, nil
}

func parseServerConfigs(addresses []string) ([]constant.ServerConfig, error) {
	configs := make([]constant.ServerConfig, 0, len(addresses))
	for _, raw := range addresses {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		scheme := "http"
		if strings.HasPrefix(raw, "https://") {
			scheme = "https"
			raw = strings.TrimPrefix(raw, "https://")
		} else if strings.HasPrefix(raw, "http://") {
			raw = strings.TrimPrefix(raw, "http://")
		}
		host, portStr, err := net.SplitHostPort(raw)
		if err != nil {
			return nil, fmt.Errorf("无效的 nacos 地址 %q: %w", raw, err)
		}
		port, err := strconv.ParseUint(portStr, 10, 64)
		if err != nil || port == 0 || port > 65535 {
			return nil, fmt.Errorf("无效的 nacos 端口 %q", raw)
		}
		configs = append(configs, *constant.NewServerConfig(host, port, constant.WithScheme(scheme)))
	}
	if len(configs) == 0 {
		return nil, errors.New("nacos addresses 不能为空")
	}
	return configs, nil
}

func (d *Discovery) refreshLoop() {
	defer close(d.done)
	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if !sleepContext(d.ctx, d.refreshInterval) {
			return
		}
		if err := d.syncServices(); err != nil {
			if d.ctx.Err() != nil {
				return
			}
			d.cache.SetAvailable(false)
			slog.Warn("nacos 服务目录刷新失败，保留本地缓存", "error", err)
			jitter := time.Duration(rand.Int64N(int64(backoff/2 + 1)))
			if !sleepContext(d.ctx, backoff+jitter) {
				return
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = time.Second
	}
}

func (d *Discovery) syncServices() error {
	names, err := d.listServices()
	if err != nil {
		return err
	}
	active := make(map[string]struct{}, len(names))
	for _, name := range names {
		active[name] = struct{}{}
	}

	// 取消不再存在的服务的订阅
	d.subMu.Lock()
	for name, param := range d.subscribed {
		if _, ok := active[name]; !ok {
			_ = d.client.Unsubscribe(param)
			delete(d.subscribed, name)
			d.cache.RemoveService(name)
		}
	}
	d.subMu.Unlock()

	for _, name := range names {
		instances, err := d.client.SelectAllInstances(vo.SelectAllInstancesParam{
			ServiceName: name,
			GroupName:   d.groupName,
			Clusters:    d.clusters,
		})
		if err != nil {
			return fmt.Errorf("获取 nacos 服务 %q 实例失败: %w", name, err)
		}
		d.cache.SetService(name, convertInstances(name, instances))
		if err := d.ensureSubscribed(name); err != nil {
			return fmt.Errorf("订阅 nacos 服务 %q 失败: %w", name, err)
		}
	}
	d.cache.SetAvailable(true)
	return nil
}

func (d *Discovery) listServices() ([]string, error) {
	if len(d.staticServices) > 0 {
		return d.staticServices, nil
	}
	const pageSize = 100
	var all []string
	for page := uint32(1); ; page++ {
		res, err := d.client.GetAllServicesInfo(vo.GetAllServiceInfoParam{
			GroupName: d.groupName,
			PageNo:    page,
			PageSize:  pageSize,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, res.Doms...)
		if len(res.Doms) < pageSize || int64(len(all)) >= res.Count {
			break
		}
	}
	return all, nil
}

func (d *Discovery) ensureSubscribed(serviceName string) error {
	d.subMu.Lock()
	if _, exists := d.subscribed[serviceName]; exists {
		d.subMu.Unlock()
		return nil
	}
	param := &vo.SubscribeParam{
		ServiceName: serviceName,
		GroupName:   d.groupName,
		Clusters:    d.clusters,
		SubscribeCallback: func(services []model.Instance, err error) {
			if err != nil {
				d.cache.SetAvailable(false)
				return
			}
			d.cache.SetService(serviceName, convertInstances(serviceName, services))
		},
	}
	d.subscribed[serviceName] = param
	d.subMu.Unlock()

	if err := d.client.Subscribe(param); err != nil {
		d.subMu.Lock()
		delete(d.subscribed, serviceName)
		d.subMu.Unlock()
		return err
	}
	return nil
}

func convertInstances(serviceName string, raw []model.Instance) []discovery.ServiceInstance {
	result := make([]discovery.ServiceInstance, 0, len(raw))
	for _, item := range raw {
		if item.Ip == "" || item.Port == 0 || item.Port > 65535 {
			continue
		}
		status := discovery.StatusDown
		if item.Healthy && item.Enable {
			status = discovery.StatusUp
		}
		weight := int(math.Round(item.Weight))
		if weight <= 0 {
			weight = 1
		}
		id := item.InstanceId
		if id == "" {
			id = fmt.Sprintf("%s-%s-%d", serviceName, item.Ip, item.Port)
		}
		meta := maps.Clone(item.Metadata)
		result = append(result, discovery.ServiceInstance{
			ID:       id,
			Name:     serviceName,
			Host:     item.Ip,
			Port:     int(item.Port),
			Weight:   weight,
			Version:  meta["version"],
			Status:   status,
			Metadata: meta,
		})
	}
	return result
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

// Inventory 返回管理面只读清单。
func (d *Discovery) Inventory() discovery.Inventory {
	return d.cache.Inventory()
}

// Ping 检查 Nacos 服务列表查询是否可达。
func (d *Discovery) Ping(_ context.Context) error {
	if d.client == nil {
		return errors.New("nacos client not initialized")
	}
	_, err := d.client.GetAllServicesInfo(vo.GetAllServiceInfoParam{
		GroupName: d.groupName,
		PageNo:    1,
		PageSize:  1,
	})
	return err
}

// Stop 退订所有服务并关闭 Nacos 客户端。
func (d *Discovery) Stop() error {
	d.stopMu.Do(func() {
		if d.cancel != nil {
			d.cancel()
		}
		if d.done != nil {
			<-d.done
		}
		d.subMu.Lock()
		for name, param := range d.subscribed {
			if d.client != nil {
				_ = d.client.Unsubscribe(param)
			}
			delete(d.subscribed, name)
		}
		d.subMu.Unlock()
		if d.client != nil {
			d.client.CloseClient()
		}
	})
	return nil
}
