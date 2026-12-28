package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

var errUndoConflict = errors.New("撤销冲突")

func conflict(target, reason string) error {
	return fmt.Errorf("%w：%s · %s。请核对当前配置后手动修改", errUndoConflict, target, reason)
}

// Private snapshot values are YAML fragments. Only explicitly public scalars reach Record.
type releasePatch struct {
	Undo                    int `json:"undo"`
	RouteBefore, RouteAfter string
	Index                   int
	Service, Instance       string
	Fields                  []releaseField
}
type releaseField struct{ Path, Before, After string }

var routeScalarFields = []string{"name", "prefix", "service", "type", "timeout", "load_balancer", "strip_prefix"}
var publicRouteFields = slices.Concat(routeScalarFields, []string{"middleware.auth.scheme", "middleware.auth.mode", "middleware.rate_limit", "retry", "circuit_breaker"})

func (p releasePatch) valid() bool {
	if p.Undo != 1 || len(p.Fields) == 0 {
		return false
	}
	if p.Service != "" {
		if len(p.Fields) != 1 || p.RouteBefore != "" || p.RouteAfter != "" {
			return false
		}
		f := p.Fields[0]
		if f.Path == "weight" {
			return p.Instance != ""
		}
		return (f.Before == "true" || f.Before == "false") && (f.After == "true" || f.After == "false") &&
			((f.Path == "paused" && p.Instance == "") || (f.Path == "offline" && p.Instance != ""))
	}
	if p.RouteBefore == "" || p.RouteAfter == "" {
		if len(p.Fields) != 1 || p.Fields[0].Path != "" {
			return false
		}
		f := p.Fields[0]
		if p.RouteBefore == "" {
			return p.RouteAfter != "" && f.Before == "" && f.After != ""
		}
		return f.Before != "" && f.After == ""
	}
	for _, f := range p.Fields {
		if !slices.Contains(publicRouteFields, f.Path) && f.Path != "middleware.auth" {
			return false
		}
	}
	return true
}

func (p releasePatch) target() string {
	if p.Service != "" {
		if p.Instance != "" {
			return "实例 " + p.Service + " / " + p.Instance
		}
		return "服务 " + p.Service
	}
	if p.RouteAfter != "" && p.RouteBefore != "" && p.RouteBefore != p.RouteAfter {
		return "路由 " + p.RouteBefore + " → " + p.RouteAfter
	}
	if p.RouteBefore != "" {
		return "路由 " + p.RouteBefore
	}
	return "路由 " + p.RouteAfter
}

func (p *releasePatch) reverse() {
	p.RouteBefore, p.RouteAfter = p.RouteAfter, p.RouteBefore
	for i := range p.Fields {
		f := &p.Fields[i]
		f.Before, f.After = f.After, f.Before
	}
}

