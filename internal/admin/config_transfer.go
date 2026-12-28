package admin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"

	"github.com/goairix/gateway/internal/config"
	"go.yaml.in/yaml/v3"
)

const (
	maxImportYAMLDepth = 16
	maxImportYAMLNodes = 8192
)

type exportedConfig struct {
	Routes          []config.RouteConfig    `yaml:"routes"`
	ServiceControls []config.ServiceControl `yaml:"service_controls,omitempty"`
}

// ImportPreview 返回导入 YAML 校验与相对当前生效配置的差异预览。
type ImportPreview struct {
	Valid          bool     `json:"valid"`
	Error          string   `json:"error,omitempty"`
	RouteCount     int      `json:"route_count"`
	ControlCount   int      `json:"control_count"`
	AddedRoutes    []string `json:"added_routes"`
	RemovedRoutes  []string `json:"removed_routes"`
	ModifiedRoutes []string `json:"modified_routes"`
	ControlChanges []string `json:"control_changes"`
}

// ExportYAML 导出当前生效的路由与服务控制配置。
// 严格脱敏：不包含全局密钥，同时剔除路由内可能含凭据或内网路径的私密子配置（rewrite 头值、auth 子路径豁免、upstream_tls 路径、ip_filter、canary 头匹配）。
func (s *Store) ExportYAML(ctx context.Context) ([]byte, error) {
	snap, err := s.Read(ctx)
	if err != nil {
		return nil, err
	}
	sanitized := make([]config.RouteConfig, len(snap.Routes))
	for i, r := range snap.Routes {
		sanitized[i] = sanitizeRouteForExport(r)
	}
	payload := exportedConfig{
		Routes:          sanitized,
		ServiceControls: snap.ServiceControls,
	}
	var buf bytes.Buffer
	buf.WriteString("# GoAirix Gateway 路由与服务控制导出文件（已脱敏：不含全局凭据、rewrite 头、auth 子路径豁免、TLS 密钥路径及 IP 名单）\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

func sanitizeRouteForExport(r config.RouteConfig) config.RouteConfig {
	r.UpstreamTLS = nil
	if r.Middleware.Auth != nil {
		authCopy := *r.Middleware.Auth
		authCopy.Rules = nil
		r.Middleware.Auth = &authCopy
	}
	if r.Middleware.Rewrite != nil {
		rwCopy := *r.Middleware.Rewrite
		rwCopy.AddHeaders = nil
		rwCopy.AddResponseHeaders = nil
		if rwCopy.PathRegex == "" && rwCopy.PathReplacement == "" && len(rwCopy.RemoveHeaders) == 0 && len(rwCopy.RemoveResponseHeaders) == 0 {
			r.Middleware.Rewrite = nil
		} else {
			r.Middleware.Rewrite = &rwCopy
		}
	}
	r.Middleware.IPFilter = nil
	if len(r.Canary) > 0 {
		canaries := make([]config.CanaryRuleConfig, len(r.Canary))
		for i, c := range r.Canary {
			c.Match = nil
			canaries[i] = c
		}
		r.Canary = canaries
	}
	return r
}

// PreviewImportYAML 严格校验待导入的 YAML 文档并计算与当前生效配置（含 etcd 远端覆盖）的路由/服务控制差异。
func (s *Store) PreviewImportYAML(ctx context.Context, rawYAML []byte) (ImportPreview, error) {
	preview := ImportPreview{
		AddedRoutes:    []string{},
		RemovedRoutes:  []string{},
		ModifiedRoutes: []string{},
		ControlChanges: []string{},
	}
	if len(bytes.TrimSpace(rawYAML)) == 0 {
		preview.Error = "YAML 内容不能为空"
		return preview, nil
	}

	rootNode, err := parseSafeImportAST(rawYAML)
	if err != nil {
		preview.Error = err.Error()
		return preview, nil
	}

	// 读取当前完整文档（包含本地引导配置 + etcd 远端覆盖）。
	doc, err := s.read(ctx, false)
	if err != nil {
		return preview, err
	}

	// 仅允许将白名单段（routes / service_controls）叠加到当前远端覆盖层上，防止伪造全局 auth_schemes 绕过校验或丢弃已有远端配置。
	mergedOverride, err := mergeAllowedImportSections(doc.remoteYAML, rootNode)
	if err != nil {
		preview.Error = err.Error()
		return preview, nil
	}

	candidate, err := loadDocument(doc.localYAML, mergedOverride, doc.revision)
	if err != nil {
		preview.Error = err.Error()
		return preview, nil
	}

	if err := validateImportedRoutes(candidate.Routes); err != nil {
		preview.Error = err.Error()
		return preview, nil
	}

	currentSummaries := config.SummarizeRoutes(doc.Routes)
	nextSummaries := config.SummarizeRoutes(candidate.Routes)

	currByName := make(map[string]config.RouteSummary, len(currentSummaries))
	currRawByName := make(map[string]config.RouteConfig, len(doc.Routes))
	for i, r := range currentSummaries {
		currByName[r.Name] = r
		currRawByName[r.Name] = doc.Routes[i]
	}
	nextByName := make(map[string]config.RouteSummary, len(nextSummaries))
	for i, r := range nextSummaries {
		nextByName[r.Name] = r
		prev, existed := currByName[r.Name]
		if !existed {
			preview.AddedRoutes = append(preview.AddedRoutes, fmt.Sprintf("%s (%s → %s)", r.Name, r.Prefix, r.Service))
			continue
		}
		diff := summarizeRouteDiff(prev, r)
		if len(diff) == 0 && !reflect.DeepEqual(currRawByName[r.Name], candidate.Routes[i]) {
			diff = append(diff, "其他高级路由配置有变化")
		}
		if len(diff) > 0 {
			preview.ModifiedRoutes = append(preview.ModifiedRoutes, fmt.Sprintf("%s: %s", r.Name, strings.Join(diff, "；")))
		}
	}
	for _, r := range currentSummaries {
		if _, exists := nextByName[r.Name]; !exists {
			preview.RemovedRoutes = append(preview.RemovedRoutes, fmt.Sprintf("%s (%s)", r.Name, r.Prefix))
		}
	}

	preview.ControlChanges = controlDiff(doc.ServiceControls, candidate.ServiceControls)
	if preview.ControlChanges == nil {
		preview.ControlChanges = []string{}
	}
	preview.Valid = true
	preview.RouteCount = len(candidate.Routes)
	preview.ControlCount = len(candidate.ServiceControls)
	return preview, nil
}

// parseSafeImportAST 将输入解析为单文档 YAML 映射节点，拒绝所有 Alias/Anchor 炸弹、重复键、超深嵌套与非白名单顶层字段。
func parseSafeImportAST(rawYAML []byte) (*yaml.Node, error) {
	dec := yaml.NewDecoder(bytes.NewReader(rawYAML))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, errors.New("YAML 格式无效")
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("不支持导入多文档 YAML")
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("YAML 顶层必须为映射对象（仅支持 routes 与 service_controls）")
	}

	root := doc.Content[0]
	nodeCount := 0
	if err := inspectYAMLNode(root, 0, &nodeCount); err != nil {
		return nil, err
	}

	hasKnownSection := false
	for i := 0; i < len(root.Content); i += 2 {
		k := strings.ToLower(strings.TrimSpace(root.Content[i].Value))
		switch k {
		case "routes", "service_controls":
			hasKnownSection = true
		default:
			return nil, fmt.Errorf("导入文件包含不支持的顶层字段 %q（仅允许 routes 和 service_controls）", root.Content[i].Value)
		}
	}
	if !hasKnownSection {
		return nil, errors.New("导入文件至少需要包含 routes 或 service_controls")
	}
	return root, nil
}

func inspectYAMLNode(n *yaml.Node, depth int, count *int) error {
	if depth > maxImportYAMLDepth {
		return errors.New("YAML 嵌套深度超出限制")
	}
	*count++
	if *count > maxImportYAMLNodes {
		return errors.New("YAML 节点数超出限制")
	}
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return errors.New("安全策略禁止在导入 YAML 中使用 Anchor / Alias")
	}
	if n.Kind == yaml.MappingNode {
		seen := make(map[string]struct{}, len(n.Content)/2)
		for i := 0; i < len(n.Content); i += 2 {
			kNode := n.Content[i]
			if kNode.Kind != yaml.ScalarNode {
				return errors.New("YAML 映射键必须为标量")
			}
			lower := strings.ToLower(kNode.Value)
			if _, dup := seen[lower]; dup {
				return fmt.Errorf("YAML 包含重复键 %q", kNode.Value)
			}
			seen[lower] = struct{}{}
			if err := inspectYAMLNode(n.Content[i+1], depth+1, count); err != nil {
				return err
			}
		}
		return nil
	}
	for _, child := range n.Content {
		if err := inspectYAMLNode(child, depth+1, count); err != nil {
			return err
		}
	}
	return nil
}

