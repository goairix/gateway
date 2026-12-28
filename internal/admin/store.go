package admin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	shared "github.com/goairix/config"
	etcdsource "github.com/goairix/config/source/etcd"
	// 确保管理端与测试直接导入 internal/admin 时，所有内置与自定义认证驱动校验器均已注册。
	_ "github.com/goairix/gateway/internal/auth"
	"github.com/goairix/gateway/internal/config"
	"github.com/spf13/viper"
	clientv3 "go.etcd.io/etcd/client/v3"
	"go.yaml.in/yaml/v3"
)

var (
	ErrReadOnly = errors.New("静态配置只读")
	ErrConflict = errors.New("配置版本已变化")
	ErrInvalid  = errors.New("无效变更")
	recordID    = regexp.MustCompile("^[A-Z2-7]{26,}$")
)

type Change struct {
	Service    string       `json:"service"`
	InstanceID string       `json:"instance_id"`
	Weight     *int         `json:"weight"`
	Operation  string       `json:"operation"`
	Fields     *RouteFields `json:"fields"`
	Version    string       `json:"version"`
	Route      string       `json:"route"`
	Timeout    string       `json:"timeout"`
	Reason     string       `json:"reason"`
	RollbackID string       `json:"rollback_id"`
}

type AuthSchemeSummary struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	Header     string   `json:"header,omitempty"`
	Query      string   `json:"query,omitempty"`
	Algorithms []string `json:"algorithms,omitempty"`
}

type GlobalPolicies struct {
	DiscoveryType        string              `json:"discovery_type"`
	MaxRequestBodySize   int64               `json:"max_request_body_size"`
	RateLimitAlgorithm   string              `json:"rate_limit_algorithm"`
	RateLimitMaxKeys     int                 `json:"rate_limit_max_keys"`
	RequestSignEnabled   bool                `json:"request_sign_enabled"`
	RequestSignAlgorithm string              `json:"request_sign_algorithm,omitempty"`
	CORSOrigins          []string            `json:"cors_origins"`
	TrustedProxiesCount  int                 `json:"trusted_proxies_count"`
	AuthSchemeDetails    []AuthSchemeSummary `json:"auth_scheme_details"`
}

type Snapshot struct {
	ServiceControls              []config.ServiceControl
	Version, Digest, RoutePrefix string
	Routes                       []config.RouteConfig
	History                      []Record
	AuthSchemes                  []string
	Policies                     *GlobalPolicies
}

type Record struct {
	Target     string    `json:"target,omitempty"`
	Scope      string    `json:"scope,omitempty"`
	Version    string    `json:"version,omitempty"`
	Changes    []string  `json:"changes,omitempty"`
	ID         string    `json:"id"`
	Time       time.Time `json:"time"`
	Actor      string    `json:"actor"`
	Reason     string    `json:"reason"`
	Action     string    `json:"action"`
	RollbackID string    `json:"rollback_id,omitempty"`
}

type Store struct {
	path, key string
	client    *clientv3.Client
	timeout   time.Duration
}

func Open(path string) (*Store, error) {
	if err := config.LoadCenterEnv(); err != nil {
		return nil, err
	}
	v := viper.New()
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		return nil, err
	}
	center, err := shared.DecodeCenter(v)
	if err != nil {
		return nil, err
	}
	s := &Store{path: path}
	if center == nil || center.Type == "" || center.Type == "static" {
		return s, nil
	}
	if center.Type != "etcd" {
		return nil, errors.New("不支持的配置中心类型")
	}
	cfg, err := etcdsource.Decode(v.Sub("config_center.etcd"))
	if err != nil {
		return nil, err
	}
	if cfg == nil || len(cfg.Endpoints) == 0 || cfg.Key == "" {
		return nil, errors.New("etcd 需要 endpoints 和 key")
	}
	if (cfg.Username == "") != (cfg.Password == "") {
		return nil, errors.New("etcd 用户名与密码须同时配置")
	}
	for _, address := range cfg.Endpoints {
		if !strings.Contains(address, "://") && !strings.HasPrefix(address, "//") && !strings.HasPrefix(address, "unix:") && !strings.HasPrefix(address, "unixs:") {
			address = "//" + address
		}
		u, err := url.Parse(address)
		if err != nil || u.User != nil {
			return nil, errors.New("etcd endpoint 无效或包含凭据")
		}
		if cfg.Username != "" && !cfg.AllowInsecureAuth && (u.Scheme != "https" || u.Hostname() == "") {
			return nil, errors.New("etcd 凭据要求 HTTPS")
		}
	}
	s.key, s.timeout = cfg.Key, cfg.Timeout
	if s.timeout <= 0 {
		s.timeout = 5 * time.Second
	}
	s.client, err = clientv3.New(clientv3.Config{Endpoints: cfg.Endpoints, DialTimeout: s.timeout, Username: cfg.Username, Password: cfg.Password})
	if err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() {
	if s.client != nil {
		_ = s.client.Close()
	}
}
func (s *Store) Mode() string {
	if s.client == nil {
		return "static"
	}
	return "etcd"
}

