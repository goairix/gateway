package nacos

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goairix/gateway/sdk"
	"github.com/google/uuid"
	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

// Option 配置选项。
type Option func(*options)

type options struct {
	namespaceID string
	groupName   string
	clusterName string
	clusters    []string
	username    string
	password    string
	accessKey   string
	secretKey   string
	timeout     time.Duration
	logLevel    string
	logDir      string
	cacheDir    string

	healthChecker  sdk.HealthChecker
	healthInterval time.Duration
}

func defaultOptions() *options {
	return &options{
		groupName:      constant.DEFAULT_GROUP,
		clusterName:    "DEFAULT",
		timeout:        5 * time.Second,
		logLevel:       "warn",
		healthInterval: 5 * time.Second,
	}
}

// WithNamespaceID 设置 Nacos 命名空间 ID。
func WithNamespaceID(ns string) Option {
	return func(o *options) { o.namespaceID = ns }
}

// WithGroupName 设置 Nacos 分组名，默认 DEFAULT_GROUP。
func WithGroupName(group string) Option {
	return func(o *options) {
		if g := strings.TrimSpace(group); g != "" {
			o.groupName = g
		}
	}
}

// WithClusterName 设置实例注册及发现所属集群名，默认 DEFAULT。
func WithClusterName(cluster string) Option {
	return func(o *options) {
		if c := strings.TrimSpace(cluster); c != "" {
			o.clusterName = c
			o.clusters = []string{c}
		}
	}
}

// WithAuth 设置 Nacos 用户名密码认证。
func WithAuth(username, password string) Option {
	return func(o *options) {
		o.username = username
		o.password = password
	}
}

// WithAccessKey 设置阿里云 ACM/MSE AccessKey 认证。
func WithAccessKey(accessKey, secretKey string) Option {
	return func(o *options) {
		o.accessKey = accessKey
		o.secretKey = secretKey
	}
}

// WithTimeout 设置 Nacos RPC 超时，默认 5s。
func WithTimeout(timeout time.Duration) Option {
	return func(o *options) {
		if timeout > 0 {
			o.timeout = timeout
		}
	}
}

// WithLogLevel 设置 Nacos SDK 日志级别，默认 warn。
func WithLogLevel(level string) Option {
	return func(o *options) {
		if l := strings.TrimSpace(level); l != "" {
			o.logLevel = l
		}
	}
}

// WithDirs 自定义 Nacos SDK 的本地日志目录与缓存目录。
func WithDirs(logDir, cacheDir string) Option {
	return func(o *options) {
		if logDir != "" {
			o.logDir = logDir
		}
		if cacheDir != "" {
			o.cacheDir = cacheDir
		}
	}
}

// WithHealthChecker 设置业务健康检查函数和检查间隔。
// 探活失败时自动将实例 Enable 置为 false，恢复后重新启用。
func WithHealthChecker(checker sdk.HealthChecker, interval time.Duration) Option {
	return func(o *options) {
		o.healthChecker = checker
		if interval > 0 {
			o.healthInterval = interval
		}
	}
}

var (
	_ sdk.Registry      = (*Registry)(nil)
	_ sdk.StatusUpdater = (*Registry)(nil)
	_ sdk.Subscriber    = (*Registry)(nil)
)

type instanceKey struct{ name, id string }

type registeredEntry struct {
	mu          sync.Mutex
	inst        sdk.ServiceInstance
	desired     string
	lastEnabled bool
	cancel      context.CancelFunc
	done        chan struct{}
}

type serviceWatch struct {
	name        string
	set         *sdk.InstanceSet
	param       *vo.SubscribeParam
	pinned      bool
	subscribers int
}

// Registry 基于 Nacos NamingClient 实现 gateway SDK 的服务注册与发现（兼容 Nacos v2 / v3）。
type Registry struct {
	client       naming_client.INamingClient
	opts         *options
	ownedTempDir string

	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.RWMutex
	registerMu sync.Mutex // 串行化 Register，避免并发同 key 注册孤立 healthLoop
	watchMu    sync.Mutex // 串行化首次 Subscribe，消除 publish-before-subscribe 竞态
	instances  map[instanceKey]*registeredEntry
	watches    map[string]*serviceWatch
	closed     bool
	closeOnce  sync.Once
	closeErr   error
	wg         sync.WaitGroup
}