func mergeAllowedImportSections(currentRemote []byte, importRoot *yaml.Node) ([]byte, error) {
	base := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if len(bytes.TrimSpace(currentRemote)) > 0 {
		var doc yaml.Node
		if err := yaml.Unmarshal(currentRemote, &doc); err == nil && len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
			base = doc.Content[0]
		}
	}
	for i := 0; i < len(importRoot.Content); i += 2 {
		keyNode := importRoot.Content[i]
		valNode := importRoot.Content[i+1]
		replaced := false
		for j := 0; j < len(base.Content); j += 2 {
			if strings.EqualFold(base.Content[j].Value, keyNode.Value) {
				base.Content[j+1] = valNode
				replaced = true
				break
			}
		}
		if !replaced {
			base.Content = append(base.Content, keyNode, valNode)
		}
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{base}}); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return out.Bytes(), nil
}

func validateImportedRoutes(routes []config.RouteConfig) error {
	seenNames := make(map[string]struct{}, len(routes))
	for i, r := range routes {
		name := r.Name
		prefix := r.Prefix
		service := r.Service
		typ := r.Type
		if typ == "" {
			typ = "http"
		}
		lb := r.LoadBalancer
		if lb == "" {
			lb = "round_robin"
		}
		timeout := r.Timeout.String()
		fields := RouteFields{
			Name:         &name,
			Prefix:       &prefix,
			Service:      &service,
			Type:         &typ,
			LoadBalancer: &lb,
			Timeout:      &timeout,
		}
		if r.Retry.Count != 0 {
			cnt := r.Retry.Count
			conds := r.Retry.Conditions
			fields.RetryCount = &cnt
			fields.RetryConditions = &conds
		}
		if r.CircuitBreaker != nil && r.CircuitBreaker.Enabled {
			if r.CircuitBreaker.Threshold > 0 {
				th := r.CircuitBreaker.Threshold
				fields.CircuitBreakerThreshold = &th
			}
			if r.CircuitBreaker.Timeout > 0 {
				to := r.CircuitBreaker.Timeout.String()
				fields.CircuitBreakerTimeout = &to
			}
		}
		if err := fields.validate(); err != nil {
			return fmt.Errorf("routes[%d] (%s): %w", i, r.Name, err)
		}
		if _, dup := seenNames[r.Name]; dup {
			return fmt.Errorf("routes[%d]: 存在重复路由名称 %q", i, r.Name)
		}
		seenNames[r.Name] = struct{}{}
	}
	return nil
}

