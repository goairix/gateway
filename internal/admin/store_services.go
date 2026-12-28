package admin

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/goairix/gateway/internal/config"
	"go.yaml.in/yaml/v3"
)

func serviceAction(op string) bool {
	switch op {
	case "service_pause", "service_resume", "instance_offline", "instance_online", "instance_weight":
		return true
	}
	return false
}

// Historical route snapshots are bare sequences. Service snapshots are explicitly scoped mappings.
func (d *document) prepare(c Change, historical []byte) (changes []string, data, before []byte, err error) {
	controls := serviceAction(c.Operation)
	var target []any
	if c.RollbackID != "" {
		var n yaml.Node
		if err = yaml.Unmarshal(historical, &n); err != nil || len(n.Content) != 1 {
			return nil, nil, nil, errors.New("历史快照损坏")
		}
		root := n.Content[0]
		controls = root.Kind == yaml.MappingNode
		if controls {
			if len(root.Content) != 2 || root.Content[0].Value != "service_controls" || root.Content[1].Kind != yaml.SequenceNode || root.Content[1].Decode(&target) != nil {
				return nil, nil, nil, errors.New("历史服务控制快照损坏")
			}
		}
	}
	if controls {
		before, err = yaml.Marshal(map[string]any{"service_controls": d.rawControls})
		if err != nil {
			return nil, nil, nil, err
		}
		if c.RollbackID != "" {
			if reflect.DeepEqual(target, d.rawControls) {
				return nil, nil, nil, invalid("服务控制没有变化")
			}
			data, err = d.renderSection("service_controls", d.hasRemoteControls, target, nil)
		} else {
			if err = c.validateServiceChange(); err != nil {
				return nil, nil, nil, err
			}
			data, err = d.renderSection("service_controls", d.hasRemoteControls, d.rawControls, func(root, items *yaml.Node) error { return d.patchControl(root, items, c) })
		}
		if err != nil {
			return nil, nil, nil, err
		}
		next, err := loadDocument(d.localYAML, data, d.revision)
		if err != nil {
			return nil, nil, nil, invalid("变更后的服务控制配置无效")
		}
		changes = controlDiff(d.ServiceControls, next.ServiceControls)
		if c.RollbackID != "" {
			changes = append(changes, "恢复历史 service_controls 段的全部字段")
		} else if len(changes) == 0 {
			return nil, nil, nil, invalid("服务控制没有变化")
		}
		return changes, data, before, nil
	}
	if c.Service != "" || c.InstanceID != "" || c.Weight != nil {
		return nil, nil, nil, invalid("路由操作不能包含服务控制参数")
	}
	before, err = yaml.Marshal(d.rawRoutes)
	if err != nil {
		return nil, nil, nil, err
	}
	if c.RollbackID != "" {
		changes, err = d.restore(historical)
	} else {
		changes, err = d.edit(c)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	data, err = d.renderRemote()
	return changes, data, before, err
}

func (c Change) validateServiceChange() error {
	if !validText(c.Service) || c.Route != "" || c.Fields != nil || c.Timeout != "" {
		return invalid("服务控制参数无效")
	}
	if c.Operation == "service_pause" || c.Operation == "service_resume" {
		if c.InstanceID != "" {
			return invalid("服务操作不能指定实例")
		}
	} else if !validText(c.InstanceID) {
		return invalid("实例操作需要实例 ID")
	}
	if c.Weight != nil && (c.Operation != "instance_weight" || *c.Weight < 0) {
		return invalid("权重控制需要非负整数或 null")
	}
	return nil
}

func serviceItem(e yamlEdit, seq *yaml.Node, index int, key, id string) (*yaml.Node, error) {
	if err := e.writable(seq, yaml.SequenceNode); err != nil {
		return nil, err
	}
	if index >= 0 {
		if index >= len(seq.Content) {
			return nil, invalid("控制列表与生效配置不一致")
		}
		n := seq.Content[index]
		return n, e.writable(n, yaml.MappingNode)
	}
	n := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if err := e.scalar(n, key, "!!str", id); err != nil {
		return nil, err
	}
	seq.Content = append(seq.Content, n)
	return n, nil
}

func removeField(e yamlEdit, n *yaml.Node, key string) error {
	i, err := e.slot(n, key)
	if err == nil && i != 0 {
		n.Content = slices.Delete(n.Content, i-1, i+1)
	}
	return err
}

// Remove just the identity-only record. A future field must survive clearing the known overrides.
func pruneEmptyItem(seq, item *yaml.Node, identity string) {
	if len(item.Content) == 2 && strings.EqualFold(item.Content[0].Value, identity) {
		i := slices.Index(seq.Content, item)
		seq.Content = slices.Delete(seq.Content, i, i+1)
	}
}

func (d *document) patchControl(root, items *yaml.Node, c Change) error {
	e := yamlEdit{refs: map[*yaml.Node]bool{}}
	walkYAML(root, func(n *yaml.Node) {
		if n.Kind == yaml.AliasNode {
			e.refs[n.Alias] = true
		}
	})
	i := slices.IndexFunc(d.ServiceControls, func(v config.ServiceControl) bool { return v.Service == c.Service })
	svc, err := serviceItem(e, items, i, "service", c.Service)
	if err != nil {
		return err
	}
	switch c.Operation {
	case "service_pause":
		err = e.scalar(svc, "paused", "!!bool", "true")
	case "service_resume":
		err = removeField(e, svc, "paused")
	default:
		var instances *yaml.Node
		instances, err = e.node(svc, "instances", yaml.SequenceNode)
		if err != nil {
			return err
		}
		j := -1
		if i >= 0 {
			j = slices.IndexFunc(d.ServiceControls[i].Instances, func(v config.InstanceControl) bool { return v.ID == c.InstanceID })
		}
		inst, err := serviceItem(e, instances, j, "id", c.InstanceID)
		if err != nil {
			return err
		}
		switch c.Operation {
		case "instance_offline":
			err = e.scalar(inst, "offline", "!!bool", "true")
		case "instance_online":
			err = removeField(e, inst, "offline")
		case "instance_weight":
			if c.Weight == nil {
				err = removeField(e, inst, "weight")
			} else {
				err = e.scalar(inst, "weight", "!!int", strconv.Itoa(*c.Weight))
			}
		}
		if err != nil {
			return err
		}
		pruneEmptyItem(instances, inst, "id")
		if len(instances.Content) == 0 {
			if err = removeField(e, svc, "instances"); err != nil {
				return err
			}
		}
	}
	if err != nil {
		return err
	}
	pruneEmptyItem(items, svc, "service")
	present := map[*yaml.Node]bool{}
	walkYAML(root, func(n *yaml.Node) { present[n] = true })
	for n := range present {
		if n.Kind == yaml.AliasNode && !present[n.Alias] {
			return invalid("其他配置引用了服务控制中的 YAML 锚点")
		}
	}
	return nil
}

func weightLabel(w *int) string {
	switch {
	case w == nil:
		return "跟随服务发现"
	case *w == 0:
		return "0（摘流）"
	default:
		return strconv.Itoa(*w)
	}
}

func controlDiff(before, after []config.ServiceControl) []string {
	type policy struct{ old, new config.ServiceControl }
	services := map[string]policy{}
	for _, v := range before {
		services[v.Service] = policy{old: v}
	}
	for _, v := range after {
		p := services[v.Service]
		p.new = v
		services[v.Service] = p
	}
	var diff []string
	for _, name := range slices.Sorted(maps.Keys(services)) {
		p := services[name]
		if p.old.Paused != p.new.Paused {
			state := "恢复服务流量"
			if p.new.Paused {
				state = "暂停服务流量"
			}
			diff = append(diff, name+" · "+state)
		}
		type pair struct{ old, new config.InstanceControl }
		instances := map[string]pair{}
		for _, v := range p.old.Instances {
			instances[v.ID] = pair{old: v}
		}
		for _, v := range p.new.Instances {
			v1 := instances[v.ID]
			v1.new = v
			instances[v.ID] = v1
		}
		for _, id := range slices.Sorted(maps.Keys(instances)) {
			v := instances[id]
			label := name + " / " + id + " · "
			if v.old.Offline != v.new.Offline {
				state := "取消实例摘流"
				if v.new.Offline {
					state = "摘流实例"
				}
				diff = append(diff, label+state)
			}
			if !reflect.DeepEqual(v.old.Weight, v.new.Weight) {
				diff = append(diff, fmt.Sprintf("%s覆盖权重 %s → %s", label, weightLabel(v.old.Weight), weightLabel(v.new.Weight)))
			}
		}
	}
	return diff
}
