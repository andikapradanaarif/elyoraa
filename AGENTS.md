# elyoraa — agent notes

## Project layout

- Go module lives in `api/`: `github.com/andikapradanaarif/elyoraa`.
- Architecture and plan docs live in `docs/plan/` (`GIT_AI_REVIEWER.md` — historical Devin-era design; `MENTION_ROUTER.md` — mention-router/gate design; `MENTION_AND_PUBLICATION_RELIABILITY.md` — hybrid acks, mention grammar, location recovery, and publication reliability; `REVIEW_INTELLIGENCE_V2.md`, `REVIEW_INTELLIGENCE_RESEARCH.md`, `REVIEW_RECOVERY.md`, `REVIEW_RECOVERY_RESEARCH.md`, `REVIEW_EVALUATION.md`, `REVIEW_BUDGET.md`, `REVIEW_SYSTEM_AUDIT.md` — historical V2 review architecture and the superseded recovery design, verified literature, offline `reviewscore` V2 harness, and operational safeguards).
- Deployment artifacts live in `api/deploy/`.

## Build / test

```bash
cd api
go build ./...
go vet ./...
go test ./...
```

`go.mod` is on `go 1.25.0` with `ghinstallation/v2.19.0`, `go-github/v88`, and `pgx/v5.9.1`. The Docker builder image is `golang:1.25-alpine`.

## Docker

```bash
docker build -t elyoraa -f api/deploy/Dockerfile api/

cd api/deploy
cp .env.example .env
# edit .env
docker compose up
```

To push the image to GHCR:

```bash
cd api
GHCR_TOKEN=your_pat ./deploy/deploy-ghcr.sh
```

The Debian image builds the user's [Crush fork](https://github.com/andikapradanaarif/crush) at pinned revision `099885a86f81aa30cf1e34ded242b48674f99ecf` using a separate Go 1.27.4 stage (`CRUSH_REPO` / `CRUSH_REF` build args). Compose mounts `~/.config/crush` and `~/.local/share/crush`. No bubblewrap/socat or elevated sandbox capabilities are needed.

## Local development

`api/.env` is loaded automatically by `internal/config.Load` (valo-style), so `make dev` works as soon as you fill in `.env`. Set `ENV_FILE` to use a different env file.

`make dev` fails fast if `git`, `crush`, the GitHub App private key, or `WORKSPACE_BASE` are missing or misconfigured.

## Notes