func summarizeRouteDiff(a, b config.RouteSummary) []string {
	var diffs []string
	if a.Prefix != b.Prefix {
		diffs = append(diffs, fmt.Sprintf("前缀 %s → %s", a.Prefix, b.Prefix))
	}
	if a.Service != b.Service {
		diffs = append(diffs, fmt.Sprintf("目标服务 %s → %s", a.Service, b.Service))
	}
	if a.Type != b.Type {
		diffs = append(diffs, fmt.Sprintf("协议 %s → %s", a.Type, b.Type))
	}
	if a.StripPrefix != b.StripPrefix {
		diffs = append(diffs, fmt.Sprintf("移除前缀 %v → %v", a.StripPrefix, b.StripPrefix))
	}
	if a.Timeout != b.Timeout {
		diffs = append(diffs, fmt.Sprintf("超时 %s → %s", a.Timeout, b.Timeout))
	}
	if a.LoadBalancer != b.LoadBalancer {
		diffs = append(diffs, fmt.Sprintf("负载均衡 %s → %s", a.LoadBalancer, b.LoadBalancer))
	}
	if a.Auth != b.Auth {
		diffs = append(diffs, fmt.Sprintf("认证 %s → %s", a.Auth, b.Auth))
	}
	if !slices.Equal(a.CanaryServices, b.CanaryServices) {
		diffs = append(diffs, fmt.Sprintf("灰度候选 %v → %v", a.CanaryServices, b.CanaryServices))
	}
	if a.RateLimitQPS != b.RateLimitQPS || a.RateLimitKeyBy != b.RateLimitKeyBy {
		diffs = append(diffs, fmt.Sprintf("限流 QPS %d(%s) → %d(%s)", a.RateLimitQPS, a.RateLimitKeyBy, b.RateLimitQPS, b.RateLimitKeyBy))
	}
	if a.MaxConcurrent != b.MaxConcurrent {
		diffs = append(diffs, fmt.Sprintf("并发上限 %d → %d", a.MaxConcurrent, b.MaxConcurrent))
	}
	if a.RetryCount != b.RetryCount || !slices.Equal(a.RetryConditions, b.RetryConditions) {
		diffs = append(diffs, fmt.Sprintf("重试 %d(%v) → %d(%v)", a.RetryCount, a.RetryConditions, b.RetryCount, b.RetryConditions))
	}
	if a.CircuitBreakerEnabled != b.CircuitBreakerEnabled || a.CircuitBreakerThreshold != b.CircuitBreakerThreshold || a.CircuitBreakerTimeout != b.CircuitBreakerTimeout {
		diffs = append(diffs, fmt.Sprintf("熔断 %v(%d/%s) → %v(%d/%s)", a.CircuitBreakerEnabled, a.CircuitBreakerThreshold, a.CircuitBreakerTimeout, b.CircuitBreakerEnabled, b.CircuitBreakerThreshold, b.CircuitBreakerTimeout))
	}
	if !slices.Equal(a.Hosts, b.Hosts) {
		diffs = append(diffs, fmt.Sprintf("Hosts %v → %v", a.Hosts, b.Hosts))
	}
	if !slices.Equal(a.Methods, b.Methods) {
		diffs = append(diffs, fmt.Sprintf("Methods %v → %v", a.Methods, b.Methods))
	}
	if a.MirrorService != b.MirrorService || a.MirrorRatio != b.MirrorRatio {
		diffs = append(diffs, fmt.Sprintf("镜像 %s(%.0f%%) → %s(%.0f%%)", a.MirrorService, a.MirrorRatio*100, b.MirrorService, b.MirrorRatio*100))
	}
	if a.SlowStart != b.SlowStart {
		diffs = append(diffs, fmt.Sprintf("慢启动 %s → %s", a.SlowStart, b.SlowStart))
	}
	if a.CompressionEnabled != b.CompressionEnabled {
		diffs = append(diffs, fmt.Sprintf("Gzip压缩 %v → %v", a.CompressionEnabled, b.CompressionEnabled))
	}
	if a.CacheTTL != b.CacheTTL {
		diffs = append(diffs, fmt.Sprintf("缓存 %s → %s", a.CacheTTL, b.CacheTTL))
	}
	return diffs
}