type document struct {
	healthPath string
	Snapshot
	revision        int64
	remoteYAML      []byte
	hasRemoteRoutes bool
	editedRoute     int
	pending         *Change
	localYAML       []byte

	rawControls       []any
	hasRemoteControls bool
	rawRoutes         []any
	effective         *viper.Viper
}

// Keep the raw remote mapping for writes. Viper normalizes keys and includes bootstrap secrets.
func loadDocument(local, remote []byte, revision int64) (document, error) {
	d := document{revision: revision, remoteYAML: remote, localYAML: local, effective: viper.New()}
	var overrides map[string]any
	d.effective.SetConfigType("yaml")
	if err := d.effective.ReadConfig(bytes.NewReader(local)); err != nil {
		return d, errors.New("本地配置无法读取")
	}
	var base map[string]any
	if err := yaml.Unmarshal(local, &base); err != nil {
		return d, errors.New("本地 YAML 无效")
	}
	if len(remote) > 0 {
		if err := yaml.Unmarshal(remote, &overrides); err != nil || overrides == nil {
			return d, errors.New("远端 YAML 无效")
		}
		for k, value := range overrides {
			if !compatible(d.effective.Get(k), value) {
				return d, errors.New("配置结构与本地配置不兼容")
			}
		}
		if err := d.effective.MergeConfig(bytes.NewReader(remote)); err != nil {
			return d, errors.New("远端配置无法合并")
		}
	}
	var err error
	d.rawRoutes, d.hasRemoteRoutes, err = effectiveList(base, overrides, "routes")
	if err != nil {
		return d, err
	}
	d.rawControls, d.hasRemoteControls, err = effectiveList(base, overrides, "service_controls")
	if err != nil {
		return d, err
	}
	data, err := yaml.Marshal(d.effective.AllSettings())
	if err != nil {
		return d, err
	}
	cfg, err := config.DecodeDocument(data)
	if err != nil || len(cfg.Routes) != len(d.rawRoutes) || len(cfg.ServiceControls) != len(d.rawControls) {
		return d, errors.New("网关路由或服务控制配置无效")
	}
	d.healthPath = cfg.Health.Path
	d.Routes = cfg.Routes
	d.RoutePrefix = cfg.Server.EffectiveRoutePrefix()
	d.ServiceControls = cfg.ServiceControls
	if d.ServiceControls == nil {
		d.ServiceControls = []config.ServiceControl{}
	}
	d.Digest = config.RouteStateDigest(d.Routes, d.ServiceControls)
	d.Version = fmt.Sprintf("%d-%x", revision, sha256.Sum256(local))
	d.History = []Record{}
	d.AuthSchemes = []string{}
	schemeDetails := make([]AuthSchemeSummary, 0, len(cfg.AuthSchemes))
	for name, scheme := range cfg.AuthSchemes {
		if scheme.Usable() {
			d.AuthSchemes = append(d.AuthSchemes, name)
			detail := AuthSchemeSummary{Name: name, Type: scheme.Type}
			switch strings.ToLower(strings.TrimSpace(scheme.Type)) {
			case "jwt":
				if scheme.JWT != nil {
					detail.Header = scheme.JWT.Header
					detail.Algorithms = slices.Clone(scheme.JWT.Algorithms)
				}
			case "api_key":
				if scheme.APIKey != nil {
					detail.Header = scheme.APIKey.Header
					detail.Query = scheme.APIKey.Query
				}
			}
			schemeDetails = append(schemeDetails, detail)
		}
	}
	slices.Sort(d.AuthSchemes)
	slices.SortFunc(schemeDetails, func(a, b AuthSchemeSummary) int { return strings.Compare(a.Name, b.Name) })
	corsOrigins := cfg.CORS.AllowedOrigins
	if corsOrigins == nil {
		corsOrigins = []string{}
	}
	d.Policies = &GlobalPolicies{
		DiscoveryType:        cfg.Discovery.Type,
		MaxRequestBodySize:   cfg.Server.MaxRequestBodySize,
		RateLimitAlgorithm:   cfg.RateLimit.Algorithm,
		RateLimitMaxKeys:     cfg.RateLimit.MaxKeys,
		RequestSignEnabled:   cfg.RequestSign.Enabled,
		RequestSignAlgorithm: cfg.RequestSign.Algorithm,
		CORSOrigins:          slices.Clone(corsOrigins),
		TrustedProxiesCount:  len(cfg.Server.TrustedProxies),
		AuthSchemeDetails:    schemeDetails,
	}
	return d, nil
}