// NewRegistry 创建 Nacos 服务注册与发现客户端。
// addresses 格式如 ["127.0.0.1:8848"] 或 ["https://nacos.internal:8848"]。
func NewRegistry(addresses []string, opts ...Option) (*Registry, error) {
	serverConfigs, err := parseServerConfigs(addresses)
	if err != nil {
		return nil, err
	}
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}

	var ownedTempDir string
	logDir := o.logDir
	cacheDir := o.cacheDir
	if logDir == "" || cacheDir == "" {
		tmp, err := os.MkdirTemp("", "gateway-sdk-nacos-*")
		if err != nil {
			return nil, fmt.Errorf("创建 nacos 私有临时目录失败: %w", err)
		}
		ownedTempDir = tmp
		if logDir == "" {
			logDir = filepath.Join(tmp, "log")
		}
		if cacheDir == "" {
			cacheDir = filepath.Join(tmp, "cache")
		}
	}

	clientCfg := constant.NewClientConfig(
		constant.WithNamespaceId(o.namespaceID),
		constant.WithTimeoutMs(uint64(o.timeout.Milliseconds())),
		constant.WithNotLoadCacheAtStart(true),
		constant.WithUsername(o.username),
		constant.WithPassword(o.password),
		constant.WithAccessKey(o.accessKey),
		constant.WithSecretKey(o.secretKey),
		constant.WithLogLevel(o.logLevel),
		constant.WithLogDir(logDir),
		constant.WithCacheDir(cacheDir),
	)
	client, err := clients.NewNamingClient(vo.NacosClientParam{
		ClientConfig:  clientCfg,
		ServerConfigs: serverConfigs,
	})
	if err != nil {
		if ownedTempDir != "" {
			_ = os.RemoveAll(ownedTempDir)
		}
		return nil, fmt.Errorf("初始化 nacos 客户端失败: %w", err)
	}
	reg := newWithClient(client, o)
	reg.ownedTempDir = ownedTempDir
	return reg, nil
}

func newWithClient(client naming_client.INamingClient, o *options) *Registry {
	ctx, cancel := context.WithCancel(context.Background())
	return &Registry{
		client:    client,
		opts:      o,
		ctx:       ctx,
		cancel:    cancel,
		instances: make(map[instanceKey]*registeredEntry),
		watches:   make(map[string]*serviceWatch),
	}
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

// Register 向 Nacos 注册临时服务实例（ephemeral=true），支持自动心跳与可选健康检查。
func (r *Registry) Register(ctx context.Context, i sdk.ServiceInstance) (sdk.ServiceInstance, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return sdk.ServiceInstance{}, err
	}
	if strings.TrimSpace(i.Name) == "" {
		return sdk.ServiceInstance{}, errors.New("服务名称不能为空")
	}
	if strings.TrimSpace(i.Host) == "" || i.Port <= 0 || i.Port > 65535 {
		return sdk.ServiceInstance{}, errors.New("实例地址或端口无效")
	}
	if i.ID == "" {
		i.ID = uuid.NewString()
	}
	if i.Weight <= 0 {
		i.Weight = 1
	}
	if i.Status == "" {
		i.Status = sdk.StatusUp
	}
	if err := sdk.ValidateStatus(i.Status); err != nil {
		return sdk.ServiceInstance{}, err
	}
	if i.RegisteredAt.IsZero() {
		i.RegisteredAt = time.Now().UTC()
	}

	r.registerMu.Lock()
	defer r.registerMu.Unlock()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return sdk.ServiceInstance{}, context.Canceled
	}
	key := instanceKey{i.Name, i.ID}
	prev := r.instances[key]
	if prev != nil {
		delete(r.instances, key)
	}
	r.mu.Unlock()

	if prev != nil && prev.cancel != nil {
		prev.cancel()
		<-prev.done
	}

	ok, err := r.client.RegisterInstance(r.buildRegisterParam(i))
	if err != nil {
		return sdk.ServiceInstance{}, fmt.Errorf("注册 nacos 服务失败: %w", err)
	}
	if !ok {
		return sdk.ServiceInstance{}, errors.New("注册 nacos 服务返回失败")
	}

	entry := &registeredEntry{
		inst:        cloneInstance(i),
		desired:     i.Status,
		lastEnabled: i.Status == sdk.StatusUp,
	}

	// 先在 r.mu 保护下检查 !r.closed 并执行 r.wg.Add(1)，再启动 healthLoop，彻底消除与 Close() 中 r.wg.Wait() 的竞态。
	var probeCtx context.Context
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_, _ = r.client.DeregisterInstance(r.buildDeregisterParam(i))
		return sdk.ServiceInstance{}, context.Canceled
	}
	if r.opts.healthChecker != nil {
		var probeCancel context.CancelFunc
		probeCtx, probeCancel = context.WithCancel(r.ctx)
		entry.cancel = probeCancel
		entry.done = make(chan struct{})
		r.wg.Add(1)
	}
	r.instances[key] = entry
	r.mu.Unlock()

	if probeCtx != nil {
		go r.healthLoop(probeCtx, entry)
	}
	return cloneInstance(i), nil
}

