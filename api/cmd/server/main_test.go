package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/handler"
)

func TestRegisterConsoleSeparatePortLeavesPublicMuxBare(t *testing.T) {
	cfg := &config.Config{Port: "8080", AdminPort: "8081"}
	public := http.NewServeMux()
	adminH := handler.NewAdmin(nil, nil, nil, false)
	adminMux := registerConsole(cfg, public, adminH, nil)
	if adminMux == nil {
		t.Fatal("separate admin port must produce an internal console mux")
	}
	req := httptest.NewRequest("GET", "/admin/api/auth/me", nil)
	if _, pattern := public.Handler(req); pattern != "" {
		t.Fatalf("console route mounted on public mux with pattern %q", pattern)
	}
	if _, pattern := adminMux.Handler(req); pattern == "" {
		t.Fatal("console route missing from internal admin mux")
	}
}

func TestRegisterConsoleSharedPortRequiresProxySecret(t *testing.T) {
	cfg := &config.Config{Port: "8080", AdminPort: "8080", AdminProxySecret: "proxy-secret"}
	public := http.NewServeMux()
	adminH := handler.NewAdmin(nil, nil, nil, false)
	if adminMux := registerConsole(cfg, public, adminH, nil); adminMux != nil {
		t.Fatal("shared-port console must not produce a separate mux")
	}
	req := httptest.NewRequest("GET", "/admin/api/auth/me", nil)
	if _, pattern := public.Handler(req); pattern == "" {
		t.Fatal("shared-port console route missing from public mux")
	}

	called := false
	protected := adminProxySecretMiddleware("proxy-secret", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, tc := range []struct {
		name   string
		secret string
		want   int
	}{
		{"missing", "", http.StatusNotFound},
		{"wrong", "wrong", http.StatusNotFound},
		{"right", "proxy-secret", http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("GET", "/admin/api/auth/me", nil)
			if tc.secret != "" {
				req.Header.Set("X-Elyoraa-Admin-Proxy", tc.secret)
			}
			protected.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
	if !called {
		t.Fatal("correct proxy secret did not reach the console handler")
	}

	rec := httptest.NewRecorder()
	adminProxySecretMiddleware("", protected).ServeHTTP(rec, httptest.NewRequest("GET", "/admin/api/auth/me", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatal("empty proxy secret must fail closed")
	}
}