func (d *document) prepareRelease(c Change, historical []byte, rec *Record) ([]string, []byte, []byte, error) {
	var p releasePatch
	var data []byte
	var err error
	if c.RollbackID != "" && bytes.HasPrefix(historical, []byte(`{"undo":`)) {
		if json.Unmarshal(historical, &p) != nil || !p.valid() {
			return nil, nil, nil, invalid("历史变更数据损坏")
		}
		data, err = d.undo(p)
		if err != nil {
			return nil, nil, nil, err
		}
		p.reverse()
	} else {
		var diff []string
		var legacy []byte
		diff, data, legacy, err = d.prepare(c, historical)
		if err != nil {
			return nil, nil, nil, err
		}
		if c.RollbackID != "" {
			rec.Scope = "section"
			rec.Changes = diff
			rec.Target = "路由配置段"
			if bytes.HasPrefix(legacy, []byte("service_controls:")) {
				rec.Target = "服务控制配置段"
			}
			return append([]string{"旧记录将恢复整个" + rec.Target + "，覆盖该段后续修改"}, diff...), data, legacy, nil
		}
		next, e := loadDocument(d.localYAML, data, d.revision)
		if e != nil {
			return nil, nil, nil, e
		}
		p, err = d.releaseDiff(&next, c)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	rec.Scope = "change"
	rec.Target = p.target()
	for _, f := range p.Fields {
		rec.Changes = append(rec.Changes, f.description()...)
	}
	snapshot, err := json.Marshal(p)
	return rec.Changes, data, snapshot, err
}

func (d *document) controlValue(service, instance, path string) string {
	for _, s := range d.ServiceControls {
		if s.Service != service {
			continue
		}
		if path == "paused" {
			return strconv.FormatBool(s.Paused)
		}
		for _, v := range s.Instances {
			if v.ID != instance {
				continue
			}
			if path == "offline" {
				return strconv.FormatBool(v.Offline)
			}
			if v.Weight != nil {
				return strconv.Itoa(*v.Weight)
			}
		}
	}
	if path == "weight" {
		return ""
	}
	return "false"
}

func (d *document) releaseDiff(next *document, c Change) (releasePatch, error) {
	p := releasePatch{Undo: 1, Index: d.editedRoute, Service: c.Service, Instance: c.InstanceID}
	if serviceAction(c.Operation) {
		path := "paused"
		if c.Operation == "instance_weight" {
			path = "weight"
		} else if c.InstanceID != "" {
			path = "offline"
		}
		p.Fields = []releaseField{{path, d.controlValue(c.Service, c.InstanceID, path), next.controlValue(c.Service, c.InstanceID, path)}}
		return p, nil
	}
	var old, newNode *yaml.Node
	var err error
	if c.Operation != "create" {
		p.RouteBefore = d.Routes[p.Index].Name
		old, err = d.routeNode(p.Index)
		if err != nil {
			return p, err
		}
	}
	if c.Operation != "delete" {
		p.RouteAfter = next.Routes[p.Index].Name
		newNode, err = next.routeNode(p.Index)
		if err != nil {
			return p, err
		}
	}
	paths := []string{""}
	if old != nil && newNode != nil {
		paths = slices.Clone(routeScalarFields)
		if c.Fields != nil && (c.Fields.AuthScheme != nil || c.Fields.AuthMode != nil) {
			if lookup(old, "middleware.auth") == nil || lookup(newNode, "middleware.auth") == nil {
				paths = append(paths, "middleware.auth")
			} else {
				paths = append(paths, "middleware.auth.scheme", "middleware.auth.mode")
			}
		}
		if c.Fields != nil && c.Fields.RateLimitQPS != nil {
			paths = append(paths, "middleware.rate_limit")
		}
		if c.Fields != nil && (c.Fields.RetryCount != nil || c.Fields.RetryConditions != nil) {
			paths = append(paths, "retry")
		}
		if c.Fields != nil && (c.Fields.CircuitBreakerEnabled != nil || c.Fields.CircuitBreakerThreshold != nil || c.Fields.CircuitBreakerTimeout != nil) {
			paths = append(paths, "circuit_breaker")
		}
	}
	for _, path := range paths {
		a, b := lookup(old, path), lookup(newNode, path)
		if sameFragment(a, b) {
			continue
		}
		x, e := fragment(a)
		if e != nil {
			return p, e
		}
		y, e := fragment(b)
		if e != nil {
			return p, e
		}
		p.Fields = append(p.Fields, releaseField{path, x, y})
	}
	return p, nil
}

func (d *document) routeNode(index int) (*yaml.Node, error) {
	data := d.remoteYAML
	if !d.hasRemoteRoutes {
		data = d.localYAML
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) > 0 {
		seq := lookup(doc.Content[0], "routes")
		if seq != nil && seq.Kind == yaml.SequenceNode && index < len(seq.Content) {
			return seq.Content[index], nil
		}
	}
	// Materialized inherited lists are already decoded by the config loader.
	var n yaml.Node
	err := n.Encode(d.rawRoutes[index])
	return &n, err
}

func lookup(n *yaml.Node, path string) *yaml.Node {
	if path == "" {
		return n
	}
	for _, key := range strings.Split(path, ".") {
		if n == nil || n.Kind != yaml.MappingNode {
			return nil
		}
		var child *yaml.Node
		for i := 0; i < len(n.Content); i += 2 {
			if strings.EqualFold(n.Content[i].Value, key) {
				child = n.Content[i+1]
				break
			}
		}
		n = child
	}
	return n
}
func fragment(n *yaml.Node) (string, error) {
	if n == nil {
		return "", nil
	}
	data, err := yaml.Marshal(n)
	return string(data), err
}
func parseFragment(s string) (*yaml.Node, error) {
	if s == "" {
		return nil, nil
	}
	var doc yaml.Node
	if yaml.Unmarshal([]byte(s), &doc) != nil || len(doc.Content) != 1 {
		return nil, errors.New("历史字段引用了外部 YAML 定义")
	}
	return doc.Content[0], nil
}

func displayValue(n *yaml.Node) string {
	if n == nil {
		return "未设置"
	}
	if n.Kind != yaml.ScalarNode || (n.Tag != "!!str" && n.Tag != "!!bool" && n.Tag != "!!int") {
		return "已设置（值已隐藏）"
	}
	return n.Value
}
func (f releaseField) description() []string {
	if f.Path == "weight" || f.Path == "paused" || f.Path == "offline" {
		label := func(s string) string {
			if s == "" {
				return "跟随服务发现"
			}
			return s
		}
		return []string{fmt.Sprintf("%s  %s → %s", f.Path, label(f.Before), label(f.After))}
	}
	a, _ := parseFragment(f.Before)
	b, _ := parseFragment(f.After)
	if f.Path == "" {
		action := "新增路由"
		if f.After == "" {
			action = "删除路由"
		}
		out := []string{action}
		for _, k := range publicRouteFields {
			x, y := lookup(a, k), lookup(b, k)
			if x != nil || y != nil {
				out = append(out, k+"  "+displayValue(x)+" → "+displayValue(y))
			}
		}
		return out
	}
	if f.Path == "middleware.auth" {
		lines := []string{"middleware.auth  " + presence(f.Before) + " → " + presence(f.After)}
		for _, key := range []string{"scheme", "mode"} {
			x, y := lookup(a, key), lookup(b, key)
			if !sameFragment(x, y) {
				lines = append(lines, "middleware.auth."+key+"  "+displayValue(x)+" → "+displayValue(y))
			}
		}
		rules := func(n *yaml.Node) int {
			v := lookup(n, "rules")
			if v != nil && v.Kind == yaml.SequenceNode {
				return len(v.Content)
			}
			return 0
		}
		if previous, next := rules(a), rules(b); previous != 0 || next != 0 {
			lines = append(lines, fmt.Sprintf("鉴权子路径规则  %d → %d 条（内容已隐藏）", previous, next))
		}
		return lines
	}
	if f.Path == "middleware.rate_limit" || f.Path == "retry" || f.Path == "circuit_breaker" {
		return []string{f.Path + "  " + summarizeGovernanceNode(f.Path, a) + " → " + summarizeGovernanceNode(f.Path, b)}
	}
	return []string{f.Path + "  " + displayValue(a) + " → " + displayValue(b)}
}

func summarizeGovernanceNode(path string, n *yaml.Node) string {
	if n == nil {
		return "未启用"
	}
	switch path {
	case "middleware.rate_limit":
		return fmt.Sprintf("QPS=%s", displayValue(lookup(n, "qps")))
	case "retry":
		return fmt.Sprintf("count=%s", displayValue(lookup(n, "count")))
	case "circuit_breaker":
		return fmt.Sprintf("threshold=%s, timeout=%s", displayValue(lookup(n, "threshold")), displayValue(lookup(n, "timeout")))
	default:
		return "已设置"
	}
}
func presence(s string) string {
	if s == "" {
		return "未设置"
	}
	return "已设置"
}

// Match YAML structure and scalar types without coupling rollback to comments or layout.
func sameFragment(current, expected *yaml.Node) bool {
	if current == nil || expected == nil {
		return current == expected
	}
	if current.Kind != expected.Kind || current.Tag != expected.Tag || current.Value != expected.Value || current.Anchor != expected.Anchor || len(current.Content) != len(expected.Content) {
		return false
	}
	for i, n := range current.Content {
		if !sameFragment(n, expected.Content[i]) {
			return false
		}
	}
	return true
}

func (d *document) undo(p releasePatch) ([]byte, error) {
	target := p.target()
	if p.Service != "" {
		f := p.Fields[0]
		if d.controlValue(p.Service, p.Instance, f.Path) != f.After {
			return nil, conflict(target, f.Path+" 已被后续修改")
		}
		c := Change{Service: p.Service, InstanceID: p.Instance}
		switch f.Path {
		case "paused":
			c.Operation = "service_resume"
			if f.Before == "true" {
				c.Operation = "service_pause"
			}
		case "offline":
			c.Operation = "instance_online"
			if f.Before == "true" {
				c.Operation = "instance_offline"
			}
		case "weight":
			c.Operation = "instance_weight"
			if f.Before != "" {
				v, e := strconv.Atoi(f.Before)
				if e != nil {
					return nil, invalid("历史权重无效")
				}
				c.Weight = &v
			}
		default:
			return nil, invalid("历史控制字段无效")
		}
		_, data, _, err := d.prepare(c, nil)
		return data, err
	}
	index := -1
	for i, r := range d.Routes {
		if r.Name == p.RouteAfter && p.RouteAfter != "" {
			if index >= 0 {
				return nil, conflict(target, "当前路由名称重复")
			}
			index = i
		}
		if r.Name == p.RouteBefore && p.RouteBefore != p.RouteAfter {
			return nil, conflict(target, "要恢复的名称已被占用")
		}
	}
	if p.RouteAfter != "" && index < 0 {
		return nil, conflict(target, "路由已删除或改名")
	}
	data, err := d.renderSection("routes", d.hasRemoteRoutes, d.rawRoutes, func(root, seq *yaml.Node) error {
		e := yamlEdit{refs: map[*yaml.Node]bool{}}
		walkYAML(root, func(n *yaml.Node) {
			if n.Kind == yaml.AliasNode {
				e.refs[n.Alias] = true
			}
		})
		if err := e.writable(seq, yaml.SequenceNode); err != nil {
			return err
		}
		var route *yaml.Node
		if index >= 0 {
			route = seq.Content[index]
		}
		for _, f := range p.Fields {
			old, err := parseFragment(f.Before)
			if err != nil {
				return conflict(target, err.Error())
			}
			after, err := parseFragment(f.After)
			if err != nil {
				return conflict(target, err.Error())
			}
			if !sameFragment(lookup(route, f.Path), after) {
				field := f.Path
				if field == "" {
					field = "路由内容"
				}
				return conflict(target, field+" 已被后续修改")
			}
			if f.Path == "" {
				if old == nil && index >= 0 {
					seq.Content = slices.Delete(seq.Content, index, index+1)
				} else if old != nil && index < 0 {
					seq.Content = slices.Insert(seq.Content, min(max(0, p.Index), len(seq.Content)), old)
				} else {
					return invalid("历史路由记录无效")
				}
			} else {
				parent := route
				keys := strings.Split(f.Path, ".")
				for _, key := range keys[:len(keys)-1] {
					parent, err = e.node(parent, key, yaml.MappingNode)
					if err != nil {
						return err
					}
				}
				key := keys[len(keys)-1]
				i, err := e.slot(parent, key)
				if err != nil {
					return err
				}
				if old == nil {
					if i != 0 {
						parent.Content = slices.Delete(parent.Content, i-1, i+1)
					}
				} else if i == 0 {
					parent.Content = append(parent.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, old)
				} else {
					parent.Content[i] = old
				}
			}
		}
		present := map[*yaml.Node]bool{}
		anchors := map[string]bool{}
		duplicate := false
		walkYAML(root, func(n *yaml.Node) {
			present[n] = true
			if n.Anchor != "" {
				if anchors[n.Anchor] {
					duplicate = true
				}
				anchors[n.Anchor] = true
			}
		})
		if duplicate {
			return conflict(target, "YAML 锚点名称冲突")
		}
		for n := range present {
			if n.Kind == yaml.AliasNode && !present[n.Alias] {
				return conflict(target, "其他配置引用了已变更的 YAML 锚点")
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	next, err := loadDocument(d.localYAML, data, d.revision)
	if err != nil {
		return nil, conflict(target, "恢复后的配置无法加载")
	}
	if p.RouteBefore != "" {
		for _, r := range next.Routes {
			if r.Name != p.RouteBefore {
				continue
			}
			if a := r.Middleware.Auth; a != nil && !slices.Contains(next.AuthSchemes, a.Scheme) {
				return nil, conflict(target, "所引用的鉴权方案不可用")
			}
			for _, other := range next.Routes {
				if other.Name != r.Name && other.Prefix == r.Prefix && r.Prefix != "" {
					return nil, conflict(target, "要恢复的路由前缀已被占用")
				}
			}
		}
	}
	return data, nil
}