// SetStatus 通过更新 Nacos 实例 Enable 与 Metadata["status"] 实现优雅摘流或恢复。
func (r *Registry) SetStatus(ctx context.Context, i sdk.ServiceInstance, status string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if i.ID == "" {
		return errors.New("实例 ID 不能为空")
	}
	if err := sdk.ValidateStatus(status); err != nil {
		return err
	}

	r.mu.RLock()
	if r.closed {
		r.mu.RUnlock()
		return context.Canceled
	}
	entry := r.instances[instanceKey{i.Name, i.ID}]
	r.mu.RUnlock()
	if entry == nil {
		return fmt.Errorf("实例 %s/%s 未注册", i.Name, i.ID)
	}

	entry.mu.Lock()
	entry.desired = status
	entry.inst.Status = status
	instCopy := cloneInstance(entry.inst)
	entry.mu.Unlock()

	enable := status == sdk.StatusUp
	ok, err := r.client.UpdateInstance(r.buildUpdateParam(instCopy, enable))
	if err != nil {
		return fmt.Errorf("更新 nacos 实例状态失败: %w", err)
	}
	if !ok {
		return errors.New("更新 nacos 实例状态返回失败")
	}
	entry.mu.Lock()
	entry.lastEnabled = enable
	entry.mu.Unlock()
	return nil
}

// Deregister 停止探活并从 Nacos 注销服务实例。
func (r *Registry) Deregister(ctx context.Context, i sdk.ServiceInstance) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if i.ID == "" {
		return errors.New("实例 ID 不能为空")
	}
	key := instanceKey{i.Name, i.ID}
	r.mu.Lock()
	entry := r.instances[key]
	delete(r.instances, key)
	r.mu.Unlock()

	if entry != nil && entry.cancel != nil {
		entry.cancel()
		<-entry.done
	}

	target := i
	if entry != nil {
		entry.mu.Lock()
		target = entry.inst
		entry.mu.Unlock()
	}
	if _, err := r.client.DeregisterInstance(r.buildDeregisterParam(target)); err != nil {
		return fmt.Errorf("注销 nacos 服务失败: %w", err)
	}
	return nil
}

// GetInstances 懒加载并建立 Nacos 实时推送订阅，返回共享的动态实例集。
func (r *Registry) GetInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	set, _, err := r.acquireWatch(ctx, serviceName, true)
	return set, err
}

// SubscribeInstances 订阅 Nacos 服务变更，调用返回的 release 释放订阅引用。
func (r *Registry) SubscribeInstances(ctx context.Context, serviceName string) (*sdk.InstanceSet, func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return r.acquireWatch(ctx, serviceName, false)
}

