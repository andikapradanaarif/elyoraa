package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCrushSettingsDirectories(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, key := range []string{"CRUSH_GLOBAL_CONFIG", "CRUSH_GLOBAL_DATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		t.Setenv(key, "")
	}
	if got := crushConfigDir(); got != filepath.Join(home, ".config", "crush") {
		t.Fatalf("config directory: %s", got)
	}
	if got := crushDataDir(); got != filepath.Join(home, ".local", "share", "crush") {
		t.Fatalf("data directory: %s", got)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "xdg-data"))
	if got := crushConfigDir(); got != filepath.Join(home, "xdg-config", "crush") {
		t.Fatalf("XDG config directory: %s", got)
	}
	if got := crushDataDir(); got != filepath.Join(home, "xdg-data", "crush") {
		t.Fatalf("XDG data directory: %s", got)
	}
	t.Setenv("CRUSH_GLOBAL_CONFIG", filepath.Join(home, "custom-config"))
	t.Setenv("CRUSH_GLOBAL_DATA", filepath.Join(home, "custom-data"))
	if got := crushConfigDir(); got != filepath.Join(home, "custom-config") {
		t.Fatalf("Crush config override: %s", got)
	}
	if got := crushDataDir(); got != filepath.Join(home, "custom-data") {
		t.Fatalf("Crush data override: %s", got)
	}
}

func TestLoadPortDotenvPrecedence(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "test.env")
	if err := os.WriteFile(envFile, []byte("PORT=8083\n"), 0o600); err != nil {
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
	if got := LoadPort(); got != "8083" {
		t.Fatalf("dotenv port = %q, want 8083", got)
	}
	t.Setenv("PORT", "8082")
	if got := LoadPort(); got != "8082" {
		t.Fatalf("environment port = %q, want 8082", got)
	}
}

func TestCrushConfigurationDefaultsAndOverrides(t *testing.T) {
	t.Setenv("ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	t.Setenv("GITHUB_APP_ID", "1")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "/test/key.pem")
	t.Setenv("GITHUB_WEBHOOK_SECRET", "test")
	for _, key := range []string{"CRUSH_BIN", "CRUSH_MODEL", "CRUSH_CONFIG_DIR", "CRUSH_AUTH_DATA_DIR", "REVIEW_RECOVERY_ATTEMPTS", "REVIEW_RECOVERY_TIMEOUT"} {
		t.Setenv(key, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CrushBin != "crush" || cfg.CrushModel != "" {
		t.Fatalf("runtime defaults: binary=%q model=%q", cfg.CrushBin, cfg.CrushModel)
	}
	if cfg.ReviewRecoveryAttempts != 2 || cfg.ReviewRecoveryTimeout != 4*time.Minute {
		t.Fatalf("recovery defaults: attempts=%d timeout=%s", cfg.ReviewRecoveryAttempts, cfg.ReviewRecoveryTimeout)
	}
	t.Setenv("CRUSH_BIN", "/custom/crush")
	t.Setenv("CRUSH_MODEL", "provider/model")
	t.Setenv("CRUSH_CONFIG_DIR", "/custom/config")
	t.Setenv("CRUSH_AUTH_DATA_DIR", "/custom/data")
	t.Setenv("REVIEW_RECOVERY_ATTEMPTS", "3")
	t.Setenv("REVIEW_RECOVERY_TIMEOUT", "90s")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CrushBin != "/custom/crush" || cfg.CrushModel != "provider/model" || cfg.CrushConfigDir != "/custom/config" || cfg.CrushDataDir != "/custom/data" {
		t.Fatal("Crush environment overrides were not applied")
	}
	if cfg.ReviewRecoveryAttempts != 3 || cfg.ReviewRecoveryTimeout != 90*time.Second {
		t.Fatal("review recovery environment overrides were not applied")
	}
	t.Setenv("REVIEW_RECOVERY_ATTEMPTS", "-1")
	if _, err = Load(); err == nil {
		t.Fatal("negative recovery attempt budget accepted")
	}
	t.Setenv("REVIEW_RECOVERY_ATTEMPTS", "1")
	t.Setenv("REVIEW_RECOVERY_TIMEOUT", "0s")
	if _, err = Load(); err == nil {
		t.Fatal("zero recovery timeout accepted")
	}
}
