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
	"strings"
	"time"

	shared "github.com/goairix/config"
	etcdsource "github.com/goairix/config/source/etcd"
	"github.com/goairix/gateway/config"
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
	Version    string `json:"version"`
	Route      string `json:"route"`
	Timeout    string `json:"timeout"`
	Reason     string `json:"reason"`
	RollbackID string `json:"rollback_id"`
}

type Snapshot struct {
	Version, Digest string
	Routes          []config.RouteConfig
	History         []Record
}

type Record struct {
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
	Snapshot
	revision        int64
	remoteYAML      []byte
	hasRemoteRoutes bool
	editedRoute     int
	editedTimeout   string

	rawRoutes []any
	effective *viper.Viper
}

// Keep the raw remote mapping for writes. Viper normalizes keys and includes bootstrap secrets.
func loadDocument(local, remote []byte, revision int64) (document, error) {
	d := document{revision: revision, remoteYAML: remote, effective: viper.New()}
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
	key, ok := field(overrides, "routes")
	d.hasRemoteRoutes = ok

	source := overrides
	if !ok {
		source = base
		key, ok = field(base, "routes")
	}
	if ok {
		d.rawRoutes, ok = source[key].([]any)
		if !ok {
			return d, errors.New("routes 必须为列表")
		}
	}
	data, err := yaml.Marshal(d.effective.AllSettings())
	if err != nil {
		return d, err
	}
	d.Routes, err = config.DecodeRoutes(data)
	if err != nil || len(d.Routes) != len(d.rawRoutes) {
		return d, errors.New("网关路由配置无效")
	}
	d.Digest = config.RouteDigest(d.Routes)
	d.Version = fmt.Sprintf("%d-%x", revision, sha256.Sum256(local))
	d.History = []Record{}
	return d, nil
}

// Replace only the routes value so unrelated YAML tags, anchors and comments survive publication.
func (d *document) renderRemote() ([]byte, error) {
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
		if strings.EqualFold(root.Content[i].Value, "routes") {
			if slot != 0 {
				return nil, fmt.Errorf("%w：routes 定义不唯一", ErrInvalid)
			}
			slot = i + 1
		}
	}
	if d.editedTimeout != "" && d.hasRemoteRoutes {
		if slot == 0 {
			return nil, fmt.Errorf("%w：无法直接编辑通过 YAML 合并继承的 routes", ErrInvalid)
		}
		if err := d.patchTimeout(root, root.Content[slot]); err != nil {
			return nil, err
		}
		return yaml.Marshal(doc)
	}
	value := new(yaml.Node)
	if err := value.Encode(d.rawRoutes); err != nil {
		return nil, err
	}
	if slot == 0 {
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "routes"}, value)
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
			return nil, fmt.Errorf("%w：其他配置引用了 routes 中的 YAML 锚点", ErrInvalid)
		}
		value.HeadComment, value.LineComment, value.FootComment = old.HeadComment, old.LineComment, old.FootComment
	}
	return yaml.Marshal(doc)
}