func effectiveList(base, overrides map[string]any, name string) ([]any, bool, error) {
	key, remote := field(overrides, name)
	raw := overrides[key]
	if !remote {
		var present bool
		key, present = field(base, name)
		if !present {
			return []any{}, false, nil
		}
		raw = base[key]
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, remote, fmt.Errorf("%s 必须为列表", name)
	}
	return items, remote, nil
}

func (d *document) renderRemote() ([]byte, error) {
	if d.pending != nil {
		return d.renderSection("routes", d.hasRemoteRoutes, d.rawRoutes, d.patchRoutes)
	}
	return d.renderSection("routes", d.hasRemoteRoutes, d.rawRoutes, nil)
}

// Replace or patch a single section; keep unrelated YAML tags, anchors and comments.
func (d *document) renderSection(name string, remote bool, items []any, patch func(*yaml.Node, *yaml.Node) error) ([]byte, error) {
	root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	if len(bytes.TrimSpace(d.remoteYAML)) != 0 {
		decoder := yaml.NewDecoder(bytes.NewReader(d.remoteYAML))
		if err := decoder.Decode(doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%w：远端 YAML 必须为映射", ErrInvalid)
		}
		if decoder.Decode(&yaml.Node{}) != io.EOF {
			return nil, fmt.Errorf("%w：不支持写入多文档 YAML", ErrInvalid)
		}
		root = doc.Content[0]
	}
	var slot int
	for i := 0; i < len(root.Content); i += 2 {
		if strings.EqualFold(root.Content[i].Value, name) {
			if slot != 0 {
				return nil, fmt.Errorf("%w：%s 定义不唯一", ErrInvalid, name)
			}
			slot = i + 1
		}
	}
	if patch != nil {
		if slot == 0 {
			if remote {
				return nil, fmt.Errorf("%w：目标配置通过 YAML 合并继承", ErrInvalid)
			}
			value := new(yaml.Node)
			if err := value.Encode(items); err != nil {
				return nil, err
			}
			root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, value)
			slot = len(root.Content) - 1
		}
		if err := patch(root, root.Content[slot]); err != nil {
			return nil, err
		}
		return yaml.Marshal(doc)
	}
	value := new(yaml.Node)
	if err := value.Encode(items); err != nil {
		return nil, err
	}
	if slot == 0 {
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, value)
	} else {
		old := root.Content[slot]
		root.Content[slot] = value
		detached := make(map[*yaml.Node]bool)
		walkYAML(old, func(n *yaml.Node) { detached[n] = true })
		unsafeAlias := false
		walkYAML(root, func(n *yaml.Node) {
			if n.Kind == yaml.AliasNode && detached[n.Alias] {
				unsafeAlias = true
			}
		})
		if unsafeAlias {
			return nil, fmt.Errorf("%w：其他配置引用了 %s 中的 YAML 锚点", ErrInvalid, name)
		}
		value.HeadComment, value.LineComment, value.FootComment = old.HeadComment, old.LineComment, old.FootComment
	}
	return yaml.Marshal(doc)
}

