package usecase

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
)

// repoConfigFile is the per-repo config path, read from the default branch.
const repoConfigFile = ".elyoraa.yml"

// loadRepoConfig reads and validates the repository's .elyoraa.yml. The file
// comes from the bare clone's HEAD — the default branch — so a PR can never
// supply its own config. Any failure (repo not cloned yet, file missing,
// invalid YAML/values) yields the zero config, meaning global defaults apply.
// The read is a local `git show` — sub-millisecond — so we do it per webhook
// rather than caching and going stale.
func loadRepoConfig(ctx context.Context, c *cache.Cache, owner, repo string) domain.RepoConfig {
	var rc domain.RepoConfig
	if c == nil {
		return rc
	}
	raw, err := c.ReadRepoFile(ctx, owner, repo, repoConfigFile)
	if err != nil {
		return rc
	}
	return parseRepoConfig(raw, owner+"/"+repo)
}

// Only the registered default branch may supply Linguist policy.
// Explicit .gitattributes rules (including negation like -linguist-generated)
// take precedence over path heuristics; ignored_paths always excludes.
func reviewExclusions(ctx context.Context, c *cache.Cache, owner, repo string, ignored []string) func(string) bool {
	var decide func(string) (bool, bool)
	if c != nil {
		if raw, err := c.ReadRepoFile(ctx, owner, repo, ".gitattributes"); err == nil {
			decide = gitattrDecision(raw)
		}
	}
	return func(p string) bool {
		if len(ignored) > 0 && ignoredPath(ignored, p) {
			return true
		}
		if decide != nil {
			if excluded, explicit := decide(p); explicit {
				return excluded
			}
		}
		return isGeneratedPath(p)
	}
}

// parseRepoConfig validates raw .elyoraa.yml bytes; invalid YAML or unknown
// enum values degrade to (parts of) the zero config, i.e. global defaults.
func parseRepoConfig(raw []byte, repo string) domain.RepoConfig {
	var rc domain.RepoConfig
	if err := yaml.Unmarshal(raw, &rc); err != nil {
		slog.Warn("invalid "+repoConfigFile+", using defaults", "repo", repo, "error", err)
		return domain.RepoConfig{}
	}
	switch rc.BlockOnSeverity {
	case "", "low", "medium", "high":
	default:
		slog.Warn("invalid block_on_severity, using medium and disabling automatic approval", "repo", repo)
		rc.BlockOnSeverity = "medium"
		rc.AutoApprove = false
	}
	if rc.MentionRouter != "" && rc.MentionRouter != "keywords" && rc.MentionRouter != "agent" {
		slog.Warn(repoConfigFile+": unknown mention_router, using global", "repo", repo, "value", rc.MentionRouter)
		rc.MentionRouter = ""
	}
	if rc.SizeGateMode != "" && rc.SizeGateMode != "deterministic" && rc.SizeGateMode != "agent" {
		slog.Warn(repoConfigFile+": unknown size_gate_mode, using global", "repo", repo, "value", rc.SizeGateMode)
		rc.SizeGateMode = ""
	}
	return rc
}

// repoEnabled reports whether the repo config disables elyoraa entirely.
func repoEnabled(rc domain.RepoConfig) bool {
	return rc.Enabled == nil || *rc.Enabled
}

// mentionRouterFor resolves the effective router for a repo.
func mentionRouterFor(cfg *config.Config, rc domain.RepoConfig) string {
	if rc.MentionRouter != "" {
		return rc.MentionRouter
	}
	return cfg.MentionRouter
}

// sizeGateModeFor resolves the effective size-gate mode for a repo.
func sizeGateModeFor(cfg *config.Config, rc domain.RepoConfig) string {
	if rc.SizeGateMode != "" {
		return rc.SizeGateMode
	}
	if cfg.SizeGateMode != "" {
		return cfg.SizeGateMode
	}
	return "deterministic"
}

// budgetMinutesFor resolves the review-time budget.
func budgetMinutesFor(cfg *config.Config, rc domain.RepoConfig) int {
	if rc.BudgetMinutes > 0 {
		return rc.BudgetMinutes
	}
	return cfg.PRReviewBudgetMinutes
}

// linesPerMinuteFor resolves the pre-calibration sizing rate.
func linesPerMinuteFor(cfg *config.Config, rc domain.RepoConfig) int {
	if rc.LinesPerMinute > 0 {
		return rc.LinesPerMinute
	}
	return cfg.PRLinesPerMinute
}

// skipLabelFor resolves the opt-out label name.
func skipLabelFor(cfg *config.Config, rc domain.RepoConfig) string {
	if rc.SkipLabel != "" {
		return rc.SkipLabel
	}
	return cfg.PRSkipLabel
}

// jobBudget returns the budget recorded on the job, else the global default.
func jobBudget(cfg *config.Config, j domain.Review) int {
	if j.BudgetMinutes > 0 {
		return j.BudgetMinutes
	}
	return cfg.PRReviewBudgetMinutes
}