func (d *document) patchTimeout(root, routes *yaml.Node) error {
	if routes.Kind != yaml.SequenceNode || d.editedRoute >= len(routes.Content) {
		return fmt.Errorf("%w：需要直接定义的路由列表", ErrInvalid)
	}
	route := routes.Content[d.editedRoute]
	if route.Kind != yaml.MappingNode {
		return fmt.Errorf("%w：需要直接定义的路由条目", ErrInvalid)
	}
	var timeout *yaml.Node
	for i := 0; i < len(route.Content); i += 2 {
		key := route.Content[i]
		if strings.EqualFold(key.Value, "timeout") {
			if timeout != nil {
				return fmt.Errorf("%w：timeout 定义不唯一", ErrInvalid)
			}
			timeout = route.Content[i+1]
		}
	}
	if timeout != nil && timeout.Kind != yaml.ScalarNode {
		return fmt.Errorf("%w：timeout 必须为直接定义的标量", ErrInvalid)
	}
	shared := false
	walkYAML(root, func(n *yaml.Node) {
		if n.Kind == yaml.AliasNode && (n.Alias == routes || n.Alias == route || n.Alias == timeout) {
			shared = true
		}
	})
	if shared {
		return fmt.Errorf("%w：目标超时会同时修改其他 YAML 引用", ErrInvalid)
	}
	if timeout == nil {
		raw := d.rawRoutes[d.editedRoute].(map[string]any)
		key, _ := field(raw, "timeout")
		timeout = &yaml.Node{Kind: yaml.ScalarNode}
		route.Content = append(route.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, timeout)
	}
	timeout.Tag, timeout.Value = "!!str", d.editedTimeout
	return nil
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

func (d *document) editTimeout(c Change) ([]string, error) {
	value, err := time.ParseDuration(c.Timeout)
	if err != nil || value <= 0 || c.Route == "" {
		return nil, fmt.Errorf("%w：需要路由名称和正数时长", ErrInvalid)
	}
	index := -1
	for i, r := range d.Routes {
		if r.Name == c.Route {
			if index != -1 {
				return nil, fmt.Errorf("%w：路由名称重复", ErrInvalid)
			}
			index = i
		}
	}
	if index < 0 {
		return nil, fmt.Errorf("%w：找不到路由", ErrInvalid)
	}
	r := d.Routes[index]
	if r.Timeout == value {
		return nil, fmt.Errorf("%w：超时值未变化", ErrInvalid)
	}
	raw, ok := d.rawRoutes[index].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w：路由格式无效", ErrInvalid)
	}
	key, _ := field(raw, "timeout")
	raw[key] = value.String()
	d.editedRoute, d.editedTimeout = index, value.String()
	return []string{fmt.Sprintf("%s 超时 %s → %s", r.Name, r.Timeout, value)}, nil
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
	schemes := d.effective.GetStringMap("auth_schemes")
	for _, r := range routes {
		if a := r.Middleware.Auth; a != nil {
			scheme, _ := schemes[a.Scheme].(map[string]any)
			typ, _ := scheme["type"].(string)
			if (typ != "jwt" && typ != "api_key" && typ != "oauth2") || scheme[typ] == nil {
				return nil, fmt.Errorf("%w：历史路由引用了不可用的认证方案", ErrInvalid)
			}
		}
	}
	var diff []string
	before, after := config.SummarizeRoutes(d.Routes), config.SummarizeRoutes(routes)
	for i := 0; i < max(len(before), len(after)); i++ {
		switch {
		case i >= len(before):
			diff = append(diff, "新增 "+summary(after[i]))
		case i >= len(after):
			diff = append(diff, "删除 "+summary(before[i]))
		case !reflect.DeepEqual(d.rawRoutes[i], target[i]):
			line := summary(before[i]) + " → " + summary(after[i])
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
	d.editedTimeout = ""
	return diff, nil
}

func privateChanges(before, after any) []string {
	a, _ := before.(map[string]any)
	b, _ := after.(map[string]any)
	a, b = maps.Clone(a), maps.Clone(b)
	var changed []string
	for _, key := range []string{"name", "prefix", "service", "timeout", "type", "strip_prefix", "retry", "load_balancer", "middleware", "canary", "websocket", "sse", "max_request_body_size"} {
		ak, hasA := field(a, key)
		bk, hasB := field(b, key)
		switch key {
		case "name", "prefix", "service", "timeout":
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
	before, err := yaml.Marshal(d.rawRoutes)
	if err != nil {
		return nil, err
	}
	var changes []string
	checks := []clientv3.Cmp{clientv3.Compare(clientv3.ModRevision(s.key), "=", d.revision)}
	action := "publish"
	if c.RollbackID != "" {
		if !recordID.MatchString(c.RollbackID) || c.Timeout != "" || c.Route != "" {
			return nil, fmt.Errorf("%w：回滚参数无效", ErrInvalid)
		}
		key := s.key + "/admin/snapshots/" + c.RollbackID
		res, err := s.client.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if len(res.Kvs) == 0 {
			return nil, fmt.Errorf("%w：回滚版本不存在", ErrInvalid)
		}
		checks = append(checks, clientv3.Compare(clientv3.ModRevision(key), "=", res.Kvs[0].ModRevision))
		changes, err = d.restore(res.Kvs[0].Value)
		if err != nil {
			return nil, err
		}
		action = "rollback"
	} else {
		changes, err = d.editTimeout(c)
		if err != nil {
			return nil, err
		}
	}
	data, err := d.renderRemote()
	if err != nil {
		return nil, err
	}
	if !commit {
		return changes, nil
	}
	r := Record{RollbackID: c.RollbackID, ID: rand.Text(), Time: time.Now().UTC(), Actor: actor, Reason: c.Reason, Action: action}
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
	return changes, nil
}
