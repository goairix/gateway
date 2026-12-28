package admin

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/goairix/gateway/internal/config"
	"go.yaml.in/yaml/v3"
)

type RouteFields struct {
	Name         *string `json:"name"`
	Prefix       *string `json:"prefix"`
	Service      *string `json:"service"`
	Type         *string `json:"type"`
	Timeout      *string `json:"timeout"`
	LoadBalancer *string `json:"load_balancer"`
	StripPrefix  *bool   `json:"strip_prefix"`
	AuthScheme   *string `json:"auth_scheme"`
	AuthMode     *string `json:"auth_mode"`
}

func invalid(message string) error { return fmt.Errorf("%w：%s", ErrInvalid, message) }

func validText(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) < 0
}

func (f RouteFields) validate() error {
	for _, v := range []*string{f.Name, f.Service} {
		if v != nil && (!validText(*v) || strings.ContainsAny(*v, "/\\?#") || *v == "." || *v == "..") {
			return invalid("名称和服务需要有效标识")
		}
	}
	if v := f.Prefix; v != nil {
		segments := strings.Split(*v, "/")
		if !validText(*v) || !strings.HasPrefix(*v, "/") || strings.Contains(*v, "//") || strings.ContainsAny(*v, "\\?#") || slices.Contains(segments, ".") || slices.Contains(segments, "..") {
			return invalid("路由前缀需要有效的绝对路径")
		}
	}
	if f.Type != nil && !slices.Contains([]string{"http", "websocket", "sse"}, *f.Type) {
		return invalid("协议无效")
	}
	if f.LoadBalancer != nil && !slices.Contains([]string{"round_robin", "weighted", "random", "ip_hash", "least_conn"}, *f.LoadBalancer) {
		return invalid("负载均衡策略无效")
	}
	if f.Timeout != nil {
		if value, err := time.ParseDuration(*f.Timeout); err != nil || value <= 0 {
			return invalid("超时需要为正数时长")
		}
	}
	if f.AuthMode != nil && !slices.Contains([]string{"required", "optional", "none"}, *f.AuthMode) {
		if f.AuthScheme == nil || *f.AuthScheme != "" || *f.AuthMode != "" {
			return invalid("认证模式无效")
		}
	}
	if f.AuthScheme != nil && *f.AuthScheme == "" && f.AuthMode != nil && *f.AuthMode != "" {
		return invalid("移除认证时不能指定模式")
	}
	return nil
}

func (d *document) edit(c Change) ([]string, error) {
	_, diff, err := d.evaluateEdit(c)
	return diff, err
}

func (d *document) evaluateEdit(c Change) (*document, []string, error) {
	legacy := c.Operation == ""
	if legacy {
		if c.Fields != nil || c.Timeout == "" {
			return nil, nil, invalid("缺少操作类型或超时")
		}
		c.Operation = "update"
		c.Fields = &RouteFields{Timeout: &c.Timeout}
	} else if c.Timeout != "" {
		return nil, nil, invalid("请通过 fields 设置超时")
	}
	if c.Operation == "create" {
		if c.Route != "" || c.Fields == nil || c.Fields.Name == nil || c.Fields.Service == nil || c.Fields.Prefix == nil {
			return nil, nil, invalid("创建需要名称、前缀和服务")
		}
		d.editedRoute = len(d.Routes)
	} else {
		if c.Operation != "update" && c.Operation != "delete" {
			return nil, nil, invalid("不支持的路由操作")
		}
		if c.Route == "" || (c.Operation == "update") != (c.Fields != nil) {
			return nil, nil, invalid("变更参数与操作不匹配")
		}
		d.editedRoute = -1
		for i, r := range d.Routes {
			if r.Name == c.Route {
				if d.editedRoute >= 0 {
					return nil, nil, invalid("路由名称重复")
				}
				d.editedRoute = i
			}
		}
		if d.editedRoute < 0 {
			return nil, nil, invalid("找不到路由")
		}
	}
	if c.Fields != nil {
		if err := c.Fields.validate(); err != nil {
			return nil, nil, err
		}
	}
	d.pending = &c
	data, err := d.renderRemote()
	if err != nil {
		return nil, nil, err
	}
	next, err := loadDocument(d.localYAML, data, d.revision)
	if err != nil {
		return nil, nil, invalid("变更后的配置无法加载")
	}
	i := d.editedRoute
	if c.Operation == "delete" {
		if len(next.Routes) != len(d.Routes)-1 {
			return nil, nil, invalid("删除结果与网关加载结果不符")
		}
		return &next, []string{"删除 " + describeRoute(d.Routes[i])}, nil
	}
	if i >= len(next.Routes) {
		return nil, nil, invalid("网关未加载目标路由")
	}
	r := next.Routes[i]
	for j, other := range next.Routes {
		if j != i && (r.Name == other.Name || (r.Prefix != "" && r.Prefix == other.Prefix)) {
			return nil, nil, invalid("名称或路由前缀重复")
		}
	}
	if !legacy {
		if c.Fields.AuthScheme != nil && *c.Fields.AuthScheme == "" && r.Middleware.Auth != nil {
			return nil, nil, invalid("移除认证后仍存在继承的认证配置")
		}
		if a := r.Middleware.Auth; a != nil && !slices.Contains(d.AuthSchemes, a.Scheme) {
			return nil, nil, invalid("认证方案不存在或不可用")
		}
	}
	if c.Operation == "create" {
		return &next, []string{"新增 " + describeRoute(r)}, nil
	}
	if reflect.DeepEqual(d.Routes[i], r) {
		return nil, nil, invalid("路由配置未变化")
	}
	diff := []string{describeRoute(d.Routes[i]) + " → " + describeRoute(r)}
	if c.Fields.AuthScheme != nil && *c.Fields.AuthScheme == "" && d.Routes[i].Middleware.Auth != nil {
		diff = append(diff, fmt.Sprintf("移除整个认证配置及 %d 条子路径规则", len(d.Routes[i].Middleware.Auth.Rules)))
	}
	return &next, diff, nil
}

