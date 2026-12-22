package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// Config holds all application configuration loaded from the environment.
type Config struct {
	CheckRuns               bool
	ReviewThreadAck         bool          // post thread-visible lifecycle comments for auto-reviews (default true)
	MasterAdminEmail        string        // console bootstrap account — first login requires a bootstrap token
	AdminPort               string        // dedicated internal console API listener; empty or Port means public mux + proxy secret
	AdminProxySecret        string        // required when the console shares the public listener
	AdminBootstrapToken     string        // first PIN setup credential for MASTER_ADMIN_EMAIL; falls back to AdminToken
	MentionAckMode          string        // "reaction" (default), "comment", or "disabled"
	MentionBareCommands     bool          // opt-in strict leading bare-handle commands (default false)
	CheckProgressInterval   time.Duration // minimum interval between in-progress Check Run updates (default 2m; 0 disables)
	MaxConcurrentResponds   int
	RegisteredRepos         string
	Port                    string
	DatabaseURL             string
	GitHubWebhookSecret     string
	GitHubAppID             int64
	GitHubAppPrivateKeyPath string
	CrushBin                string
	CrushConfigDir          string
	CrushModel              string
	CrushDataDir            string
	PromptsDir              string
	BotHandle               string
	TokenDir                string
	WorkspaceBase           string
	MaxConcurrentReviews    int
	WorktreeTTLHours        time.Duration
	WorkspaceDiskBudgetGB   int
	QueueBackend            string
	QueueFilePath           string
	// QueueJobLease bounds how long a Postgres queue claim may run before
	// another replica may reclaim it. 0 = ReviewTimeout + 5m.
	QueueJobLease         time.Duration
	MaxPatchBytes         int
	MaxChangedFiles       int
	PRSizeGate            bool
	PRReviewBudgetMinutes int
	PRLinesPerMinute      int
	LogLevel              string
	MetricsPath           string
	ReviewTimeout         time.Duration
	CommentTimeout        time.Duration
	HTTPReadTimeout       time.Duration
	HTTPWriteTimeout      time.Duration
	CrushMaxRetries       int
	CrushRetryBackoffs    []time.Duration
	CrushAttemptTimeout   time.Duration
	CrushPreflightCheck   bool
	// ReviewRecoveryAttempts bounds targeted validator/continuation passes per
	// review job across all recoverable failure classes. 0 disables recovery.
	ReviewRecoveryAttempts int
	// ReviewRecoveryTimeout bounds combined targeted recovery time per job. The
	// enclosing job deadline still applies, so recovery can never extend the job budget.
	ReviewRecoveryTimeout time.Duration
	MentionRouter         string        // "keywords" (default) or "agent"
	SizeGateMode          string        // "deterministic" (default) or "agent"
	RespondModel          string        // default CrushModel
	RespondTimeout        time.Duration // default ReviewTimeout
	RespondMaxActions     int
	GateModel             string        // default RespondModel, then CrushModel
	GateTimeout           time.Duration // triage-pass budget only; the job itself gets ReviewTimeout
	// AdminToken protects /jobs* and the metrics path. When empty, those
	// endpoints return 404.
	AdminToken string
	// MentionRateLimit caps mention-triggered jobs per author per repo per
	// MentionRateWindow; 0 disables.
	MentionRateLimit  int
	MentionRateWindow time.Duration
	// ShutdownDrainTimeout bounds how long workers finish in-flight jobs on
	// shutdown; <=0 falls back to ReviewTimeout.
	ShutdownDrainTimeout time.Duration
	// WebhookMaxBytes caps inbound webhook payload size.
	WebhookMaxBytes int64
	// AuditRetentionDays bounds webhook_events retention; <=0 disables the
	// daily cleanup.
	AuditRetentionDays int
	// DailyJobCapPerRepo bounds started jobs per repo per UTC day; 0 disables.
	DailyJobCapPerRepo int
	// Paused drops all webhook processing while leaving the server healthy —
	// a global kill switch.
	Paused bool
	// PRSkipLabel is the per-PR opt-out label — auto-reviews are suppressed
	// while it's present; explicit mentions still run. Empty disables.
	PRSkipLabel string
	// GitBaseURL prefixes clone-on-demand URLs (default https://github.com).
	// Override for GitHub Enterprise or file:// in tests.
	GitBaseURL string
	// GitAskpassPath is the GIT_ASKPASS helper script used for credentialed
	// git operations, including agent-requested repository refreshes.
	GitAskpassPath string
}