func walkYAML(node *yaml.Node, visit func(*yaml.Node)) {
	visit(node)
	for _, child := range node.Content {
		walkYAML(child, visit)
	}
}

func compatible(local, remote any) bool {
	if local == nil {
		return true
	}
	l, lmap := local.(map[string]any)
	r, rmap := remote.(map[string]any)
	if lmap != rmap {
		return false
	}
	for k, v := range r {
		if !compatible(l[strings.ToLower(k)], v) {
			return false
		}
	}
	return true
}

func field(m map[string]any, name string) (string, bool) {
	for k := range m {
		if strings.EqualFold(k, name) {
			return k, true
		}
	}
	return name, false
}

func (s *Store) read(ctx context.Context, history bool) (document, error) {
	local, err := os.ReadFile(s.path)
	if err != nil {
		return document{}, err
	}
	if s.client == nil {
		return loadDocument(local, nil, 0)
	}
	ops := []clientv3.Op{clientv3.OpGet(s.key)}
	if history {
		ops = append(ops, clientv3.OpGet(s.key+"/admin/history/", clientv3.WithPrefix(), clientv3.WithSort(clientv3.SortByModRevision, clientv3.SortDescend), clientv3.WithLimit(50)))
	}
	result, err := s.client.Txn(ctx).Then(ops...).Commit()
	if err != nil {
		return document{}, err
	}
	var remote []byte
	var rev int64
	if kv := result.Responses[0].GetResponseRange().Kvs; len(kv) > 0 {
		remote, rev = kv[0].Value, kv[0].ModRevision
	}
	d, err := loadDocument(local, remote, rev)
	if err != nil {
		return d, err
	}
	if history {
		for _, kv := range result.Responses[1].GetResponseRange().Kvs {
			var r Record
			if err := json.Unmarshal(kv.Value, &r); err != nil {
				return d, errors.New("审计记录损坏")
			}
			d.History = append(d.History, r)
		}
	}
	return d, nil
}

func (s *Store) Read(ctx context.Context) (Snapshot, error) {
	if s.client != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.timeout)
		defer cancel()
	}
	d, err := s.read(ctx, true)
	return d.Snapshot, err
}

func (d *document) restore(data []byte) ([]string, error) {
	var target []any
	if err := yaml.Unmarshal(data, &target); err != nil {
		return nil, errors.New("历史快照损坏")
	}
	raw, err := yaml.Marshal(map[string]any{"routes": target})
	if err != nil {
		return nil, err
	}
	routes, err := config.DecodeRoutes(raw)
	if err != nil || len(routes) != len(target) {
		return nil, errors.New("历史路由无效")
	}
	for _, r := range routes {
		if a := r.Middleware.Auth; a.RequiresScheme() && !slices.Contains(d.AuthSchemes, a.Scheme) {
			return nil, fmt.Errorf("%w：历史路由引用了不可用的认证方案", ErrInvalid)
		}
	}
	var diff []string
	before, after := d.Routes, routes
	for i := 0; i < max(len(before), len(after)); i++ {
		switch {
		case i >= len(before):
			diff = append(diff, "新增 "+describeRoute(after[i]))
		case i >= len(after):
			diff = append(diff, "删除 "+describeRoute(before[i]))
		case !reflect.DeepEqual(d.rawRoutes[i], target[i]):
			line := describeRoute(before[i]) + " → " + describeRoute(after[i])
			// Any fields outside the allowlist can contain credentials.
			if fields := privateChanges(d.rawRoutes[i], target[i]); len(fields) > 0 {
				line += "；" + strings.Join(fields, "、") + " 有变化（值已隐藏）"
			}
			diff = append(diff, line)
		}
	}
	if len(diff) == 0 {
		return nil, fmt.Errorf("%w：历史路由与当前版本相同", ErrInvalid)
	}
	d.rawRoutes = target
	d.pending = nil
	return diff, nil
}