// ignoredPath matches .elyoraa.yml ignored_paths entries against a
// repo-relative path, approximating .gitignore rules: a bare name
// ("vendor", "*.pb.go") matches a file or directory component at any depth,
// a slash-bearing pattern is anchored to the repo root, "**" spans zero or
// more path segments, and a matched directory ignores its whole subtree.
func ignoredPath(patterns []string, filePath string) bool {
	segs := strings.Split(filePath, "/")
	for _, p := range patterns {
		p = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(p), "/"), "/")
		if p == "" {
			continue
		}
		if !strings.Contains(p, "/") {
			for _, s := range segs {
				if ok, _ := path.Match(p, s); ok {
					return true
				}
			}
			continue
		}
		if matchGlobPath(strings.Split(p, "/"), segs) {
			return true
		}
	}
	return false
}

// matchGlobPath matches path segments against glob segments; "**" spans
// zero or more segments and exhausting the pattern means a leading
// directory matched (whose subtree is ignored).
func matchGlobPath(pat, segs []string) bool {
	if len(pat) == 0 {
		return true
	}
	if len(segs) == 0 {
		return false
	}
	if pat[0] == "**" {
		for i := 0; i <= len(segs); i++ {
			if matchGlobPath(pat[1:], segs[i:]) {
				return true
			}
		}
		return false
	}
	ok, _ := path.Match(pat[0], segs[0])
	return ok && matchGlobPath(pat[1:], segs[1:])
}

func reviewGuidelines(ctx context.Context, c *cache.Cache, j *domain.Review, rc domain.RepoConfig) string {
	text := rc.Instructions
	if len(rc.FocusPaths) > 0 {
		text += "\nFocus paths: " + strings.Join(rc.FocusPaths, ", ")
	}
	if file := rc.ConventionsFile; c != nil && fs.ValidPath(file) && file != "." && !crushSensitivePath(file) {
		if raw, err := c.ReadRepoFile(ctx, j.Owner, j.Repo, file); err == nil {
			text += "\n" + string(raw)
		}
	}
	return strings.ToValidUTF8(text[:min(8192, len(text))], "")
}

type remotePolicyCacheEntry struct {
	rc      domain.RepoConfig
	expires time.Time
}

// remotePolicyWithTTL reads .elyoraa.yml from GitHub's default branch with a
// short negative/positive cache. It exists specifically to break the stale
// disabled-clone deadlock: when a push flips enabled:false to enabled:true,
// the next webhook can observe that before the local bare clone is fetched,
// while a deliberately disabled repo costs at most one API read per minute.
func (u *WebhookUsecase) remotePolicyWithTTL(ctx context.Context, id int64, owner, repo string) (domain.RepoConfig, error) {
	key := strings.ToLower(owner + "/" + repo)
	now := time.Now()
	u.policyMu.Lock()
	if u.policyTTL == nil {
		u.policyTTL = map[string]remotePolicyCacheEntry{}
	}
	if hit, ok := u.policyTTL[key]; ok && now.Before(hit.expires) {
		u.policyMu.Unlock()
		return hit.rc, nil
	}
	u.policyMu.Unlock()

	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	raw, err := u.gh.DefaultPolicy(bounded, id, owner, repo)
	cancel()
	if err != nil {
		return domain.RepoConfig{}, err
	}
	rc := parseRepoConfig(raw, key)
	u.policyMu.Lock()
	u.policyTTL[key] = remotePolicyCacheEntry{rc: rc, expires: now.Add(time.Minute)}
	u.policyMu.Unlock()
	return rc, nil
}

func (u *WebhookUsecase) intakePolicy(ctx context.Context, id int64, owner, repo string) (domain.RepoConfig, error) {
	if u.projects != nil {
		proj, err := u.projects.Get(ctx, owner, repo)
		switch {
		case errors.Is(err, repository.ErrProjectNotFound):
			return domain.RepoConfig{}, nil
		case err != nil:
			return domain.RepoConfig{}, fmt.Errorf("project registry: %w", err)
		case !proj.Enabled:
			return domain.RepoConfig{}, nil
		}
		if u.cache == nil {
			return domain.RepoConfig{}, nil
		}
	} else if u.cache == nil || !u.cache.Registered(owner, repo) {
		return domain.RepoConfig{}, nil
	}
	if u.cache.IsCloned(owner, repo) {
		local := loadRepoConfig(ctx, u.cache, owner, repo)
		if repoEnabled(local) {
			return local, nil
		}
		// The local bare clone is only fetched after a job is accepted. If it
		// still contains enabled:false, consult the live default branch once
		// (TTL-bounded); otherwise pushing enabled:true could never wake the
		// repository up. On API failure keep the fail-closed local state.
		if remote, err := u.remotePolicyWithTTL(ctx, id, owner, repo); err == nil {
			return remote, nil
		}
		return local, nil
	}
	return u.remotePolicyWithTTL(ctx, id, owner, repo)
}
