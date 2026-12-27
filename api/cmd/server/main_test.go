package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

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

func TestListenServersBindsPublicAndAdminSeparately(t *testing.T) {
	publicLn, adminLn, err := listenServers("127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listenServers: %v", err)
	}
	if publicLn == nil || adminLn == nil {
		t.Fatal("separate listeners were not both returned")
	}
	if publicLn.Addr().String() == adminLn.Addr().String() {
		t.Fatal("listeners unexpectedly share one address")
	}
	_ = publicLn.Close()
	_ = adminLn.Close()
}

func TestListenServersAdminConflictFailsBeforeStartup(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()

	publicLn, adminLn, err := listenServers("127.0.0.1:0", occupied.Addr().String())
	if err == nil {
		if publicLn != nil {
			_ = publicLn.Close()
		}
		if adminLn != nil {
			_ = adminLn.Close()
		}
		t.Fatal("admin listener conflict was not reported")
	}
	if publicLn != nil || adminLn != nil {
		t.Fatal("failed bind leaked a listener handle")
	}
}

func TestQueueLeaseDefaultsToLongestJobTimeout(t *testing.T) {
	cfg := &config.Config{ReviewTimeout: 10 * time.Minute, RespondTimeout: 20 * time.Minute}
	if got := queueLease(cfg); got != 25*time.Minute {
		t.Fatalf("default lease = %s, want respond timeout plus slack", got)
	}
	cfg.QueueJobLease = 30 * time.Minute
	if got := queueLease(cfg); got != 30*time.Minute {
		t.Fatalf("explicit lease = %s", got)
	}
}