- The server needs `GITHUB_APP_ID`, `GITHUB_APP_PRIVATE_KEY`, `GITHUB_WEBHOOK_SECRET`, and a configured system `crush` binary (`CRUSH_BIN` overrides it).
- `CRUSH_CONFIG_DIR` and `CRUSH_AUTH_DATA_DIR` point to the trusted global Crush config and auth-data directories (defaults follow Crush XDG/CRUSH_GLOBAL_* settings). JSON and `crushrc` are loaded normally. Per-job configuration and session state live in a temporary directory.
- `PROMPTS_DIR` (default `/app/prompts`) holds the review prompt templates.
- `GIT_ASKPASS_PATH` (default `/app/git-askpass.sh`) is the credential helper for server-side git operations. Crush never receives GitHub installation tokens: the `mcp__elyoraa__sync` tool mints a token in Go and fetches only the job's registered repository.
- The Docker image includes a `HEALTHCHECK` that hits `GET /health`.
- Set `DATABASE_URL` (optional) to enable PostgreSQL-backed admin/project state and the webhook audit log. With a database, the `projects` table is the authoritative repository registry and per-project switchboard; without one, the disk/`REGISTERED_REPOS` fallback is unchanged.
- Set `QUEUE_BACKEND=file` and `QUEUE_FILE_PATH` to use the BoltDB-backed queue. Job outcomes (status, error, attempts, payload) are persisted in the same file's `outcomes` bucket. Claimed jobs move to an `inflight` bucket rather than being deleted — a process killed mid-job leaves the row there and `OpenBoltDB` moves it back to `jobs`, so killed jobs re-run on the next boot. `QUEUE_BACKEND=postgres` (requires `DATABASE_URL`) stores queue, records, and dedup claims in Postgres — the only mode safe for multiple replicas: workers claim via `FOR UPDATE SKIP LOCKED` with a `QUEUE_JOB_LEASE` (default max(`REVIEW_TIMEOUT`, `RESPOND_TIMEOUT`)+5m; when set explicitly it must be >= max(`REVIEW_TIMEOUT`, `RESPOND_TIMEOUT`) — config validation fails startup otherwise) that re-queues a dead worker's job, and supersession propagates through `job_claims.superseded` to the owning replica's watcher. Claims with no queue row older than the lease are expired as orphaned so a crashed replica's claim can't block re-mentions forever.
- `GET /jobs` lists tracked jobs (`?status=failed` filters); `GET /jobs/{key}` shows one; `POST /jobs/retry/{key}` re-enqueues a job without a new webhook. Key formats: `owner/repo/pr/headSHA` for review/split/issue jobs, `respond/owner/repo/number/triggerID` for mention-router jobs.
- Mention routing: `MENTION_ROUTER=keywords` (default) keeps deterministic routing; `=agent` turns every mention into a `respond` job — a Crush run reads the merged discussion (issue comments + reviews + inline comments, ~80 entries/64KB) and declares bounded actions (`request_review`, `request_split` with optional `create`, `request_issue_analysis`, `create_issues`, or reply-only) in a dedicated ` ```elyoraa-actions ` fence that `ReviewUsecase` validates and executes. Slash commands (`/review`, `/split`, `/accept`) bypass the agent entirely. See `docs/plan/MENTION_ROUTER.md`.
- Action authorization runs in Go, not the prompt: `request_review`/`request_split`/`request_issue_analysis` require the PR author or a COLLABORATOR+ association; `create_issues` requires COLLABORATOR+. `create_issues` also requires an outstanding proposal (a completed `split` job without `SplitCreate`, or a visible `create_issues` proposal in the discussion). Trigger identity rides on `Review.TriggerAuthor`/`TriggerAssociation`.
- Size-gate triage: `SIZE_GATE_MODE=deterministic` (default) splits oversize PRs directly. `=agent` is topic-cohesion triage — cohesive mechanical PRs are reviewed even when large, while small multi-topic PRs are asked to split: every non-trivial PR enqueues as a `gate` job whose pinned read-only Crush run (no sync, no history) judges cohesion + reviewability from the title, body, file manifest, and a compact diff (≤48 KiB) embedded in the prompt. Zero-cost bypasses: trivial PRs (≤2 non-generated files AND ≤50 non-generated lines, untruncated) review directly; a truly truncated GitHub manifest (>300 raw files) or extreme effort (>5× budget with no mechanical excuse) splits directly. The configurable `MAX_CHANGED_FILES` cap truncates only in deterministic mode — in agent mode a complete manifest always reaches the gate, and `incompleteManifestBodyWith` aborts only on genuine API truncation. Fallback on triage failure/timeout is budget-aware (`fallback_review` under budget, `fallback_split` over). A `"split"` verdict carries its `reason`/`topics` into the split proposal so mixed-topic PRs are never misframed as size problems. `GATE_TIMEOUT` bounds only the triage pass; the gate job itself gets `REVIEW_TIMEOUT` so a `gate→review` transition isn't starved.
- Convergence advisory: strictly post-discovery — Phase 1 never sees round counts, streaks, or growth measurements. When a `REQUEST_CHANGES` verdict lands on a PR already rejected across `REVIEW_CONVERGENCE_ROUNDS` (default 3, 0 disables) consecutive revisions, the review body and Check Run summary note the streak, name any recurring-file hotspot, and suggest narrowing the PR or `@<bot> /split`. `growth.go`'s `elyoraa-size-v1` scope-growth footer advisory works alongside it, also presentation-only.
- Per-type Crush config: `RESPOND_MODEL`/`RESPOND_TIMEOUT` (default `REVIEW_TIMEOUT`)/`RESPOND_MAX_ACTIONS`, `GATE_MODEL`/`GATE_TIMEOUT` — models default to `CRUSH_MODEL`.
- Crush invocations retry transient failures: `CRUSH_MAX_RETRIES` (default 3, i.e. 4 attempts), `CRUSH_RETRY_BACKOFFS` (default `30s,2m,5m`), `CRUSH_ATTEMPT_TIMEOUT` (default 0 = `REVIEW_TIMEOUT`), `CRUSH_PREFLIGHT_CHECK` (default true, runs `crush --version` before each attempt). Malformed validated output is fail-closed and retried at most once; it never approves.
- Timeout env vars: `REVIEW_TIMEOUT` (default 30m — bounds the whole job incl. retries + reconcile, so keep it >= `PR_REVIEW_BUDGET_MINUTES`; a startup warning fires when it isn't), `COMMENT_TIMEOUT` (default 60s), `HTTP_READ_TIMEOUT`, `HTTP_WRITE_TIMEOUT` (Go duration syntax, e.g. `10m`, `30s`).
- PR size gate: `PR_SIZE_GATE` (default true), `PR_REVIEW_BUDGET_MINUTES` (default 15), `PR_LINES_PER_MINUTE` (default 100). See Review flow.

## Security / ops

- Crush runs from a trusted private job directory so repository-provided JSON/crushrc cannot execute. Its generated project policy disables native tools and guards tool calls to allow only elyoraa repository MCP operations. The Go tools enforce read-only Git argv, rooted file access, secret-path filtering, output bounds, and server-side credentialed refreshes. User global Crush configuration/hooks remain trusted code. GitHub writes still pass through `redactSecrets`.
- `ADMIN_TOKEN` gates `GET /jobs`, `GET /jobs/{key}`, `POST /jobs/retry/{key}` and the metrics route via `Authorization: Bearer`. Unset → those routes return 404.
- `MENTION_RATE_LIMIT` (default 20) / `MENTION_RATE_WINDOW` (default 1h) rate-limit mention-triggered jobs per author+repo (auto-reviews exempt). `DAILY_JOB_CAP_PER_REPO` (default 0 = off) bounds jobs started per repo per UTC day. `ELYORAA_PAUSED=true` acknowledges and drops all webhook events while `/health` stays up.
- `WEBHOOK_MAX_BYTES` (default 5 MiB) caps webhook bodies via `http.MaxBytesReader`. `AUDIT_RETENTION_DAYS` (default 30) prunes the webhook audit table daily (requires `DATABASE_URL`).
- Shutdown: `srv.Shutdown` stops new requests, then `q.Stop` rejects new submissions and waits up to `SHUTDOWN_DRAIN_TIMEOUT` (default `REVIEW_TIMEOUT`) for in-flight jobs before cancelling. Compose sets `stop_grace_period: 35m` — keep it ≥ your drain timeout — and `restart: unless-stopped` so an OOM kill (SIGKILL, no drain) doesn't leave the bot dead. At startup `ReconcileStuckJobs` fails records left in `processing`/`queued` with no surviving queue row and edits their pending comments (retry via `POST /jobs/retry/{key}`); records whose row persisted re-run on their own.
- Production: `QUEUE_BACKEND=file` + `QUEUE_FILE_PATH=/var/lib/elyoraa/queue/queue.db` (named volume in compose) survives restarts — queued AND in-flight jobs re-run on boot; `memory` loses everything, including the records `ReconcileStuckJobs` needs to fix stale "in progress" comments.
- **Replicas**: `file`/`memory` backends are single-instance only (dedup in-memory, BoltDB single-writer). With `QUEUE_BACKEND=postgres`, run N replicas — same image, shared DATABASE_URL. Each webhook still lands on one replica, but claim transactions make double-processing impossible; a replica's crashed jobs re-queue via lease expiry.
- Deploys push `ghcr.io/<owner>/elyoraa:<sha>` plus `:latest`; set `ELYORAA_IMAGE` to the SHA tag and `docker compose pull && docker compose up -d`. Rollback = redeploy the previous SHA. CI runs build/vet/test + golangci-lint (new issues only) + govulncheck (advisory); Dependabot enforces a 7-day minimum release age.

## Review flow

- Without `DATABASE_URL`, repositories must be registered manually — `WORKSPACE_BASE` is the registry. Run `git clone --bare https://github.com/{owner}/{repo}.git WORKSPACE_BASE/{owner}/{repo}.git` on the server (in Docker, clone into `WORKSPACE_HOST_PATH` on the host). With `DATABASE_URL`, manage repositories from Admin Web instead; startup imports existing disk clones and legacy `REGISTERED_REPOS` entries once without overwriting database rows, and enabled projects can be bare-cloned on demand. A plain clone suffices: every `Fetch` self-repairs the two required refspecs (`+refs/heads/*:refs/heads/*` and `+refs/pull/*/head:refs/remotes/origin/pr/*`) before running `fetch --prune` with the installation token via `GIT_ASKPASS`, so branches and PR heads both stay current. Review jobs fetch narrowly — only the PR head ref and its base branch (`Cache.FetchPR`) — instead of every branch and open PR; stacked-PR hints resolve best-effort from refs previous fetches already cached. Fetches are serialized per clone (`lockFetch`) and ref-lock races (`cannot lock ref … is at X but expected Y`) retry with backoff (250ms/1s/3s, `isFetchRace`). Webhooks for unregistered repos are acknowledged and dropped silently (audit status `dropped: repo not registered`); a job whose repo is unregistered after enqueue is `skipped`. `GIT_BASE_URL` selects the host the askpass may answer credentials for (default `github.com`) — match it to wherever the clones came from. `WORKSPACE_DISK_BUDGET_GB` (default 0 = off) optionally enables an LRU evictor that deletes the least-recently-used clone — in disk mode that unregisters the repo; in DB mode it only frees local disk and an enabled project can clone again on demand.
- The agent accesses the job's worktree through `mcp__elyoraa__read_file`, `mcp__elyoraa__list_files`, `mcp__elyoraa__search`, `mcp__elyoraa__git` (read-only argv; no shell), and `mcp__elyoraa__sync`. Git mutations and direct remote operations are unavailable. Prompts reference the sync tool as `{{.SyncCmd}}`.
- Per-repo policy: `.elyoraa.yml` on the repo's **default branch** (`enabled`, `budget_minutes`, `lines_per_minute`, `ignored_paths`, `mention_router`, `size_gate_mode`, `skip_label`). Always read from the bare clone's `HEAD` — a PR can't change its own policy. `enabled: false` drops jobs silently; the effective budget/ignored_paths are persisted on the job at enqueue.
- Opt-out label: `PR_SKIP_LABEL` (default `elyoraa:skip`) suppresses automated jobs on a labeled PR; explicit mentions override it.
- Webhook events:
  - `pull_request` (`opened`, `reopened`, `ready_for_review`) — auto-review.
  - `issue_comment` — if the comment mentions the bot on a PR, trigger rereview; if on an issue, trigger issue analysis.
  - `pull_request_review` (`submitted`, `edited`) — if the review body mentions the bot, trigger rereview.
  - `pull_request_review_comment` (`created`, `edited`) — if the comment mentions the bot, trigger rereview.
  - `issues` (`opened`, `edited`, `reopened`) — if the issue body mentions the bot, trigger issue analysis.