func (r *Registry) acquireWatch(ctx context.Context, serviceName string, pin bool) (*sdk.InstanceSet, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if serviceName == "" {
		return sdk.NewInstanceSet(nil), func() {}, nil
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, context.Canceled
	}
	if w := r.watches[serviceName]; w != nil {
		if pin {
			w.pinned = true
			r.mu.Unlock()
			return w.set, nil, nil
		}
		w.subscribers++
		r.mu.Unlock()
		return w.set, r.makeRelease(serviceName, w), nil
	}
	r.mu.Unlock()

	// 先通过 watchMu 串行化冷服务的 SelectAllInstances 与 Subscribe，消除并发惊群及与 Unsubscribe 的竞态。
	r.watchMu.Lock()
	defer r.watchMu.Unlock()

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, context.Canceled
	}
	if existing := r.watches[serviceName]; existing != nil {
		if pin {
			existing.pinned = true
			r.mu.Unlock()
			return existing.set, nil, nil
		}
		existing.subscribers++
		r.mu.Unlock()
		return existing.set, r.makeRelease(serviceName, existing), nil
	}
	r.mu.Unlock()

	initial, err := r.client.SelectAllInstances(vo.SelectAllInstancesParam{
		ServiceName: serviceName,
		GroupName:   r.opts.groupName,
		Clusters:    r.opts.clusters,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("查询 nacos 服务 %q 失败: %w", serviceName, err)
	}

	set := sdk.NewInstanceSet(convertNacosInstances(serviceName, initial))
	param := &vo.SubscribeParam{
		ServiceName: serviceName,
		GroupName:   r.opts.groupName,
		Clusters:    r.opts.clusters,
		SubscribeCallback: func(services []model.Instance, cbErr error) {
			if cbErr != nil {
				// 推送异常时保留本地缓存。
				return
			}
			set.Update(convertNacosInstances(serviceName, services))
		},
	}

	// 先完成 Subscribe 再发布到 r.watches，避免并发订阅者在 Subscribe 前收到未就绪或失败的 watch。
	if err := r.client.Subscribe(param); err != nil {
		return nil, nil, fmt.Errorf("订阅 nacos 服务 %q 失败: %w", serviceName, err)
	}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		_ = r.client.Unsubscribe(param)
		return nil, nil, context.Canceled
	}
	w := &serviceWatch{
		name:   serviceName,
		set:    set,
		param:  param,
		pinned: pin,
	}
	if !pin {
		w.subscribers = 1
	}
	r.watches[serviceName] = w
	r.mu.Unlock()

	if pin {
		return set, nil, nil
	}
	return set, r.makeRelease(serviceName, w), nil
}

func (r *Registry) makeRelease(serviceName string, w *serviceWatch) func() {
	return sync.OnceFunc(func() {
		// 保持与 acquireWatch 相同的锁序（watchMu -> mu），确保 delete + Unsubscribe 与并发 Subscribe 严格串行。
		r.watchMu.Lock()
		defer r.watchMu.Unlock()

		r.mu.Lock()
		w.subscribers--
		shouldUnsub := w.subscribers == 0 && !w.pinned && r.watches[serviceName] == w
		if shouldUnsub {
			delete(r.watches, serviceName)
		}
		r.mu.Unlock()
		if shouldUnsub {
			_ = r.client.Unsubscribe(w.param)
		}
	})
}

func (r *Registry) healthLoop(ctx context.Context, entry *registeredEntry) {
	defer r.wg.Done()
	defer close(entry.done)

	ticker := time.NewTicker(r.opts.healthInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probeCtx, cancel := context.WithTimeout(ctx, r.opts.timeout)
			err := r.opts.healthChecker(probeCtx)
			cancel()

			entry.mu.Lock()
			desiredUp := entry.desired == sdk.StatusUp
			lastEnabled := entry.lastEnabled
			instCopy := cloneInstance(entry.inst)
			entry.mu.Unlock()

			wantEnabled := err == nil && desiredUp
			if wantEnabled != lastEnabled {
				if _, upErr := r.client.UpdateInstance(r.buildUpdateParam(instCopy, wantEnabled)); upErr == nil {
					entry.mu.Lock()
					entry.lastEnabled = wantEnabled
					entry.mu.Unlock()
				}
			}
		}
	}
}

func (r *Registry) buildMetadata(i sdk.ServiceInstance) map[string]string {
	meta := maps.Clone(i.Metadata)
	if meta == nil {
		meta = make(map[string]string)
	}
	meta["instance_id"] = i.ID
	meta["status"] = i.Status
	if i.Version != "" {
		meta["version"] = i.Version
	}
	if !i.RegisteredAt.IsZero() {
		meta["registered_at"] = i.RegisteredAt.Format(time.RFC3339Nano)
	}
	return meta
}

