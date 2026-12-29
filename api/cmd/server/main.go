package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/handler"
	"github.com/andikapradanaarif/elyoraa/internal/metrics"
	"github.com/andikapradanaarif/elyoraa/internal/middleware"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
	"github.com/andikapradanaarif/elyoraa/internal/startup"
	"github.com/andikapradanaarif/elyoraa/internal/usecase"
	"github.com/andikapradanaarif/elyoraa/migration"
	"github.com/jackc/pgx/v5/pgxpool"
)

// queueLease covers the longest job runtime plus cleanup slack. Respond
// jobs can outlive review jobs when RESPOND_TIMEOUT is larger; using only
// REVIEW_TIMEOUT would requeue those live jobs on another replica.
func queueLease(cfg *config.Config) time.Duration {
	if cfg.QueueJobLease > 0 {
		return cfg.QueueJobLease
	}
	return max(cfg.ReviewTimeout, cfg.RespondTimeout) + 5*time.Minute
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(runHealthcheck())
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "config: %v\n", err)
		os.Exit(1)
	}

	initLogging(cfg.LogLevel)

	checks := startup.Check(cfg)
	startup.LogResults(checks)
	if startup.HasFailures(checks) {
		fmt.Fprintln(os.Stderr, "startup checks failed; fix the issues above or set the missing dependencies")
		os.Exit(1)
	}

	if err := os.MkdirAll(cfg.WorkspaceBase, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "workspace base: %v\n", err)
		os.Exit(1)
	}

	githubClient, err := github.NewClient(cfg.GitHubAppID, cfg.GitHubAppPrivateKeyPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "github client: %v\n", err)
		os.Exit(1)
	}

	tokenDir := cfg.TokenDir

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	db, err := repository.NewDB(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "database: %v\n", err)
		os.Exit(1)
	}
	var projectStore *repository.ProjectStore
	if db != nil {
		if err := migration.New(db).Up(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
			os.Exit(1)
		}
		defer db.Close()
		projectStore = repository.NewProjectStore(db)
	}

	c := cache.New(cfg.WorkspaceBase, cfg.GitAskpassPath, tokenDir, cfg.GitBaseURL)
	if err := c.SweepStaleTokens(); err != nil {
		fmt.Fprintf(os.Stderr, "token sweep: %v\n", err)
		os.Exit(1)
	}
	if projectStore != nil {
		if err := bootstrapProjectRegistry(ctx, c, projectStore, cfg.RegisteredRepos); err != nil {
			fmt.Fprintf(os.Stderr, "project registry bootstrap: %v\n", err)
			os.Exit(1)
		}
		c.SetRegisteredFunc(func(ctx context.Context, owner, repo string) (bool, error) {
			proj, err := projectStore.Get(ctx, owner, repo)
			switch {
			case errors.Is(err, repository.ErrProjectNotFound):
				return false, nil
			case err != nil:
				return false, err
			default:
				return proj.Enabled, nil
			}
		})
	} else if err := c.ConfigureRegistry(cfg.RegisteredRepos); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	m := metrics.New()
	store := repository.NewWebhookStore(db)
	auditStore := repository.NewAuditStore(db)

	// instance identifies this replica — Postgres queue claims, dedup
	// claims, and job records all carry it.
	hostname, _ := os.Hostname()
	instance := fmt.Sprintf("%s-%d-%d", hostname, os.Getpid(), time.Now().UnixNano())

	// The queue lease is also the dedup orphan horizon: a job can't
	// legitimately outlive it, so a claim older than it with no queue row
	// belongs to a dead replica.
	lease := queueLease(cfg)

	var d dedup.Interface
	if cfg.QueueBackend == "postgres" {
		d = dedup.NewPostgres(ctx, db, instance, lease)
	} else {
		d = dedup.New()
	}

	qBackend, err := newQueueBackend(cfg, db, instance, lease)
	if err != nil {
		fmt.Fprintf(os.Stderr, "queue backend: %v\n", err)
		os.Exit(1)
	}

	reviewUC := usecase.NewReviewUsecase(cfg, c, githubClient, d, store, m)
	reviewUC.SetAuditStore(auditStore)
	if projectStore != nil {
		reviewUC.SetProjectStore(projectStore)
	}
	q := queue.NewWithBackend(cfg.MaxConcurrentReviews, reviewUC, m, qBackend)
	q.SetRespondWorkers(cfg.MaxConcurrentResponds)
	// The queue needs the usecase as its processor, so the usecase gets the
	// queue back via setter: respond-job dispatch + prior-status lookup.
	reviewUC.SetQueue(q)

	webhookUC := usecase.NewWebhookUsecase(cfg, githubClient, d, q, store, c, m)
	if projectStore != nil {
		webhookUC.SetProjectStore(projectStore)
	}
	h := handler.New(cfg, webhookUC, m)

	// Web console: members and sessions live in Postgres, so the whole
	// console is absent without DATABASE_URL. The master admin row is
	// upserted at boot so the env-configured email can always complete
	// first-login PIN setup.
	var adminUC *usecase.AdminUsecase
	var adminH *handler.AdminHandler
	if db != nil {
		adminStore := repository.NewAdminStore(db)
		if cfg.MasterAdminEmail != "" {
			if err := adminStore.EnsureMaster(ctx, cfg.MasterAdminEmail); err != nil {
				slog.Warn("master admin bootstrap failed", "error", err)
			}
		}
		registrar := usecase.NewProjectRegistrar(ctx, c, githubClient, projectStore)
		adminUC = usecase.NewAdminUsecase(cfg, adminStore, registrar)
		adminH = handler.NewAdmin(adminUC, registrar, store, false, auditStore)
	}

	mux := http.NewServeMux()
	h.Register(mux)
	var adminMux *http.ServeMux
	if adminH != nil {
		adminMux = registerConsole(cfg, mux, adminH, h.FilterJobs)
	}
	handler := middleware.RequestID(mux)

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadTimeout:       cfg.HTTPReadTimeout,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      cfg.HTTPWriteTimeout,
	}

	var adminSrv *http.Server
	if adminMux != nil {
		adminSrv = &http.Server{
			Addr:              ":" + cfg.AdminPort,
			Handler:           middleware.RequestID(adminMux),
			ReadTimeout:       cfg.HTTPReadTimeout,
			ReadHeaderTimeout: 5 * time.Second,
			WriteTimeout:      cfg.HTTPWriteTimeout,
		}
	}

	adminAddr := ""
	if adminSrv != nil {
		adminAddr = adminSrv.Addr
	}
	publicLn, adminLn, err := listenServers(srv.Addr, adminAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen: %v\n", err)
		os.Exit(1)
	}

	// Jobs recorded as "processing" at boot were killed mid-flight by the
	// last shutdown — mark them failed (retryable via POST /jobs/retry) and
	// fix their pending comments. Workers and maintenance start only after
	// every required listener is bound so a port conflict cannot leave the
	// process serving health checks without review capacity.
	reviewUC.ReconcileStuckJobs(ctx)

	// startDone lets shutdown wait for the workers' final bookkeeping and the
	// backend close — after cancel(), Start unwinds the worker pool and only
	// then releases shared resources (Bolt above all).
	startDone := make(chan struct{})
	go func() {
		q.Start(ctx)
		close(startDone)
	}()
	go runSweeper(ctx, c, cfg.WorktreeTTLHours)
	// The evictor deletes registered clones — an operator-managed registry
	// must not shrink itself, so it only runs when explicitly enabled.
	if cfg.WorkspaceDiskBudgetGB > 0 {
		go runEvictor(ctx, c, cfg.WorkspaceDiskBudgetGB)
	}
	if db != nil && cfg.AuditRetentionDays > 0 {
		go runRetention(ctx, store, cfg.AuditRetentionDays)
	}
	if db != nil && cfg.AgentTraceRetentionDays > 0 {
		go runAgentTraceRetention(ctx, auditStore, cfg.AgentTraceRetentionDays)
	}

	serverErr := make(chan error, 2)
	go func() {
		if err := srv.Serve(publicLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- fmt.Errorf("public server: %w", err)
		}
	}()
	if adminSrv != nil {
		go func() {
			if err := adminSrv.Serve(adminLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				serverErr <- fmt.Errorf("admin server: %w", err)
			}
		}()
	}

	slog.Info("elyoraa started",
		"addr", srv.Addr,
		"admin_addr", adminAddr,
		"concurrent", cfg.MaxConcurrentReviews,
		"queue_backend", cfg.QueueBackend,
		"queue_file", cfg.QueueFilePath,
		"database", cfg.DatabaseURL != "",
	)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	serverFailed := false
	select {
	case <-sig:
	case err := <-serverErr:
		slog.Error("http server failed; shutting down", "error", err)
		serverFailed = true
	}

	// Stop accepting HTTP first, then drain workers: in-flight jobs keep
	// their (root) context while we wait, so a clean shutdown lets a running
	// review finish and post. Anything still running after the drain timeout
	// is cancelled below.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	_ = srv.Shutdown(shutdownCtx)
	if adminSrv != nil {
		_ = adminSrv.Shutdown(shutdownCtx)
	}
	shutdownCancel()

	drainCtx, drainCancel := context.WithTimeout(context.Background(), cfg.ShutdownDrainTimeout)
	q.Stop(drainCtx)
	drainCancel()

	cancel()
	// Wait for the worker pool to unwind and the backend to close cleanly —
	// exiting here instead would drop terminal status writes still in flight
	// and (for Bolt) truncate the database file lock handoff.
	<-startDone

	// A server failure is not a clean shutdown: report it so supervisors
	// (compose restart policy, systemd) treat it as a crash, not a stop.
	if serverFailed {
		os.Exit(1)
	}
}