func loadDotenv() {
	envFile := os.Getenv("ENV_FILE")
	if envFile == "" {
		envFile = ".env"
	}
	_ = godotenv.Load(envFile)
}

// LoadPort resolves only the HTTP port, using the same dotenv path and
// precedence as Load. The container healthcheck uses it without requiring the
// rest of the application's mandatory secret configuration.
func LoadPort() string {
	loadDotenv()
	return getEnv("PORT", "8080")
}

// Load reads configuration from environment variables and applies defaults.
// It first loads a .env file (or the file pointed to by ENV_FILE) if one exists,
// so values can be kept out of the shell environment during local development.
func Load() (*Config, error) {
	loadDotenv()

	adminPort, adminPortSet := os.LookupEnv("ADMIN_PORT")
	if !adminPortSet {
		adminPort = "8081"
	}

	var env envParser

	// os.LookupEnv (not getEnv): an explicitly empty PR_SKIP_LABEL disables
	// the opt-out label, as documented.
	prSkipLabel := "elyoraa:skip"
	if v, ok := os.LookupEnv("PR_SKIP_LABEL"); ok {
		prSkipLabel = v
	}

	cfg := &Config{
		Port:                   getEnv("PORT", "8080"),
		DatabaseURL:            os.Getenv("DATABASE_URL"),
		CrushBin:               getEnv("CRUSH_BIN", "crush"),
		CrushConfigDir:         getEnv("CRUSH_CONFIG_DIR", crushConfigDir()),
		CrushModel:             os.Getenv("CRUSH_MODEL"),
		CrushDataDir:           getEnv("CRUSH_AUTH_DATA_DIR", crushDataDir()),
		PromptsDir:             getEnv("PROMPTS_DIR", "/app/prompts"),
		BotHandle:              getEnv("BOT_HANDLE", "elyoraa"),
		TokenDir:               getEnv("ELYORAA_TOKEN_DIR", "/var/lib/elyoraa/tokens"),
		WorkspaceBase:          getEnv("WORKSPACE_BASE", "/var/lib/elyoraa/workspace"),
		CheckRuns:              env.getBool("GITHUB_CHECK_RUNS", false),
		ReviewThreadAck:        env.getBool("REVIEW_THREAD_ACK", true),
		MasterAdminEmail:       os.Getenv("MASTER_ADMIN_EMAIL"),
		AdminPort:              adminPort,
		AdminProxySecret:       os.Getenv("ADMIN_PROXY_SECRET"),
		AdminBootstrapToken:    os.Getenv("ADMIN_BOOTSTRAP_TOKEN"),
		MentionAckMode:         strings.ToLower(getEnv("MENTION_ACK_MODE", "reaction")),
		MentionBareCommands:    env.getBool("MENTION_BARE_COMMANDS", false),
		CheckProgressInterval:  env.getDuration("CHECK_PROGRESS_INTERVAL", 2*time.Minute),
		MaxConcurrentResponds:  env.getInt("MAX_CONCURRENT_RESPONDS", 1),
		RegisteredRepos:        os.Getenv("REGISTERED_REPOS"),
		MaxConcurrentReviews:   env.getInt("MAX_CONCURRENT_REVIEWS", 2),
		WorktreeTTLHours:       time.Duration(env.getInt("WORKTREE_TTL_HOURS", 24)) * time.Hour,
		WorkspaceDiskBudgetGB:  env.getInt("WORKSPACE_DISK_BUDGET_GB", 0),
		QueueBackend:           getEnv("QUEUE_BACKEND", "memory"),
		QueueFilePath:          queueFilePath(),
		QueueJobLease:          env.getDuration("QUEUE_JOB_LEASE", 0),
		MaxPatchBytes:          env.getInt("MAX_PATCH_BYTES", 100_000),
		MaxChangedFiles:        env.getInt("MAX_CHANGED_FILES", 50),
		PRSizeGate:             env.getBool("PR_SIZE_GATE", true),
		PRReviewBudgetMinutes:  env.getInt("PR_REVIEW_BUDGET_MINUTES", 15),
		PRLinesPerMinute:       env.getInt("PR_LINES_PER_MINUTE", 100),
		LogLevel:               getEnv("LOG_LEVEL", "info"),
		MetricsPath:            getEnv("METRICS_PATH", "/metrics"),
		ReviewTimeout:          env.getDuration("REVIEW_TIMEOUT", 30*time.Minute),
		CommentTimeout:         env.getDuration("COMMENT_TIMEOUT", time.Minute),
		HTTPReadTimeout:        env.getDuration("HTTP_READ_TIMEOUT", 10*time.Second),
		HTTPWriteTimeout:       env.getDuration("HTTP_WRITE_TIMEOUT", 10*time.Second),
		CrushMaxRetries:        env.getInt("CRUSH_MAX_RETRIES", 3),
		CrushRetryBackoffs:     env.getDurationList("CRUSH_RETRY_BACKOFFS", []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}),
		CrushAttemptTimeout:    env.getDuration("CRUSH_ATTEMPT_TIMEOUT", 0),
		CrushPreflightCheck:    env.getBool("CRUSH_PREFLIGHT_CHECK", true),
		ReviewRecoveryAttempts: env.getInt("REVIEW_RECOVERY_ATTEMPTS", 2),
		ReviewRecoveryTimeout:  env.getDuration("REVIEW_RECOVERY_TIMEOUT", 4*time.Minute),
		MentionRouter:          getEnv("MENTION_ROUTER", "keywords"),
		SizeGateMode:           getEnv("SIZE_GATE_MODE", "deterministic"),
		RespondModel:           getEnv("RESPOND_MODEL", ""),
		RespondTimeout:         env.getDuration("RESPOND_TIMEOUT", 0),
		RespondMaxActions:      env.getInt("RESPOND_MAX_ACTIONS", 4),
		GateModel:              getEnv("GATE_MODEL", ""),
		GateTimeout:            env.getDuration("GATE_TIMEOUT", 5*time.Minute),
		AdminToken:             os.Getenv("ADMIN_TOKEN"),
		MentionRateLimit:       env.getInt("MENTION_RATE_LIMIT", 20),
		MentionRateWindow:      env.getDuration("MENTION_RATE_WINDOW", time.Hour),
		ShutdownDrainTimeout:   env.getDuration("SHUTDOWN_DRAIN_TIMEOUT", 0),
		WebhookMaxBytes:        int64(env.getInt("WEBHOOK_MAX_BYTES", 5<<20)),
		AuditRetentionDays:     env.getInt("AUDIT_RETENTION_DAYS", 30),
		DailyJobCapPerRepo:     env.getInt("DAILY_JOB_CAP_PER_REPO", 0),
		Paused:                 env.getBool("ELYORAA_PAUSED", false),

		GitBaseURL:             getEnv("GIT_BASE_URL", ""),
		GitAskpassPath:         getEnv("GIT_ASKPASS_PATH", "/app/git-askpass.sh"),
	}
	cfg.PRSkipLabel = prSkipLabel

	if len(env.errs) > 0 {
		return nil, fmt.Errorf("invalid environment configuration: %w", errors.Join(env.errs...))
	}

	if cfg.RespondTimeout <= 0 {
		cfg.RespondTimeout = cfg.ReviewTimeout
	}
	if cfg.ShutdownDrainTimeout <= 0 {
		cfg.ShutdownDrainTimeout = cfg.ReviewTimeout
	}
	if budget := time.Duration(cfg.PRReviewBudgetMinutes) * time.Minute; cfg.ReviewTimeout < budget {
		fmt.Fprintf(os.Stderr, "warning: REVIEW_TIMEOUT (%s) < PR_REVIEW_BUDGET_MINUTES (%s) — budget-sized reviews will be killed mid-run; keep REVIEW_TIMEOUT >= the budget\n", cfg.ReviewTimeout, budget)
	}
	if cfg.MentionRateLimit < 0 {
		return nil, fmt.Errorf("MENTION_RATE_LIMIT must be >= 0, got %d", cfg.MentionRateLimit)
	}
	if cfg.MentionRateWindow <= 0 {
		return nil, fmt.Errorf("MENTION_RATE_WINDOW must be > 0, got %s", cfg.MentionRateWindow)
	}
	if cfg.WebhookMaxBytes <= 0 {
		return nil, fmt.Errorf("WEBHOOK_MAX_BYTES must be > 0, got %d", cfg.WebhookMaxBytes)
	}
	if cfg.DailyJobCapPerRepo < 0 {
		return nil, fmt.Errorf("DAILY_JOB_CAP_PER_REPO must be >= 0, got %d", cfg.DailyJobCapPerRepo)
	}
	if cfg.AdminToken == "" {
		fmt.Fprintln(os.Stderr, "warning: ADMIN_TOKEN is unset — /jobs* and the metrics endpoint will return 404")
	}
	if cfg.DatabaseURL != "" && cfg.AdminConsoleOnPublicPort() && cfg.AdminProxySecret == "" {
		return nil, fmt.Errorf("ADMIN_PROXY_SECRET is required when the admin console shares the public listener (set a separate ADMIN_PORT instead)")
	}
	if cfg.DatabaseURL != "" && cfg.MasterAdminEmail != "" && cfg.AdminBootstrapToken == "" && cfg.AdminToken == "" {
		fmt.Fprintln(os.Stderr, "warning: MASTER_ADMIN_EMAIL is set without ADMIN_BOOTSTRAP_TOKEN or ADMIN_TOKEN — first-time master PIN setup will fail")
	}
	if cfg.RespondMaxActions < 1 {
		return nil, fmt.Errorf("RESPOND_MAX_ACTIONS must be >= 1, got %d", cfg.RespondMaxActions)
	}
	if cfg.ReviewRecoveryAttempts < 0 {
		return nil, fmt.Errorf("REVIEW_RECOVERY_ATTEMPTS must be >= 0, got %d", cfg.ReviewRecoveryAttempts)
	}
	if cfg.ReviewRecoveryTimeout <= 0 {
		return nil, fmt.Errorf("REVIEW_RECOVERY_TIMEOUT must be > 0, got %s", cfg.ReviewRecoveryTimeout)
	}

	if cfg.MaxConcurrentReviews < 1 {
		return nil, fmt.Errorf("MAX_CONCURRENT_REVIEWS must be >= 1, got %d", cfg.MaxConcurrentReviews)
	}
	if cfg.MaxConcurrentResponds < 0 {
		return nil, fmt.Errorf("MAX_CONCURRENT_RESPONDS must be >= 0, got %d", cfg.MaxConcurrentResponds)
	}
	if cfg.ReviewTimeout <= 0 {
		return nil, fmt.Errorf("REVIEW_TIMEOUT must be > 0, got %s", cfg.ReviewTimeout)
	}
	if cfg.CommentTimeout <= 0 {
		return nil, fmt.Errorf("COMMENT_TIMEOUT must be > 0, got %s", cfg.CommentTimeout)
	}
	if cfg.GateTimeout <= 0 {
		return nil, fmt.Errorf("GATE_TIMEOUT must be > 0, got %s", cfg.GateTimeout)
	}
	if cfg.WorktreeTTLHours <= 0 {
		return nil, fmt.Errorf("WORKTREE_TTL_HOURS must be > 0, got %s", cfg.WorktreeTTLHours)
	}
	if !strings.HasPrefix(cfg.MetricsPath, "/") {
		return nil, fmt.Errorf("METRICS_PATH must start with /, got %q", cfg.MetricsPath)
	}
	if cfg.QueueJobLease > 0 {
		if longest := max(cfg.ReviewTimeout, cfg.RespondTimeout); cfg.QueueJobLease < longest {
			return nil, fmt.Errorf("QUEUE_JOB_LEASE (%s) must be >= max(REVIEW_TIMEOUT, RESPOND_TIMEOUT) (%s) — a shorter lease re-queues live jobs", cfg.QueueJobLease, longest)
		}
	}

	switch cfg.MentionRouter {
	case "agent", "keywords":
	default:
		return nil, fmt.Errorf("MENTION_ROUTER must be 'agent' or 'keywords', got %q", cfg.MentionRouter)
	}
	switch cfg.SizeGateMode {
	case "agent", "deterministic":
	default:
		return nil, fmt.Errorf("SIZE_GATE_MODE must be 'agent' or 'deterministic', got %q", cfg.SizeGateMode)
	}
	switch cfg.MentionAckMode {
	case "reaction", "comment", "disabled":
	default:
		return nil, fmt.Errorf("MENTION_ACK_MODE must be 'reaction', 'comment', or 'disabled', got %q", cfg.MentionAckMode)
	}
	if cfg.CheckProgressInterval < 0 {
		return nil, fmt.Errorf("CHECK_PROGRESS_INTERVAL must be >= 0, got %s", cfg.CheckProgressInterval)
	}

	appID, err := getInt64("GITHUB_APP_ID")
	if err != nil {
		return nil, fmt.Errorf("GITHUB_APP_ID: %w", err)
	}
	cfg.GitHubAppID = appID

	cfg.GitHubWebhookSecret = os.Getenv("GITHUB_WEBHOOK_SECRET")
	if cfg.GitHubWebhookSecret == "" {
		return nil, fmt.Errorf("GITHUB_WEBHOOK_SECRET is required")
	}

	cfg.GitHubAppPrivateKeyPath = os.Getenv("GITHUB_APP_PRIVATE_KEY")
	if cfg.GitHubAppPrivateKeyPath == "" {
		return nil, fmt.Errorf("GITHUB_APP_PRIVATE_KEY is required (path to private key file)")
	}

	return cfg, nil
}

