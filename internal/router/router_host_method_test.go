package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goairix/gateway/internal/config"
)

func TestRouterHostAndMethodMatching(t *testing.T) {
	r := New([]config.RouteConfig{
		{Name: "fallback-api", Prefix: "/api", Service: "default-svc"},
		{Name: "wildcard-host", Prefix: "/api", Hosts: []string{"*.tenant.example.com"}, Service: "tenant-svc"},
		{Name: "exact-host-post", Prefix: "/api", Hosts: []string{"admin.tenant.example.com"}, Methods: []string{"POST", "PUT"}, Service: "admin-write-svc"},
		{Name: "exact-host-any", Prefix: "/api", Hosts: []string{"admin.tenant.example.com"}, Service: "admin-read-svc"},
	})

	cases := []struct {
		name   string
		host   string
		method string
		path   string
		want   string
	}{
		{"exact host + POST", "admin.tenant.example.com:8443", http.MethodPost, "/api/users", "exact-host-post"},
		{"exact host + GET", "ADMIN.TENANT.EXAMPLE.COM", http.MethodGet, "/api/users", "exact-host-any"},
		{"wildcard tenant host", "acme.tenant.example.com", http.MethodGet, "/api/users", "wildcard-host"},
		{"wildcard does not match apex", "tenant.example.com", http.MethodGet, "/api/users", "fallback-api"},
		{"other host falls back", "public.other.io", http.MethodGet, "/api/users", "fallback-api"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Host = tc.host
			got, ok := r.Match(req)
			if !ok {
				t.Fatalf("expected match %q, got no match", tc.want)
			}
			if got.Name != tc.want {
				t.Fatalf("matched %q, want %q", got.Name, tc.want)
			}
		})
	}
}
