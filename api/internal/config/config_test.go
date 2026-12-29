package config

import (
	"os"
	"path/filepath"
	"testing"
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
	for _, key := range []string{"CRUSH_BIN", "CRUSH_MODEL", "CRUSH_CONFIG_DIR", "CRUSH_AUTH_DATA_DIR"} {
		t.Setenv(key, "")
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CrushBin != "crush" || cfg.CrushModel != "" {
		t.Fatalf("runtime defaults: binary=%q model=%q", cfg.CrushBin, cfg.CrushModel)
	}
	if cfg.AgentTraceRetentionDays != 14 {
		t.Fatalf("agent trace retention default = %d, want 14", cfg.AgentTraceRetentionDays)
	}
	t.Setenv("CRUSH_BIN", "/custom/crush")
	t.Setenv("CRUSH_MODEL", "provider/model")
	t.Setenv("CRUSH_CONFIG_DIR", "/custom/config")
	t.Setenv("CRUSH_AUTH_DATA_DIR", "/custom/data")
	t.Setenv("AGENT_TRACE_RETENTION_DAYS", "7")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CrushBin != "/custom/crush" || cfg.CrushModel != "provider/model" || cfg.CrushConfigDir != "/custom/config" || cfg.CrushDataDir != "/custom/data" {
		t.Fatal("Crush environment overrides were not applied")
	}
	if cfg.AgentTraceRetentionDays != 7 {
		t.Fatalf("agent trace retention override = %d, want 7", cfg.AgentTraceRetentionDays)
	}
}

// baseEnv establishes the minimal valid environment Load requires.
func baseEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ENV_FILE", filepath.Join(t.TempDir(), "missing.env"))
	t.Setenv("GITHUB_APP_ID", "1")
	t.Setenv("GITHUB_APP_PRIVATE_KEY", "/test/key.pem")
	t.Setenv("GITHUB_WEBHOOK_SECRET", "test")
}

func TestLoadFailsFastOnInvalidValues(t *testing.T) {
	baseEnv(t)
	cases := []struct{ key, value string }{
		{"ELYORAA_PAUSED", "yes"},               // strconv.ParseBool rejects
		{"REVIEW_TIMEOUT", "30minutes"},         // not Go duration syntax
		{"MAX_CONCURRENT_REVIEWS", "two"},       // not an int
		{"CRUSH_RETRY_BACKOFFS", "30s,soon,5m"}, // one bad list element poisons all
		{"MENTION_RATE_WINDOW", "an hour"},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			baseEnv(t)
			t.Setenv(tc.key, tc.value)
			cfg, err := Load()
			if err == nil {
				t.Fatalf("%s=%q accepted silently (cfg loaded with fallback)", tc.key, tc.value)
			}
			if cfg != nil {
				t.Fatal("config returned alongside parse error")
			}
		})
	}
}

func TestLoadValidationBounds(t *testing.T) {
	cases := []struct {
		name    string
		key     string
		value   string
		wantErr string
	}{
		{"zero review workers", "MAX_CONCURRENT_REVIEWS", "0", "MAX_CONCURRENT_REVIEWS"},
		{"negative respond workers", "MAX_CONCURRENT_RESPONDS", "-1", "MAX_CONCURRENT_RESPONDS"},
		{"zero review timeout", "REVIEW_TIMEOUT", "0s", "REVIEW_TIMEOUT"},
		{"zero comment timeout", "COMMENT_TIMEOUT", "0s", "COMMENT_TIMEOUT"},
		{"zero gate timeout", "GATE_TIMEOUT", "0s", "GATE_TIMEOUT"},
		{"zero worktree ttl", "WORKTREE_TTL_HOURS", "0", "WORKTREE_TTL_HOURS"},
		{"relative metrics path", "METRICS_PATH", "metrics", "METRICS_PATH"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseEnv(t)
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%q accepted", tc.key, tc.value)
			}
		})
	}
}

func TestQueueJobLeaseMustCoverJobRuntime(t *testing.T) {
	baseEnv(t)
	t.Setenv("REVIEW_TIMEOUT", "30m")
	t.Setenv("QUEUE_JOB_LEASE", "20m")
	if _, err := Load(); err == nil {
		t.Fatal("lease shorter than review timeout accepted")
	}
	t.Setenv("QUEUE_JOB_LEASE", "35m")
	if _, err := Load(); err != nil {
		t.Fatalf("valid lease rejected: %v", err)
	}
	// A longer RESPOND_TIMEOUT widens the required lease.
	t.Setenv("RESPOND_TIMEOUT", "40m")
	if _, err := Load(); err == nil {
		t.Fatal("lease shorter than respond timeout accepted")
	}
}

func TestPRSkipLabelExplicitEmptyDisables(t *testing.T) {
	baseEnv(t)
	// Default present.
	if cfg, err := Load(); err != nil || cfg.PRSkipLabel != "elyoraa:skip" {
		t.Fatalf("default skip label: %q err=%v", cfg.PRSkipLabel, err)
	}
	// Explicitly empty disables — LookupEnv distinguishes unset from empty.
	t.Setenv("PR_SKIP_LABEL", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PRSkipLabel != "" {
		t.Fatalf("explicit empty PR_SKIP_LABEL = %q, want disabled", cfg.PRSkipLabel)
	}
}

func TestQueueFilePathDefaultAlignedWithCompose(t *testing.T) {
	baseEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.QueueFilePath != "/var/lib/elyoraa/queue/queue.db" {
		t.Fatalf("queue file default = %q", cfg.QueueFilePath)
	}
}

func TestResolveQueuePath(t *testing.T) {
	existsBoth := func(string) bool { return true }
	existsNone := func(string) bool { return false }
	existsLegacyOnly := func(p string) bool { return p == "/legacy" }
	var warnings int
	warn := func(string, ...any) { warnings++ }

	if got := resolveQueuePath("/current", "/legacy", existsNone, warn); got != "/current" {
		t.Fatalf("fresh install: got %q", got)
	}
	if got := resolveQueuePath("/current", "/legacy", existsLegacyOnly, warn); got != "/legacy" {
		t.Fatalf("upgrade with legacy queue: got %q — would strand pending jobs", got)
	}
	if got := resolveQueuePath("/current", "/legacy", existsBoth, warn); got != "/current" {
		t.Fatalf("collision: got %q", got)
	}
	if warnings < 2 {
		t.Fatalf("legacy fallback and collision must warn, got %d warnings", warnings)
	}
}

func TestReviewConvergenceRounds(t *testing.T) {
	baseEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReviewConvergenceRounds != 3 {
		t.Fatalf("default = %d, want 3", cfg.ReviewConvergenceRounds)
	}

	baseEnv(t)
	t.Setenv("REVIEW_CONVERGENCE_ROUNDS", "0")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("0 (disabled) rejected: %v", err)
	}
	if cfg.ReviewConvergenceRounds != 0 {
		t.Fatalf("explicit 0 = %d", cfg.ReviewConvergenceRounds)
	}

	baseEnv(t)
	t.Setenv("REVIEW_CONVERGENCE_ROUNDS", "-1")
	if _, err := Load(); err == nil {
		t.Fatal("negative REVIEW_CONVERGENCE_ROUNDS accepted")
	}
}