func describeRoute(r config.RouteConfig) string {
	typ := r.Type
	if typ == "" {
		typ = "http"
	}
	return fmt.Sprintf("%s，协议 %s，负载均衡 %s，剥离前缀 %t", summary(config.SummarizeRoutes([]config.RouteConfig{r})[0]), typ, r.LoadBalancer, r.StripPrefix)
}

// A mutation may touch a YAML node only if no aliases share it.
type yamlEdit struct{ refs map[*yaml.Node]bool }

func (e yamlEdit) writable(n *yaml.Node, kind yaml.Kind) error {
	if n.Kind != kind || e.refs[n] {
		return invalid("目标配置使用共享锚点或非直接定义的 YAML 值")
	}
	return nil
}

// Editing an implicit merge field could overwrite its inherited definition.
func (e yamlEdit) slot(m *yaml.Node, key string) (int, error) {
	if err := e.writable(m, yaml.MappingNode); err != nil {
		return 0, err
	}
	found := 0
	merged := false
	for i := 0; i < len(m.Content); i += 2 {
		k := m.Content[i]
		if k.Tag == "!!merge" {
			merged = true
			continue
		}
		if strings.EqualFold(k.Value, key) {
			if found != 0 {
				return 0, invalid("目标字段重复")
			}
			found = i + 1
		}
	}
	if merged && found == 0 {
		return 0, invalid("编辑目标继承了 YAML 合并字段")
	}
	return found, nil
}

func (e yamlEdit) node(m *yaml.Node, key string, kind yaml.Kind) (*yaml.Node, error) {
	i, err := e.slot(m, key)
	if err != nil {
		return nil, err
	}
	if i != 0 {
		n := m.Content[i]
		return n, e.writable(n, kind)
	}
	n := &yaml.Node{Kind: kind}
	m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, n)
	return n, nil
}

func (e yamlEdit) scalar(m *yaml.Node, key, tag, value string) error {
	node, err := e.node(m, key, yaml.ScalarNode)
	if err != nil {
		return err
	}
	node.Tag, node.Value = tag, value
	return nil
}

func (d *document) patchRoutes(root, routes *yaml.Node) error {
	e := yamlEdit{refs: map[*yaml.Node]bool{}}
	walkYAML(root, func(n *yaml.Node) {
		if n.Kind == yaml.AliasNode {
			e.refs[n.Alias] = true
		}
	})
	if err := e.writable(routes, yaml.SequenceNode); err != nil {
		return err
	}
	c := d.pending
	i := d.editedRoute
	var route *yaml.Node
	switch c.Operation {
	case "create":
		route = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		routes.Content = append(routes.Content, route)
	case "delete":
		if i < 0 || i >= len(routes.Content) {
			return invalid("找不到路由")
		}
		routes.Content = slices.Delete(routes.Content, i, i+1)
	default:
		if i < 0 || i >= len(routes.Content) {
			return invalid("找不到路由")
		}
		route = routes.Content[i]
	}
	if route != nil {
		f := c.Fields
		for _, item := range []struct {
			key   string
			value *string
		}{{"name", f.Name}, {"prefix", f.Prefix}, {"service", f.Service}, {"type", f.Type}, {"timeout", f.Timeout}, {"load_balancer", f.LoadBalancer}} {
			if item.value != nil {
				if err := e.scalar(route, item.key, "!!str", *item.value); err != nil {
					return err
				}
			}
		}
		if f.StripPrefix != nil {
			if err := e.scalar(route, "strip_prefix", "!!bool", strconv.FormatBool(*f.StripPrefix)); err != nil {
				return err
			}
		}
		if f.AuthScheme != nil || f.AuthMode != nil {
			if err := e.patchAuth(route, *f); err != nil {
				return err
			}
		}
	}
	// Deleting a route or auth subtree must not detach anchors referenced elsewhere.
	present := map[*yaml.Node]bool{}
	walkYAML(root, func(n *yaml.Node) { present[n] = true })
	for n := range present {
		if n.Kind == yaml.AliasNode && !present[n.Alias] {
			return invalid("删除目标包含其他配置引用的 YAML 锚点")
		}
	}
	return nil
}

func (e yamlEdit) patchAuth(route *yaml.Node, f RouteFields) error {
	remove := f.AuthScheme != nil && *f.AuthScheme == ""
	if remove {
		i, err := e.slot(route, "middleware")
		if err != nil || i == 0 {
			return err
		}
		m := route.Content[i]
		i, err = e.slot(m, "auth")
		if err == nil && i != 0 {
			m.Content = slices.Delete(m.Content, i-1, i+1)
		}
		return err
	}
	m, err := e.node(route, "middleware", yaml.MappingNode)
	if err != nil {
		return err
	}
	a, err := e.node(m, "auth", yaml.MappingNode)
	if err != nil {
		return err
	}
	if f.AuthScheme != nil {
		if err = e.scalar(a, "scheme", "!!str", *f.AuthScheme); err != nil {
			return err
		}
	}
	if f.AuthMode != nil {
		return e.scalar(a, "mode", "!!str", *f.AuthMode)
	}
	return nil
}
