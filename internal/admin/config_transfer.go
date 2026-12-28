package admin

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/goairix/gateway/internal/config"
	"go.yaml.in/yaml/v3"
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

// ExportYAML 导出当前生效的路由与服务控制配置（脱敏：不包含任何全局密钥或认证凭据）。
func (s *Store) ExportYAML(ctx context.Context) ([]byte, error) {
	snap, err := s.Read(ctx)
	if err != nil {
		return nil, err
	}
	payload := exportedConfig{
		Routes:          snap.Routes,
		ServiceControls: snap.ServiceControls,
	}
	if payload.Routes == nil {
		payload.Routes = []config.RouteConfig{}
	}
	var buf bytes.Buffer
	buf.WriteString("# GoAirix Gateway 路由与服务控制导出文件（仅包含可移植治理配置，不含敏感凭据）\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	_ = enc.Close()
	return buf.Bytes(), nil
}

// PreviewImportYAML 校验待导入的 YAML 文档并计算与当前配置的路由/服务控制差异。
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

	var parsed map[string]any
	if err := yaml.Unmarshal(rawYAML, &parsed); err != nil || parsed == nil {
		preview.Error = "YAML 格式无效"
		return preview, nil
	}

	// 读取当前完整文档以继承全局配置上下文（auth_schemes、rate_limit 等）进行完整策略校验。
	doc, err := s.read(ctx, false)
	if err != nil {
		return preview, err
	}

	candidate, err := loadDocument(doc.localYAML, rawYAML, doc.revision)
	if err != nil {
		preview.Error = err.Error()
		return preview, nil
	}

	currentSummaries := config.SummarizeRoutes(doc.Routes)
	nextSummaries := config.SummarizeRoutes(candidate.Routes)

	currByName := make(map[string]config.RouteSummary, len(currentSummaries))
	for _, r := range currentSummaries {
		currByName[r.Name] = r
	}
	nextByName := make(map[string]config.RouteSummary, len(nextSummaries))
	for _, r := range nextSummaries {
		nextByName[r.Name] = r
	}

	for _, r := range nextSummaries {
		prev, existed := currByName[r.Name]
		if !existed {
			preview.AddedRoutes = append(preview.AddedRoutes, fmt.Sprintf("%s (%s → %s)", r.Name, r.Prefix, r.Service))
			continue
		}
		if diff := summarizeRouteDiff(prev, r); len(diff) > 0 {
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

func summarizeRouteDiff(a, b config.RouteSummary) []string {
	var diffs []string
	if a.Prefix != b.Prefix {
		diffs = append(diffs, fmt.Sprintf("前缀 %s → %s", a.Prefix, b.Prefix))
	}
	if a.Service != b.Service {
		diffs = append(diffs, fmt.Sprintf("目标服务 %s → %s", a.Service, b.Service))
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
	if a.RateLimitQPS != b.RateLimitQPS {
		diffs = append(diffs, fmt.Sprintf("限流 QPS %d → %d", a.RateLimitQPS, b.RateLimitQPS))
	}
	if a.MaxConcurrent != b.MaxConcurrent {
		diffs = append(diffs, fmt.Sprintf("并发上限 %d → %d", a.MaxConcurrent, b.MaxConcurrent))
	}
	if a.RetryCount != b.RetryCount {
		diffs = append(diffs, fmt.Sprintf("重试 %d → %d", a.RetryCount, b.RetryCount))
	}
	if a.CircuitBreakerEnabled != b.CircuitBreakerEnabled || a.CircuitBreakerThreshold != b.CircuitBreakerThreshold {
		diffs = append(diffs, fmt.Sprintf("熔断 %v(%d) → %v(%d)", a.CircuitBreakerEnabled, a.CircuitBreakerThreshold, b.CircuitBreakerEnabled, b.CircuitBreakerThreshold))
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
