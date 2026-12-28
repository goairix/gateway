package admin

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/goairix/gateway/internal/router"
)

type routeTrial struct {
	Path    string      `json:"path"`
	Version string      `json:"version"`
	Draft   *routeDraft `json:"draft"`
}

type routeDraft struct {
	Operation string       `json:"operation"`
	Route     string       `json:"route"`
	Fields    *RouteFields `json:"fields"`
}

type trialResult struct {
	Outcome        string   `json:"outcome"`
	Route          string   `json:"route,omitempty"`
	Prefix         string   `json:"prefix,omitempty"`
	Service        string   `json:"service,omitempty"`
	CanaryServices []string `json:"canary_services,omitempty"`
	Upstream       string   `json:"upstream,omitempty"`
	AuthMode       string   `json:"auth_mode,omitempty"`
	AuthScheme     string   `json:"auth_scheme,omitempty"`
}

// The gateway's outer ServeMux handles health endpoints before business routes.
func healthOutcome(pattern string, req *http.Request) (outcome string) {
	mux := http.NewServeMux()
	marker := http.NewServeMux()
	// An invalid health pattern can exist in the desired configuration before a node accepts it.
	defer func() {
		if recover() != nil {
			outcome = "invalid_health"
		}
	}()
	mux.Handle(pattern, marker)
	handler, matched := mux.Handler(req)
	if handler == marker {
		return "health"
	}
	if matched == pattern {
		return "redirect"
	}
	return ""
}

type trialMatcher struct {
	*document
	routes *router.Router
}

func (m *trialMatcher) matchTrial(u url.URL) trialResult {
	d := m.document
	req := &http.Request{URL: &u, Method: http.MethodGet}
	if outcome := healthOutcome(d.healthPath, req); outcome != "" {
		return trialResult{Outcome: outcome}
	}
	route, ok := m.routes.MatchScoped(req, d.RoutePrefix)
	if !ok {
		return trialResult{Outcome: "unmatched"}
	}
	router.StripPathPrefix(&u, d.RoutePrefix)
	result := trialResult{Outcome: "matched", Route: route.Name, Prefix: route.Prefix, Service: route.Service, AuthMode: "none"}
	if a := route.Middleware.Auth; a != nil {
		result.AuthScheme = a.Scheme
		if !a.RequiresScheme() || slices.Contains(d.AuthSchemes, a.Scheme) {
			result.AuthMode = a.ResolveMode(u.Path, route.Prefix)
		} else {
			result.AuthMode = "unavailable"
		}
	}
	for _, rule := range route.Canary {
		if !slices.Contains(result.CanaryServices, rule.Service) {
			result.CanaryServices = append(result.CanaryServices, rule.Service)
		}
	}
	if route.StripPrefix {
		router.StripPathPrefix(&u, route.Prefix)
	}
	result.Upstream = u.RequestURI()
	return result
}

func trialURL(path string) (*url.URL, error) {
	u, err := url.ParseRequestURI(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "# \t\r\n") {
		return nil, errors.New("请输入以 / 开头的请求路径，可包含查询参数")
	}
	escaped := u.EscapedPath()
	if strings.Contains(escaped, "//") || slices.Contains(strings.Split(escaped, "/"), ".") || slices.Contains(strings.Split(escaped, "/"), "..") {
		return nil, errors.New("该路径会先被 HTTP 服务器重定向，请输入规范路径")
	}
	return u, nil
}

func (c Console) trialMatchers(ctx context.Context, w http.ResponseWriter, version string, draft *routeDraft) (*trialMatcher, *trialMatcher) {
	d, err := c.Store.read(ctx, false)
	if err != nil {
		fail(w, 503, "读取配置源失败")
		return nil, nil
	}
	if version == "" || version != d.Version {
		fail(w, 409, "配置已变化，请刷新后重新试算")
		return nil, nil
	}
	current := &trialMatcher{&d, router.New(d.Routes)}
	if draft == nil {
		return current, nil
	}
	if !slices.Contains([]string{"create", "update", "delete"}, draft.Operation) {
		fail(w, 400, "不支持的草稿操作")
		return nil, nil
	}
	next, _, err := d.evaluateEdit(Change{Operation: draft.Operation, Route: draft.Route, Fields: draft.Fields})
	if errors.Is(err, ErrInvalid) {
		fail(w, 400, err.Error())
		return nil, nil
	}
	if err != nil {
		fail(w, 400, "无法解析路由草稿")
		return nil, nil
	}
	return current, &trialMatcher{next, router.New(next.Routes)}
}

func (c Console) simulate(w http.ResponseWriter, r *http.Request) {
	var trial routeTrial
	if !readJSON(w, r, &trial) {
		return
	}
	u, err := trialURL(trial.Path)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	current, draft := c.trialMatchers(ctx, w, trial.Version, trial.Draft)
	if current == nil {
		return
	}
	response := map[string]trialResult{"current": current.matchTrial(*u)}
	if draft != nil {
		response["draft"] = draft.matchTrial(*u)
	}
	respond(w, 200, response)
}
