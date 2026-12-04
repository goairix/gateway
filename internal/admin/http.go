// Package admin serves the route management console.
package admin

import (
	"context"
	"crypto/subtle"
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
	Store                                  *Store
	Environment, Operator, Password, Token string
	Viewer, ViewerPassword                 string
	Nodes                                  []Node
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
	mux.HandleFunc("GET /api/state", c.state)
	for _, action := range []string{"preview", "publish", "rollback"} {
		mux.HandleFunc("POST /api/"+action, func(w http.ResponseWriter, r *http.Request) { c.change(w, r, action) })
	}
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		user, pass, ok := r.BasicAuth()
		operator := user == c.Operator && matchesPassword(pass, c.Password)
		viewer := user == c.Viewer && matchesPassword(pass, c.ViewerPassword)
		if !ok || (!operator && !viewer) {
			w.Header().Set("WWW-Authenticate", `Basic realm="gateway-admin", charset="UTF-8"`)
			fail(w, 401, "需要运维账号登录")
			return
		}
		if r.Method == http.MethodPost && !operator {
			fail(w, 403, "当前账号只读")
			return
		}
		protected.ServeHTTP(w, r)
	})
}

func matchesPassword(given, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(given), []byte(want)) == 1
}

func (c Console) state(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	snap, err := c.Store.Read(ctx)
	if err != nil {
		slog.Error("读取路由状态失败", "error", err)
		fail(w, 503, "读取配置源失败，请检查连接和配置")
		return
	}
	user, _, _ := r.BasicAuth()
	respond(w, 200, map[string]any{
		"writable":    c.Store.Mode() == "etcd" && user == c.Operator,
		"environment": c.Environment, "mode": c.Store.Mode(), "version": snap.Version, "digest": snap.Digest,
		"routes": config.SummarizeRoutes(snap.Routes), "nodes": c.pollNodes(ctx, snap.Digest), "history": snap.History,
	})
}

func (c Console) change(w http.ResponseWriter, r *http.Request, action string) {
	if c.Store.Mode() == "static" {
		fail(w, 403, "静态配置只读")
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		fail(w, 415, "请求需要使用 JSON")
		return
	}
	var change Change
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&change); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		fail(w, 400, "无效的变更请求")
		return
	}
	if (action == "rollback" && change.RollbackID == "") || (action == "publish" && change.RollbackID != "") {
		fail(w, 400, "操作与变更类型不符")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	changes, err := c.Store.Change(ctx, change, c.Operator, action != "preview")
	switch {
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