func (r *Registry) buildRegisterParam(i sdk.ServiceInstance) vo.RegisterInstanceParam {
	return vo.RegisterInstanceParam{
		Ip:          i.Host,
		Port:        uint64(i.Port),
		ServiceName: i.Name,
		GroupName:   r.opts.groupName,
		ClusterName: r.opts.clusterName,
		Weight:      float64(i.Weight),
		Enable:      i.Status == sdk.StatusUp,
		Healthy:     true,
		Ephemeral:   true,
		Metadata:    r.buildMetadata(i),
	}
}

func (r *Registry) buildUpdateParam(i sdk.ServiceInstance, enable bool) vo.UpdateInstanceParam {
	return vo.UpdateInstanceParam{
		Ip:          i.Host,
		Port:        uint64(i.Port),
		ServiceName: i.Name,
		GroupName:   r.opts.groupName,
		ClusterName: r.opts.clusterName,
		Weight:      float64(i.Weight),
		Enable:      enable,
		Ephemeral:   true,
		Metadata:    r.buildMetadata(i),
	}
}

func (r *Registry) buildDeregisterParam(i sdk.ServiceInstance) vo.DeregisterInstanceParam {
	return vo.DeregisterInstanceParam{
		Ip:          i.Host,
		Port:        uint64(i.Port),
		ServiceName: i.Name,
		GroupName:   r.opts.groupName,
		Cluster:     r.opts.clusterName,
		Ephemeral:   true,
	}
}

func convertNacosInstances(serviceName string, raw []model.Instance) []sdk.ServiceInstance {
	result := make([]sdk.ServiceInstance, 0, len(raw))
	for _, item := range raw {
		if !item.Healthy || !item.Enable {
			continue
		}
		if item.Ip == "" || item.Port == 0 || item.Port > 65535 {
			continue
		}
		if st := item.Metadata["status"]; st != "" && st != sdk.StatusUp {
			continue
		}
		weight := int(math.Round(item.Weight))
		if weight <= 0 {
			weight = 1
		}
		id := item.Metadata["instance_id"]
		if id == "" {
			id = item.InstanceId
		}
		if id == "" {
			id = fmt.Sprintf("%s-%s-%d", serviceName, item.Ip, item.Port)
		}
		var regAt time.Time
		if ts := item.Metadata["registered_at"]; ts != "" {
			regAt, _ = time.Parse(time.RFC3339Nano, ts)
		}
		result = append(result, sdk.ServiceInstance{
			Name:         serviceName,
			ID:           id,
			Host:         item.Ip,
			Port:         int(item.Port),
			Weight:       weight,
			Version:      item.Metadata["version"],
			Status:       sdk.StatusUp,
			RegisteredAt: regAt,
			Metadata:     maps.Clone(item.Metadata),
		})
	}
	return result
}

func cloneInstance(i sdk.ServiceInstance) sdk.ServiceInstance {
	i.Metadata = maps.Clone(i.Metadata)
	return i
}

// Close 退订所有服务、注销所有本客户端已注册实例并关闭 Nacos 客户端。
func (r *Registry) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		r.cancel()
		entries := make([]*registeredEntry, 0, len(r.instances))
		for _, e := range r.instances {
			entries = append(entries, e)
		}
		watches := make([]*serviceWatch, 0, len(r.watches))
		for _, w := range r.watches {
			watches = append(watches, w)
		}
		r.instances = nil
		r.watches = nil
		r.mu.Unlock()

		r.wg.Wait()

		var errs []error
		for _, w := range watches {
			if err := r.client.Unsubscribe(w.param); err != nil {
				errs = append(errs, err)
			}
		}
		for _, e := range entries {
			e.mu.Lock()
			inst := e.inst
			e.mu.Unlock()
			if _, err := r.client.DeregisterInstance(r.buildDeregisterParam(inst)); err != nil {
				errs = append(errs, err)
			}
		}
		r.client.CloseClient()
		if r.ownedTempDir != "" {
			_ = os.RemoveAll(r.ownedTempDir)
		}
		r.closeErr = errors.Join(errs...)
	})
	return r.closeErr
}