// queueFilePath resolves the BoltDB queue location. The compose-aligned
// default moved from /var/lib/elyoraa/queue.db into a queue/ subdirectory —
// an upgraded deployment that never set QUEUE_FILE_PATH would otherwise open
// a fresh empty database and strand every queued job and outcome record in
// the legacy file. When the variable is unset and only the legacy file
// exists, keep using it; when both exist, prefer the new default but warn —
// never silently pick between two populated databases.
func queueFilePath() string {
	if v, ok := os.LookupEnv("QUEUE_FILE_PATH"); ok && v != "" {
		return v
	}
	return resolveQueuePath("/var/lib/elyoraa/queue/queue.db", "/var/lib/elyoraa/queue.db",
		func(p string) bool { _, err := os.Stat(p); return err == nil },
		func(msg string, kv ...any) { slog.Warn(msg, kv...) })
}

// resolveQueuePath picks between the current and legacy default locations:
// legacy wins only when it exists alone (an upgrade with a populated queue),
// and a both-exist collision warns rather than silently choosing. Split out
// for testing.
func resolveQueuePath(current, legacy string, exists func(string) bool, warn func(string, ...any)) string {
	cur, leg := exists(current), exists(legacy)
	switch {
	case !cur && leg:
		warn("QUEUE_FILE_PATH unset: using legacy queue file — set QUEUE_FILE_PATH explicitly or move it into the new location", "path", legacy)
		return legacy
	case cur && leg:
		warn("both legacy and current queue files exist; using the current one — migrate or remove the legacy file", "current", current, "legacy", legacy)
	}
	return current
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envParser collects parse errors rather than silently falling back to
// defaults — a mistyped operator value (REVIEW_TIMEOUT=30minutes,
// ELYORAA_PAUSED=yes) must fail fast at startup, not boot with surprising
// behavior.
type envParser struct{ errs []error }

func (p *envParser) fail(key, value string, err error) {
	p.errs = append(p.errs, fmt.Errorf("%s=%q: %w", key, value, err))
}

func (p *envParser) getInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		p.fail(key, v, err)
		return def
	}
	return n
}