// bootstrapProjectRegistry reconciles the Postgres project registry with
// operator-controlled inputs before any worker starts. Existing rows always
// win: both disk and environment imports are EnsureImported/DO NOTHING calls,
// never policy or clone-state overwrites.
func bootstrapProjectRegistry(ctx context.Context, c *cache.Cache, store *repository.ProjectStore, registeredRepos string) error {
	reset, err := store.ResetInterruptedClones(ctx, "interrupted by server restart")
	if err != nil {
		return fmt.Errorf("reset interrupted clones: %w", err)
	}
	if reset > 0 {
		slog.Warn("reset interrupted project clones", "count", reset)
	}

	cloned, err := c.ListCloned()
	if err != nil {
		return fmt.Errorf("scan cloned repositories: %w", err)
	}
	for _, item := range cloned {
		if err := store.EnsureImported(ctx, item.Owner, item.Repo, "ready", "import"); err != nil {
			return fmt.Errorf("import disk clone %s/%s: %w", item.Owner, item.Repo, err)
		}
	}

	if strings.TrimSpace(registeredRepos) == "" {
		return nil
	}
	slog.Warn("REGISTERED_REPOS is deprecated when DATABASE_URL is set; imported entries do not overwrite database projects")
	type envEntry struct {
		slug  string
		owner string
		repo  string
	}
	entries := make([]envEntry, 0)
	for _, entry := range strings.Split(registeredRepos, ",") {
		slug := strings.ToLower(strings.TrimSpace(entry))
		owner, repo, ok := strings.Cut(slug, "/")
		if !ok || !cache.ValidRepoSlug(owner, repo) {
			return fmt.Errorf("invalid REGISTERED_REPOS entry %q", slug)
		}
		entries = append(entries, envEntry{slug: slug, owner: owner, repo: repo})
	}
	for _, entry := range entries {
		status := "pending"
		if c.IsCloned(entry.owner, entry.repo) {
			status = "ready"
		}
		if err := store.EnsureImported(ctx, entry.owner, entry.repo, status, "env"); err != nil {
			return fmt.Errorf("import REGISTERED_REPOS entry %s: %w", entry.slug, err)
		}
	}
	return nil
}