func privateChanges(before, after any) []string {
	a, _ := before.(map[string]any)
	b, _ := after.(map[string]any)
	a, b = maps.Clone(a), maps.Clone(b)
	var changed []string
	for _, key := range []string{"name", "prefix", "service", "timeout", "type", "strip_prefix", "retry", "circuit_breaker", "upstream_tls", "load_balancer", "middleware", "canary", "websocket", "sse", "max_request_body_size"} {
		ak, hasA := field(a, key)
		bk, hasB := field(b, key)
		switch key {
		case "name", "prefix", "service", "timeout", "type", "load_balancer", "strip_prefix":
		default:
			if hasA != hasB || !reflect.DeepEqual(a[ak], b[bk]) {
				changed = append(changed, key)
			}
		}
		delete(a, ak)
		delete(b, bk)
	}
	if !reflect.DeepEqual(a, b) {
		changed = append(changed, "其他路由字段")
	}
	return changed
}

func summary(r config.RouteSummary) string {
	return fmt.Sprintf("%s [%s → %s，超时 %s，认证 %s]", r.Name, r.Prefix, r.Service, r.Timeout, r.Auth)
}

func (s *Store) Change(ctx context.Context, c Change, actor string, commit bool) ([]string, error) {
	if s.client == nil {
		return nil, ErrReadOnly
	}
	c.Reason = strings.TrimSpace(c.Reason)
	if commit && (actor == "" || c.Reason == "") {
		return nil, fmt.Errorf("%w：提交需要操作人和原因", ErrInvalid)
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	d, err := s.read(ctx, false)
	if err != nil {
		return nil, err
	}
	if c.Version != d.Version {
		return nil, ErrConflict
	}
	checks := []clientv3.Cmp{clientv3.Compare(clientv3.ModRevision(s.key), "=", d.revision)}
	action := c.Operation
	var historical []byte
	if c.RollbackID != "" {
		if !recordID.MatchString(c.RollbackID) || c.Timeout != "" || c.Route != "" || c.Operation != "" || c.Fields != nil || c.Service != "" || c.InstanceID != "" || c.Weight != nil {
			return nil, invalid("回滚参数无效")
		}
		key := s.key + "/admin/snapshots/" + c.RollbackID
		res, err := s.client.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if len(res.Kvs) == 0 {
			return nil, invalid("回滚版本不存在")
		}
		checks = append(checks, clientv3.Compare(clientv3.ModRevision(key), "=", res.Kvs[0].ModRevision))
		historical = res.Kvs[0].Value
		action = "rollback"
	} else if action == "" {
		action = "publish"
	}
	r := Record{RollbackID: c.RollbackID, ID: rand.Text(), Time: time.Now().UTC(), Actor: actor, Reason: c.Reason, Action: action, Version: d.Version}
	changes, data, before, err := d.prepareRelease(c, historical, &r)
	if err != nil {
		return nil, err
	}
	if !commit {
		return changes, nil
	}
	metadata, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	history, snapshot := s.key+"/admin/history/"+r.ID, s.key+"/admin/snapshots/"+r.ID
	checks = append(checks, clientv3.Compare(clientv3.Version(history), "=", 0), clientv3.Compare(clientv3.Version(snapshot), "=", 0))
	result, err := s.client.Txn(ctx).If(checks...).Then(clientv3.OpPut(s.key, string(data)), clientv3.OpPut(history, string(metadata)), clientv3.OpPut(snapshot, string(before))).Commit()
	if err != nil {
		return nil, err
	}
	if !result.Succeeded {
		return nil, ErrConflict
	}
	s.pruneHistory(ctx, 100)
	return changes, nil
}

// pruneHistory 保留最近 keep 条发布历史与快照，避免 etcd 键空间无限增长。
func (s *Store) pruneHistory(ctx context.Context, keep int) {
	if s.client == nil || keep <= 0 {
		return
	}
	prefix := s.key + "/admin/history/"
	res, err := s.client.Get(ctx, prefix, clientv3.WithPrefix(), clientv3.WithSort(clientv3.SortByCreateRevision, clientv3.SortDescend), clientv3.WithKeysOnly())
	if err != nil || len(res.Kvs) <= keep {
		return
	}
	for _, kv := range res.Kvs[keep:] {
		histKey := string(kv.Key)
		id := strings.TrimPrefix(histKey, prefix)
		_, _ = s.client.Delete(ctx, histKey)
		if id != "" {
			_, _ = s.client.Delete(ctx, s.key+"/admin/snapshots/"+id)
		}
	}
}
