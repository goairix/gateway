// Package admin serves the route management console.
package admin

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"time"

	"github.com/goairix/gateway/internal/config"
)

//go:embed web/dist
var frontend embed.FS

type Console struct {
	cache              *stateCache
	webhook            *webhookNotifier
	Store              *Store
	Environment, Token string
	Identity           *Identity
	SecureCookie       bool
	WebhookURL         string
	Nodes              func(context.Context) ([]Node, error)
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"error": message})
}

func (c Console) Handler() http.Handler {
	h, _ := c.HandlerWithClose()
	return h
}

// HandlerWithClose 构建管理端 HTTP Handler 并返回优雅停机清理函数（用于取消状态刷新与排空在途 Webhook）。
func (c Console) HandlerWithClose() (http.Handler, func(context.Context)) {
	c.cache = newStateCache()
	c.webhook = newWebhookNotifier(c.WebhookURL)
	mux := http.NewServeMux()
	dist, err := fs.Sub(frontend, "web/dist")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /", http.FileServerFS(dist))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /api/login", c.login)
	mux.HandleFunc("POST /api/logout", c.logout)
	mux.HandleFunc("GET /api/session", c.require(c.session))
	mux.HandleFunc("GET /api/state", c.require(c.state))
	// 使用 POST 导出以纳入 http.NewCrossOriginProtection 跨站防护。
	mux.HandleFunc("POST /api/config/export", c.require(c.exportConfig))
	mux.HandleFunc("POST /api/config/import/preview", c.require(c.previewImport))
	mux.HandleFunc("GET /api/cases", c.require(c.listCases))
	mux.HandleFunc("POST /api/cases/run", c.require(c.runCases))
	mux.HandleFunc("POST /api/cases/save", c.require(c.saveCase))
	mux.HandleFunc("POST /api/cases/delete", c.require(c.deleteCase))
	mux.HandleFunc("POST /api/routes/simulate", c.require(c.simulate))
	for _, action := range []string{"preview", "publish", "rollback"} {
		mux.HandleFunc("POST /api/"+action, c.require(func(w http.ResponseWriter, r *http.Request) { c.change(w, r, action) }))
	}
	protected := http.NewCrossOriginProtection().Handler(mux)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; object-src 'none'; frame-ancestors 'none'")
		protected.ServeHTTP(w, r)
	})
	closeFn := func(ctx context.Context) {
		c.cache.close(ctx)
		c.webhook.Close(ctx)
	}
	return handler, closeFn
}

func (c Console) state(w http.ResponseWriter, r *http.Request) {
	data, err := c.cache.read(r.Context(), c.loadState)
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, 503, "读取网关状态失败")
		}
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(data)
}

func (c Console) loadState(ctx context.Context) ([]byte, error) {
	observations := make(chan nodeObservation, 1)
	go func() { observations <- c.pollNodes(ctx) }()
	snap, err := c.Store.Read(ctx)
	var configError string
	if err != nil {
		slog.Error("读取配置状态失败", "error", err)
		snap = Snapshot{}
		configError = "读取配置源失败，请检查连接和配置"
	}
	routes := config.SummarizeRoutes(snap.Routes)
	observation := <-observations
	nodes := observation.nodes
	for i := range nodes {
		nodes[i].confirm(snap, routes)
	}
	return json.Marshal(map[string]any{
		"user":        map[string]string{"name": c.Identity.name},
		"writable":    err == nil && c.Store.Mode() == "etcd",
		"environment": c.Environment, "mode": c.Store.Mode(), "version": snap.Version, "digest": snap.Digest,
		"configuration_error": configError, "service_controls": snap.ServiceControls,
		"auth_schemes": snap.AuthSchemes, "route_prefix": snap.RoutePrefix,
		"routes": routes, "nodes": nodes, "history": snap.History,
		"policies":             snap.Policies,
		"node_discovery_error": observation.discoveryError,
	})
}

func (c Console) change(w http.ResponseWriter, r *http.Request, action string) {
	if c.Store.Mode() == "static" {
		fail(w, 403, "静态配置只读")
		return
	}
	var change Change
	if !readJSON(w, r, &change) {
		return
	}
	if (action == "rollback" && change.RollbackID == "") || (action == "publish" && change.RollbackID != "") {
		fail(w, 400, "操作与变更类型不符")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	changes, err := c.Store.Change(ctx, change, c.Identity.name, action != "preview")
	if action != "preview" || errors.Is(err, ErrConflict) {
		c.cache.invalidate()
	}
	switch {
	case errors.Is(err, errUndoConflict):
		fail(w, 409, err.Error())
	case errors.Is(err, ErrConflict):
		fail(w, 409, "配置已变化，请刷新并重新预览")
	case errors.Is(err, ErrReadOnly):
		fail(w, 403, "静态配置只读")
	case errors.Is(err, ErrInvalid):
		fail(w, 400, err.Error())
	case err != nil:
		slog.Error("路由变更失败", "operation", action, "error", err)
		fail(w, 503, "操作结果待确认，请刷新配置和历史记录")
	case action == "preview":
		respond(w, 200, map[string]any{"changes": changes})
	default:
		target := change.Route
		if target == "" {
			target = change.Service
		}
		c.webhook.Notify(WebhookEvent{
			Event:       "gateway.config." + action,
			Environment: c.Environment,
			Actor:       c.Identity.name,
			Operation:   change.Operation,
			Target:      target,
			Reason:      change.Reason,
			RollbackID:  change.RollbackID,
			Changes:     changes,
			Time:        time.Now().UTC(),
		})
		respond(w, 200, map[string]bool{"ok": true})
	}
}

func (c Console) exportConfig(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	data, err := c.Store.ExportYAML(ctx)
	if err != nil {
		fail(w, 503, "导出配置失败")
		return
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="gateway-routes.yaml"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (c Console) previewImport(w http.ResponseWriter, r *http.Request) {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		fail(w, 415, "请求需要使用 JSON")
		return
	}
	var payload struct {
		YAML string `json:"yaml"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		fail(w, 400, "无效的 JSON 请求")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	preview, err := c.Store.PreviewImportYAML(ctx, []byte(payload.YAML))
	if err != nil {
		fail(w, 503, "读取当前配置失败")
		return
	}
	respond(w, http.StatusOK, preview)
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		fail(w, 415, "请求需要使用 JSON")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		fail(w, 400, "无效的 JSON 请求")
		return false
	}
	return true
}
