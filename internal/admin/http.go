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

	"github.com/goairix/gateway/config"
)

//go:embed web/dist
var frontend embed.FS

type Console struct {
	Store              *Store
	Environment, Token string
	Identity           *Identity
	SecureCookie       bool
	Nodes              []Node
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
	mux := http.NewServeMux()
	dist, err := fs.Sub(frontend, "web/dist")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /", http.FileServerFS(dist))
	mux.HandleFunc("POST /api/login", c.login)
	mux.HandleFunc("POST /api/logout", c.logout)
	mux.HandleFunc("GET /api/session", c.require("", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, current(r)) }))
	mux.HandleFunc("GET /api/access", c.require(accessWrite, c.accessList))
	mux.HandleFunc("POST /api/access", c.require(accessWrite, c.accessUpdate))
	mux.HandleFunc("GET /api/state", c.require("", c.state))
	mux.HandleFunc("GET /api/cases", c.require("", c.listCases))
	mux.HandleFunc("POST /api/cases/run", c.require("", c.runCases))
	mux.HandleFunc("POST /api/cases/save", c.require(casesWrite, c.saveCase))
	mux.HandleFunc("POST /api/cases/delete", c.require(casesWrite, c.deleteCase))
	mux.HandleFunc("POST /api/routes/simulate", c.require("", c.simulate))
	for _, action := range []string{"preview", "publish", "rollback"} {
		mux.HandleFunc("POST /api/"+action, c.require("", func(w http.ResponseWriter, r *http.Request) { c.change(w, r, action) }))
	}
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		protected.ServeHTTP(w, r)
	})
}

func (c Console) state(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	observations := make(chan []nodeState, 1)
	go func() { observations <- c.pollNodes(ctx) }()
	snap, err := c.Store.Read(ctx)
	var configError string
	if err != nil {
		slog.Error("读取配置状态失败", "error", err)
		snap = Snapshot{}
		configError = "读取配置源失败，请检查连接和配置"
	}
	routes := config.SummarizeRoutes(snap.Routes)
	nodes := <-observations
	for i := range nodes {
		nodes[i].confirm(snap, routes)
	}
	user := current(r)
	respond(w, 200, map[string]any{
		"user":        user,
		"writable":    err == nil && c.Store.Mode() == "etcd" && (user.can(routesWrite) || user.can(servicesWrite) || user.can(rollbackWrite) || user.can(casesWrite)),
		"environment": c.Environment, "mode": c.Store.Mode(), "version": snap.Version, "digest": snap.Digest,
		"configuration_error": configError, "service_controls": snap.ServiceControls,
		"auth_schemes": snap.AuthSchemes, "route_prefix": snap.RoutePrefix,
		"routes": routes, "nodes": nodes, "history": snap.History,
	})
}

func (c Console) change(w http.ResponseWriter, r *http.Request, action string) {
	user := current(r)
	if !user.can(routesWrite) && !user.can(servicesWrite) && !user.can(rollbackWrite) {
		fail(w, 403, "当前账号缺少变更权限")
		return
	}
	if c.Store.Mode() == "static" {
		fail(w, 403, "静态配置只读")
		return
	}
	var change Change
	if !readJSON(w, r, &change) {
		return
	}
	permission := routesWrite
	if change.RollbackID != "" || action == "rollback" {
		permission = rollbackWrite
	} else if serviceAction(change.Operation) {
		permission = servicesWrite
	}
	if !user.can(permission) {
		fail(w, 403, "当前账号缺少操作权限")
		return
	}
	if (action == "rollback" && change.RollbackID == "") || (action == "publish" && change.RollbackID != "") {
		fail(w, 400, "操作与变更类型不符")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	changes, err := c.Store.Change(ctx, change, user.Name, action != "preview")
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
		respond(w, 200, map[string]bool{"ok": true})
	}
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
