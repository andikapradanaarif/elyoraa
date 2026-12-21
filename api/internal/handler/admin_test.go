package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/usecase"
	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testAdminHandler(t *testing.T, cfg *config.Config) (*AdminHandler, *usecase.AdminUsecase, *repository.AdminStore) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping Postgres integration test")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := migration.New(pool).Up(context.Background()); err != nil {
		pool.Close()
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(pool.Close)
	store := repository.NewAdminStore(pool)
	uc := usecase.NewAdminUsecase(cfg, store, nil)
	return NewAdmin(uc, nil, nil, false), uc, store
}

func adminTestMux(a *AdminHandler) *http.ServeMux {
	mux := http.NewServeMux()
	a.RegisterConsole(mux, nil)
	return mux
}

func postAdminJSON(t *testing.T, mux http.Handler, path string, body string, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.20:12345"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestSetupPINEndpointUniform401AndPinSetResponse(t *testing.T) {
	email := fmt.Sprintf("handler-%d@example.com", time.Now().UnixNano())
	a, uc, _ := testAdminHandler(t, &config.Config{})
	mux := adminTestMux(a)
	_, setupToken, err := uc.Invite(context.Background(), email, "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}

	login := postAdminJSON(t, mux, "/admin/api/auth/login", `{"email":"`+email+`","pin":"123456"}`, "")
	if login.Code != http.StatusUnauthorized {
		t.Fatalf("unclaimed login status = %d, want uniform 401 (not setup enumeration)", login.Code)
	}

	for _, body := range []string{
		`{"email":"` + email + `","pin":"123456"}`,
		`{"email":"unknown-` + email + `","setup_token":"wrong","pin":"123456"}`,
		`{"email":"` + email + `","setup_token":"wrong","pin":"123456"}`,
	} {
		rec := postAdminJSON(t, mux, "/admin/api/auth/setup-pin", body, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad setup status = %d, want 401; body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["error"] != "invalid setup credentials" {
			t.Fatalf("bad setup error body = %q", rec.Body.String())
		}
	}

	validBody, _ := json.Marshal(map[string]string{"email": strings.ToUpper(email), "setup_token": setupToken, "pin": "123456"})
	rec := postAdminJSON(t, mux, "/admin/api/auth/setup-pin", string(validBody), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid setup status = %d body=%s", rec.Code, rec.Body.String())
	}
	var response struct {
		Token  string `json:"token"`
		Member struct {
			PinSet bool `json:"pin_set"`
		} `json:"member"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Token == "" || !response.Member.PinSet {
		t.Fatalf("setup response did not include a session and pin_set=true: %s", rec.Body.String())
	}

	rec = postAdminJSON(t, mux, "/admin/api/auth/setup-pin", string(validBody), "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("token reuse status = %d, want uniform 401", rec.Code)
	}
}

func TestInviteEndpointReturnsOneTimeSetupTokenToMaster(t *testing.T) {
	master := fmt.Sprintf("handler-master-%d@example.com", time.Now().UnixNano())
	cfg := &config.Config{MasterAdminEmail: master, AdminBootstrapToken: "bootstrap-secret"}
	a, _, store := testAdminHandler(t, cfg)
	mux := adminTestMux(a)
	if err := store.EnsureMaster(context.Background(), master); err != nil {
		t.Fatal(err)
	}
	setupBody, _ := json.Marshal(map[string]string{"email": master, "setup_token": "bootstrap-secret", "pin": "123456"})
	setup := postAdminJSON(t, mux, "/admin/api/auth/setup-pin", string(setupBody), "")
	if setup.Code != http.StatusOK {
		t.Fatalf("master setup status=%d body=%s", setup.Code, setup.Body.String())
	}
	var auth struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(setup.Body.Bytes(), &auth); err != nil || auth.Token == "" {
		t.Fatalf("master setup did not return a session: %s", setup.Body.String())
	}

	invited := fmt.Sprintf("handler-invite-%d@example.com", time.Now().UnixNano())
	rec := postAdminJSON(t, mux, "/admin/api/members", `{"email":"`+strings.ToUpper(invited)+`"}`, auth.Token)
	if rec.Code != http.StatusCreated {
		t.Fatalf("invite status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		SetupToken string `json:"setup_token"`
		Member     struct {
			Email string `json:"email"`
		} `json:"member"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.SetupToken == "" || out.Member.Email != invited {
		t.Fatalf("invite did not return one-time token and normalized member: %s", rec.Body.String())
	}
}

func TestClientIPTrustsRealIPOnlyBehindPrivateProxy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		remoteAddr string
		realIP     string
		want       string
	}{
		{"private proxy", "10.0.0.2:1234", "203.0.113.10", "203.0.113.10"},
		{"loopback proxy", "127.0.0.1:1234", "203.0.113.10", "203.0.113.10"},
		{"public peer ignores header", "203.0.113.20:1234", "198.51.100.9", "203.0.113.20"},
		{"invalid header ignored", "10.0.0.2:1234", "not-an-ip", "10.0.0.2"},
		{"malformed remote", "garbage", "203.0.113.10", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/admin/api/auth/login", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.realIP != "" {
				req.Header.Set("X-Real-IP", tc.realIP)
			}
			if got := clientIP(req); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}
