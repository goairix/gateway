package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWebhookNotifierDeliversAsyncJSON(t *testing.T) {
	received := make(chan WebhookEvent, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev WebhookEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			t.Errorf("decode webhook: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- ev
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	n := newWebhookNotifier(srv.URL)
	if n == nil {
		t.Fatal("expected non-nil webhook notifier")
	}
	n.Notify(WebhookEvent{
		Event:       "gateway.config.publish",
		Environment: "staging",
		Actor:       "admin",
		Target:      "order-api",
		Reason:      "enable rate limit",
		Changes:     []string{"限流 QPS 0 → 200"},
	})

	select {
	case ev := <-received:
		if ev.Event != "gateway.config.publish" || ev.Environment != "staging" || ev.Actor != "admin" || ev.Target != "order-api" {
			t.Fatalf("unexpected webhook event: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for webhook delivery")
	}
}

func TestStoreExportAndPreviewImportYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "gateway.yaml")
	initial := `server:
  listen: ":8080"
auth_schemes:
  jwt_main:
    type: jwt
    jwt:
      header: Authorization
      secret: "top-secret-must-not-be-exported"
      algorithms: ["HS256"]
routes:
  - name: users
    prefix: /api/users
    service: user-service
    timeout: 10s
  - name: orders
    prefix: /api/orders
    service: order-service
    timeout: 15s
`
	if err := os.WriteFile(cfgPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := Open(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 1. Export must include routes and never leak auth secrets
	exported, err := store.ExportYAML(context.Background())
	if err != nil {
		t.Fatalf("ExportYAML failed: %v", err)
	}
	text := string(exported)
	if !strings.Contains(text, "name: users") || !strings.Contains(text, "name: orders") {
		t.Fatalf("exported YAML missing routes:\n%s", text)
	}
	if strings.Contains(text, "top-secret-must-not-be-exported") {
		t.Fatalf("exported YAML leaked auth secret:\n%s", text)
	}
	// Round-trip: exported YAML must re-import cleanly with zero diff
	roundTrip, err := store.PreviewImportYAML(context.Background(), exported)
	if err != nil {
		t.Fatalf("round-trip PreviewImportYAML error: %v", err)
	}
	if !roundTrip.Valid || len(roundTrip.AddedRoutes) != 0 || len(roundTrip.RemovedRoutes) != 0 || len(roundTrip.ModifiedRoutes) != 0 {
		t.Fatalf("exported YAML did not round-trip cleanly: %+v\nYAML:\n%s", roundTrip, text)
	}

	// 2. Preview valid import with 1 added, 1 modified, 1 removed route
	incoming := `routes:
  - name: users
    prefix: /api/users
    service: user-service
    timeout: 20s
    hosts: ["api.example.com"]
    middleware:
      rate_limit:
        enabled: true
        qps: 100
        key_by: header
        key_name: X-Tenant-ID
      concurrency:
        enabled: true
        max_concurrent: 30
  - name: billing
    prefix: /api/billing
    service: billing-service
    timeout: 10s
`
	preview, err := store.PreviewImportYAML(context.Background(), []byte(incoming))
	if err != nil {
		t.Fatalf("PreviewImportYAML error: %v", err)
	}
	if !preview.Valid {
		t.Fatalf("expected valid preview, got error=%q", preview.Error)
	}
	if len(preview.AddedRoutes) != 1 || !strings.Contains(preview.AddedRoutes[0], "billing") {
		t.Fatalf("unexpected added routes: %+v", preview.AddedRoutes)
	}
	if len(preview.RemovedRoutes) != 1 || !strings.Contains(preview.RemovedRoutes[0], "orders") {
		t.Fatalf("unexpected removed routes: %+v", preview.RemovedRoutes)
	}
	if len(preview.ModifiedRoutes) != 1 || !strings.Contains(preview.ModifiedRoutes[0], "users") {
		t.Fatalf("unexpected modified routes: %+v", preview.ModifiedRoutes)
	}

	// 3. Invalid import (missing auth scheme) is reported gracefully as Valid=false
	invalidYAML := `routes:
  - name: broken
    prefix: /api/broken
    service: svc
    middleware:
      auth:
        scheme: nonexistent
        mode: required
`
	badPreview, err := store.PreviewImportYAML(context.Background(), []byte(invalidYAML))
	if err != nil {
		t.Fatalf("PreviewImportYAML unexpected error: %v", err)
	}
	if badPreview.Valid || badPreview.Error == "" {
		t.Fatalf("expected invalid preview with error message, got %+v", badPreview)
	}

	// 4. Security hardening: YAML alias bomb, global auth_schemes injection, and duplicate route names must be rejected
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "YAML alias bomb",
			yaml: "routes:\n  - &a {name: x, prefix: /x, service: s}\n  - *a\n",
		},
		{
			name: "global auth_schemes injection",
			yaml: "auth_schemes:\n  fake: {type: jwt, jwt: {secret: s, algorithms: [HS256]}}\nroutes:\n  - name: u\n    prefix: /u\n    service: s\n",
		},
		{
			name: "duplicate route names",
			yaml: "routes:\n  - name: dup\n    prefix: /a\n    service: s\n  - name: dup\n    prefix: /b\n    service: s\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := store.PreviewImportYAML(context.Background(), []byte(tc.yaml))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Valid || res.Error == "" {
				t.Fatalf("expected %s to be rejected, got %+v", tc.name, res)
			}
		})
	}
}

func TestValidateWebhookURLBlocksMetadataAndCredentials(t *testing.T) {
	for _, bad := range []string{
		"http://169.254.169.254/latest/meta-data",
		"https://user:pass@hooks.example.com/notify",
		"ftp://hooks.example.com/notify",
		"http://0.0.0.0:8080/hook",
	} {
		if err := ValidateWebhookURL(bad); err == nil {
			t.Fatalf("expected ValidateWebhookURL(%q) to fail", bad)
		}
	}
	if err := ValidateWebhookURL("https://hooks.example.com/services/abc"); err != nil {
		t.Fatalf("expected valid webhook URL, got %v", err)
	}
}