// listenServers reserves every required HTTP listener synchronously. Binding
// before workers start makes a port conflict a visible startup failure rather
// than a half-running process; a failed admin bind closes the public listener
// it already reserved.
func listenServers(publicAddr, adminAddr string) (net.Listener, net.Listener, error) {
	publicLn, err := net.Listen("tcp", publicAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("public listener %s: %w", publicAddr, err)
	}
	if adminAddr == "" {
		return publicLn, nil, nil
	}
	adminLn, err := net.Listen("tcp", adminAddr)
	if err != nil {
		_ = publicLn.Close()
		return nil, nil, fmt.Errorf("admin listener %s: %w", adminAddr, err)
	}
	return publicLn, adminLn, nil
}

// registerConsole mounts the console API either behind the shared public
// listener (protected by the proxy secret) or on its own internal mux. A
// non-nil return means the caller must serve that mux on cfg.AdminPort.
func registerConsole(cfg *config.Config, publicMux *http.ServeMux, adminH *handler.AdminHandler, listJobs func(r *http.Request, status, jobType, repo string, pr int) []map[string]any) *http.ServeMux {
	adminMux := http.NewServeMux()
	adminH.RegisterConsole(adminMux, listJobs)
	if !cfg.AdminConsoleOnPublicPort() {
		return adminMux
	}
	publicMux.Handle("/admin/api/", adminProxySecretMiddleware(cfg.AdminProxySecret, adminMux))
	return nil
}

