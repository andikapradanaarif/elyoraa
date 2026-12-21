package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestRunHealthcheckUsesDotenvPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	port := listener.Addr().(*net.TCPAddr).Port
	envFile := filepath.Join(t.TempDir(), "test.env")
	if err := os.WriteFile(envFile, []byte(fmt.Sprintf("PORT=%d\n", port)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ENV_FILE", envFile)
	oldPort, hadPort := os.LookupEnv("PORT")
	t.Cleanup(func() {
		if hadPort {
			_ = os.Setenv("PORT", oldPort)
		} else {
			_ = os.Unsetenv("PORT")
		}
	})
	if err := os.Unsetenv("PORT"); err != nil {
		t.Fatal(err)
	}
	if got := runHealthcheck(); got != 0 {
		t.Fatalf("runHealthcheck() = %d, want 0", got)
	}
}