- Draft PRs and `synchronize` pushes never enqueue work. A `synchronize` on a served repo additionally cancels every in-flight non-`respond` job for that PR whose head SHA is now stale — those tokens would burn for a verdict nobody can use (respond/mention jobs are never interrupted).
- Issue analysis (`prompts/issue.md`) summarizes the issue, suggests approaches, proposes a breakdown when the scope is too big, and reads the merged discussion (issue comments + reviews + inline review comments, bounded to 80 entries / 64KB, oldest dropped first) so prior bot replies and human acceptance shape the response. It uses a repo worktree of the registered clone; a job whose clone was removed after enqueue falls back to a temp dir.
- When a human explicitly accepts a proposed breakdown, the reply ends with a `create_issues` JSON block; `processIssue` strips it, creates the issues via the GitHub App, and appends links under the posted comment. Labels are matched case-insensitively against repo labels; a curated vocabulary (plus the `BOT_HANDLE` tag) is auto-created when missing.
- Rereview is triggered by any PR comment/review mentioning the bot handle (`BOT_HANDLE`, default `elyoraa`) — in `keywords` router mode every mention enqueues a review directly; in `agent` mode a `respond` job interprets intent from the full discussion and dispatches bounded actions. The review/split keywords below matter only for the size gate.
- Status visibility: every enqueued job immediately posts a transient status comment saying "queued…" (`queuedBody`, per-type text) — the job may wait behind running work (`MAX_CONCURRENT_REVIEWS` workers), and that wait is visible. `Process` flips the same comment to the "in progress" text (`pendingBody`) on pickup; the final result then replaces it (issue/respond/split replies edit it) or deletes it (reviews). `POST /jobs/retry` refreshes or re-posts the comment the same way; a queue-full drop leaves a "couldn't queue" note on it. All carry the `elyoraa-in-progress` marker so conversation fetches filter them out. For automatic (non-mention) jobs the queued comment posts even when a Check Run was created — the Checks box is invisible in the conversation timeline — unless `REVIEW_THREAD_ACK=false` (default true; mention-triggered jobs still rely on the mention ack). The same flag gates one-off skip notices posted in the thread when automation declines a served repo's PR: drafts ("skipping — will review when ready") and the opt-out label (`postAutoSkipNotice`). Skips for unregistered/disabled repos and bot-authored PRs stay silent, as do `synchronize` pushes.
- Reviews run in two strictly isolated phases so prior findings can't bias the fresh pass: (1) `prompts/review.md` — a blind independent review of the cumulative diff in a pinned worktree. The session has no sync tool, no mem0, no prior reviews/comments/history; the `mcp__elyoraa__git` tool serves only `diff BASE...HEAD -- path` and `show BASE:path`/`show HEAD:path` for the exact pinned revisions — no log/blame/author metadata. (2) `prompts/reconcile.md` — only when a prior bot review has open findings, and strictly after phase 1 completes: a separate isolated Crush session re-verifies each prior finding against current code, classifies `fixed`/`still_present`/`unclear` with evidence, and emits additional comments only for `still_present` findings the fresh pass did not already cover. Go guardrails stay thin: exact duplicate elimination (no NLP matching), deterministic location resolution (exact inline, conservative code-anchor relocation, verified summary-only fallback), a fail-closed verdict on unknown severity (`quality.go`), and idempotent publication. Graceful degradation distinguishes `recheck_state` (`not_needed`/`completed`/`history_unavailable`/`reconciliation_unavailable`); independently rediscovered dismissed findings get a transparency note and are never suppressed.
- Migration `006_review_attempt_effective_model_idx.up.sql` adds non-destructive expression indexes on `review_attempts` matching `EffectiveModel()` (`ResolvedModel`, falling back to `Model`). `calibrationRate` filters out cancellations, supersessions, shutdowns, and provider errors via closed `timeout_category` labels.
- Offline evaluation lives in `api/cmd/reviewscore` (`evaluate`, `compare`, `report`, `replay --dry-run`, `backtest`, plus backward-compatible positional `labels.json < attempts.json`). See `docs/plan/REVIEW_EVALUATION.md`.
- The Crush model is configurable via `CRUSH_MODEL` (optional; defaults to the model in the user's Crush config) and passed with `--model`; `jobModel`/`jobTimeout`/`attemptTimeout` select per-type overrides for `respond`/`gate` jobs.
- Publication uses the repo's `auto_approve` and `block_on_severity` policies. The review body is composed as prose + structural tail and refit whenever its composition changes (e.g. inline findings falling back into the summary on a 422 invalid-location rejection), so verified findings and protocol markers never get clipped by GitHub's size cap. Publication is idempotent: a hidden per-delivery marker is checked before writing and reconciled after uncertain outcomes, so a retried job never double-posts.
- Issue analysis uses `prompts/issue.md`; PR review uses `prompts/review.md`; oversize split proposals use `prompts/split.md`; the mention router uses `prompts/respond.md`; size triage uses `prompts/gate.md`.
- The size gate runs at enqueue time in `WebhookUsecase.applySizeGate` (`internal/usecase/webhook.go`), so the verdict isn't delayed by queue wait. Effort estimate: `(added + deleted lines) / rate`; `changed_files > MAX_CHANGED_FILES` counts as oversize too. `pull_request`/review payloads carry the counters for free; the issue_comment path reuses its `GetPR` call; a `GetPR` fallback covers payloads missing stats. Payload counters can't see paths, so a counter-based oversize *nomination* is re-measured once via `GetPR` — generated files (`isGeneratedPath` markers: `*.lock*`, `*.gen.*`, `*.pb.*`, `generated/`, `__generated__/`, lock/sum files, minified assets, …) and `ignored_paths` are excluded — before the job is typed `split`/`gate`. Truncated payloads skip the fetch (the capped list can't rescue); a failed fetch keeps the counter verdict and process-time `refinedEstimate` still demotes a false nomination.
  - Intent is classified **before** the size check — explicit review/acceptance keywords are honored even when the fresh estimate is under budget.
  - The rate **self-calibrates per-repo first**: `calibratedLinesPerMinute` takes the median lines-per-minute of the last 30 completed review jobs for the repo from `JobTracker` (falling back to global samples), preferring the final attempt's `AttemptSeconds` over queue-plus-backoff `DurationSeconds`, clamped to [30,400]. Fewer than 5 samples → `PR_LINES_PER_MINUTE` fallback. Split/issue/gate/respond/failed jobs don't calibrate. `Process` writes the refined (generated-excluded) count back via `Tracker.Annotate` (`RefinedLines` — `Job.SizeLines` stays the enqueue base) so payload-counter inflation can't distort the rate; refinement is skipped for truncated file lists.
  - `Review.SizeLines`/`SizeEstMinutes` record the enqueue-time estimate on the job. Oversize jobs enqueue as `Type: "split"` — or `Type: "gate"` under `SIZE_GATE_MODE=agent`, which triages inline (verdict `review` continues into the normal path; `split`/malformed/failed → `processOversize`; the tracker/dedup slot are updated via `Annotate`/`UpdateJob` so a transitioned job no longer looks like a gate). `Process` re-verifies split jobs with per-file data (`refinedEstimate` rescales enqueue est × refined/raw lines, with generated files detected by path heuristics plus `.gitattributes` `linguist-generated`/`linguist-vendored` markers): still oversize → `processOversize` (`prompts/split.md`, posted as a comment, status `split_suggested`); under budget → demoted to review — **unless** `HasExplicitIntent()` (Origin `dispatched`/`accepted`): explicit intent is never demoted.
  - `Review.Origin` (`auto` < `mention_keyword` < `dispatched` < `accepted`) drives dedup supersession: a job may replace a same-key job when its origin rank is higher, or equal rank with a *different* type (human redirect) — equal-rank same-type is a duplicate and drops, and equal delivery IDs are redeliveries and always drop. A dispatched review/split supersedes a running `gate` job for the same SHA.
  - Trigger comments with review keywords (`anyway`, `full review`, `rereview`, `re-review`, `review again`, `recheck`, `check again`, …) keep the job a normal review.
  - Trigger comments with acceptance keywords (`create issues`, `break it down`, `split it`, `go ahead`, …) set `SplitCreate` on the split job **only when an outstanding proposal exists** (a completed `split` job without `SplitCreate` for the PR) — letting Crush emit a `create_issues` JSON block handled exactly like the issue-analysis flow. `createIssues` re-checks `mayCreateIssues` itself, so no caller path can bypass the authorization.
  - `respond` jobs use keys `respond/owner/repo/number/triggerID` outside the review keyspace: they never cancel a running review, an edited comment (same trigger ID, different delivery) supersedes the in-flight respond job, a redelivery (same delivery ID) drops, an edit whose key already completed drops, and they record their declared actions on `JobRecord.Actions` via `Tracker.Annotate`. Workers re-check `ctx.Err()` after `runCrush` before posting replies or executing actions, so a superseded job can't still act.

## Admin console

- `admin/` is the web console SPA: Vite 8 + Solid 2 + Tailwind 4 + Bun, mirroring story's structure. Shared components live in `admin/src/components/` (copied from story/ui — Table, Input, Select, Button, Chip, Alert, etc.). Verify with `cd admin && bun run lint && bun run typecheck && bun run test && bun run build`.
- Console API: `api/internal/handler/admin.go` under `/admin/api/*` — tokenized first PIN setup (`MASTER_ADMIN_EMAIL` plus `ADMIN_BOOTSTRAP_TOKEN`, or `ADMIN_TOKEN` fallback, bootstraps the master; invites use one-time setup tokens), members invite/remove, projects add (bare clone) /remove, policy toggles/model override/retry clone, jobs query, activity feed. Migrations `007_admin_members`, `008_admin_email_lower`, and `010_projects_and_agent_runs`.
- Production: `elyoraa-admin` nginx container (image `ghcr.io/andikapradanaarif/elyoraa-admin:<sha>`) binds `127.0.0.1:8091`, proxies `/admin/api/` to the `elyoraa` container's unpublished internal `ADMIN_PORT` (default `8081`) over the external `elyoraa-net`; host nginx exposes it at `elyoraa-admin.lumavi.id`.

## Architecture

The codebase is organized in a Valo-style layered architecture:

- `cmd/server` — Main server entrypoint.
- `cmd/migrate` — Manual migration command.
- `migration` — Versioned PostgreSQL migrations, imported by both commands.
- `internal/handler` — HTTP handlers (webhook, health, metrics).
- `internal/usecase` — Business use cases (`WebhookUsecase`, `ReviewUsecase`).
- `internal/repository` — PostgreSQL pool and the `WebhookStore` interface.
- `internal/repository/queue` — Queue backend implementations.
- `internal/repository/cache` — Git bare-clone and worktree cache.
- `internal/domain` — Shared domain types (`Review`, `WebhookEvent`).
- `internal/service/github`, `internal/dedup`, `internal/metrics`, `internal/middleware`, `internal/startup`, `internal/config` stay as supporting packages.