// adminProxySecretMiddleware verifies the machine-to-machine console proxy
// credential without exposing timing through its length or content.
func adminProxySecretMiddleware(secret string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(secret))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if secret == "" {
			http.NotFound(w, r)
			return
		}
		got := sha256.Sum256([]byte(r.Header.Get("X-Elyoraa-Admin-Proxy")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func newQueueBackend(cfg *config.Config, db *pgxpool.Pool, instance string, lease time.Duration) (queue.Backend, error) {
	switch cfg.QueueBackend {
	case "postgres":
		if db == nil {
			return nil, fmt.Errorf("QUEUE_BACKEND=postgres requires DATABASE_URL")
		}
		return queue.NewPostgresBackend(db, instance, lease), nil
	case "file", "boltdb":
		return queue.OpenBoltDB(cfg.QueueFilePath, 0)
	case "memory", "":
		return queue.NewMemoryBackend(64), nil
	default:
		return nil, fmt.Errorf("unknown queue backend: %s", cfg.QueueBackend)
	}
}

func initLogging(level string) {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lv})
	slog.SetDefault(slog.New(h))
}

func runSweeper(ctx context.Context, c *cache.Cache, ttl time.Duration) {
	t := time.NewTicker(30 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.Sweep(ctx, ttl); err != nil {
				slog.Warn("sweeper failed", "error", err)
			}
		}
	}
}

func runEvictor(ctx context.Context, c *cache.Cache, budgetGB int) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.EvictLRU(ctx, budgetGB); err != nil {
				slog.Warn("evictor failed", "error", err)
			}
		}
	}
}

// runRetention prunes the webhook audit log daily — the events table stores
// full payloads, so it grows without bound otherwise.
func runRetention(ctx context.Context, store repository.WebhookStore, days int) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
			n, err := store.DeleteOlderThan(ctx, cutoff)
			if err != nil {
				slog.Warn("webhook retention cleanup failed", "error", err)
			} else if n > 0 {
				slog.Info("webhook retention cleanup", "deleted", n, "older_than_days", days)
			}
		}
	}
}

// runAgentTraceRetention prunes turn-by-turn agent messages daily while
// preserving the immutable run and publication metadata they belong to.
func runAgentTraceRetention(ctx context.Context, store repository.AuditStore, days int) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			cutoff := time.Now().AddDate(0, 0, -days)
			n, err := store.PruneMessagesOlderThan(ctx, cutoff)
			if err != nil {
				slog.Warn("agent trace retention cleanup failed", "error", err)
			} else if n > 0 {
				slog.Info("agent trace retention cleanup", "deleted", n, "older_than_days", days)
			}
		}
	}
}