func getInt64(key string) (int64, error) {
	v := os.Getenv(key)
	if v == "" {
		return 0, fmt.Errorf("missing")
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid: %w", err)
	}
	return n, nil
}

func (p *envParser) getDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		p.fail(key, v, err)
		return def
	}
	return d
}

func (p *envParser) getDurationList(key string, def []time.Duration) []time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	parts := strings.Split(v, ",")
	out := make([]time.Duration, 0, len(parts))
	for _, part := range parts {
		d, err := time.ParseDuration(strings.TrimSpace(part))
		if err != nil {
			p.fail(key, v, err)
			return def
		}
		out = append(out, d)
	}
	if len(out) == 0 {
		p.fail(key, v, fmt.Errorf("empty list"))
		return def
	}
	return out
}

func (p *envParser) getBool(key string, def bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		p.fail(key, v, err)
		return def
	}
	return b
}

// Crush keeps provider settings in both the user config and data directories.
func crushConfigDir() string {
	if dir := os.Getenv("CRUSH_GLOBAL_CONFIG"); dir != "" {
		return dir
	}
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "crush")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "crush")
}
func crushDataDir() string {
	if dir := os.Getenv("CRUSH_GLOBAL_DATA"); dir != "" {
		return dir
	}
	if dir := os.Getenv("XDG_DATA_HOME"); dir != "" {
		return filepath.Join(dir, "crush")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "crush")
}

// AdminConsoleOnPublicPort reports whether console routes must share the
// public webhook listener. The default is a separate internal ADMIN_PORT.
func (c *Config) AdminConsoleOnPublicPort() bool {
	return c.AdminPort == "" || c.AdminPort == c.Port
}
