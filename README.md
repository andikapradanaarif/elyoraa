# elyoraa

Self-hosted GitHub App that reviews pull requests — and triages issues and
bot mentions — with an AI agent running behind a hard tool boundary.

elyoraa receives GitHub webhooks, fans work out to a durable job queue, and
drives the [Crush CLI](https://github.com/andikapradanaarif/crush) (a fork of
[charmbracelet/crush](https://github.com/charmbracelet/crush)) as the review
agent. The agent never gets a shell, write access, or credentials: every
repository operation goes through a small set of read-only MCP tools
implemented — and enforced — in Go.

## What it does

- **Automatic PR reviews** on `opened`, `reopened`, and `ready_for_review`.
  Posts a neutral review by default and requests changes for high or medium findings.
  A verdict requires all six checks and every listed file on a complete manifest.
- **Independent re-review.** Both PR review sessions exclude mem0. Only after
  it finishes does a separate session recheck previous findings.
- **Bounded recovery, then honest partials.** Long reviews can save findings
  and coverage through server-identified in-memory checkpoints. Recoverable
  validation, evidence, checkpoint, and location failures receive narrowly
  scoped continuation passes inside the existing job deadline. Only when
  recovery is unsafe or exhausted does the bot post progress as a PR comment
  without a verdict. The job stays failed and retryable. See the
  [recovery architecture](docs/plan/REVIEW_RECOVERY.md),
  [review budget notes](docs/plan/REVIEW_BUDGET.md),
  [Review Intelligence V2](docs/plan/REVIEW_INTELLIGENCE_V2.md),
  [recovery research](docs/plan/REVIEW_RECOVERY_RESEARCH.md), and
  [offline evaluation (`reviewscore` V2)](docs/plan/REVIEW_EVALUATION.md).
- **Size gate.** The [early effort estimate](#before-the-model-runs)
  combines file spread, patch structure and historical review speed.
  It excludes generated files and repo-configured `ignored_paths`.
- **Issue analysis.** `@elyoraa` on an issue summarizes it, suggests
  approaches, and proposes a work breakdown when the scope is too big — a
  human acceptance turns the proposal into real GitHub issues with labels.
- **Mention routing.** `MENTION_ROUTER=keywords` (default) is deterministic;
  `=agent` runs a `respond` job that reads the merged discussion and
  declares bounded actions (`request_review`, `request_split`,
  `request_issue_analysis`, `create_issues`, or reply-only). Slash commands
  (`/review`, `/split`, `/accept`) bypass the router entirely.
- **Status updates.** Enable GitHub Check Runs for PR status while keeping
  automatic reviews quiet. Explicit human mentions receive an immediate `👀`
  reaction (or bounded comment fallback) after durable queue admission, plus
  concise feedback on duplicate, rate-limited, capped, draft, closed, or
  queue-full outcomes. See
  [mention UX and publication reliability](docs/plan/MENTION_AND_PUBLICATION_RELIABILITY.md).
- **Per-repo policy.** `.elyoraa.yml` on a repo's *default branch* controls
  enable/disable, budget, ignored paths, router mode, size-gate mode, and a
  skip label — a PR can't change its own policy.
- **Operational guardrails.** Per-author/repo mention rate limits, daily
  per-repo job caps, a global pause switch (`ELYORAA_PAUSED`), an
  `elyoraa:skip` opt-out label, and job dedup.

## How Elyoraa reviews a pull request

Every review starts with an independent assessment of the full change.
The server fetches review history while Crush works. Only the subsequent
[recheck](docs/plan/REVIEW_BUDGET.md#incremental-reviews) receives previous
findings and the recent diff. A clean fix needs just one discovery session.
Use `@elyoraa /review` to bypass size routing.

For example, suppose the first review found a missing permission check.
A later push fixes it but introduces a retry that writes the same record
twice. The fresh reviewer gets the opportunity to find the duplicate write
without receiving the earlier finding.

### Before the model runs

With `PR_SIZE_GATE=true`, the webhook first checks whether the change could
exceed the review budget. It uses GitHub's counters and allows up to 40
extra equivalent lines per file. A small PR that fits even at that upper
bound can skip the extra GitHub lookup. Near or above the limit, Elyoraa
uses the file list and available patches. If that lookup fails near the
boundary, the nomination is provisional. The worker recalculates the
estimate before running triage or drafting a split.

At the default starting rate of 100 equivalent lines per minute and a
15-minute budget, these examples give different decisions.

| Change | Raw churn | Estimated minutes | Default route |
| --- | ---: | ---: | --- |
| One contiguous code change | 80 | 1 | Review |
| 40 distinct two-line changes in separate source files | 80 | 16 | Split proposal |
| The same two-line replacement with identical patches in 40 files | 80 | 9 | Review |
| Plain Markdown with a supplied patch | 1,800 | 6 | Review |
| One contiguous source change | 1,800 | 18 | Split proposal |

These estimates guide routing. Actual durations vary. A five-line locking
change can still take longer than a large mechanical edit. The reviewer
checks high-impact paths first regardless of size. See the
[estimation rules](docs/plan/REVIEW_BUDGET.md#early-effort-estimate) for
the assumptions and limitations.

The default `SIZE_GATE_MODE=deterministic` spends no model tokens on
classification. Set `SIZE_GATE_MODE=agent` to let a separate Crush pass
inspect borderline changes above budget through three times the budget.
Truncated file lists and larger estimates go straight to a split proposal.
**A split proposal itself uses Crush.** An explicit `/review` bypasses the
effort estimate. If a review request (including a re-review) reaches the
worker with a truncated file list, Elyoraa stops before starting the review
model, explains the file limit and offers `@elyoraa /split`. A complete list
at exactly the limit is allowed. Partial reviews and review timeouts also
offer the split command. For stacked PRs, Elyoraa can suggest an open
parent PR and show the smaller file count. It leaves the actual base alone.
The worker can fetch up to `max(300, MAX_CHANGED_FILES)` raw files.
Generated and ignored paths stay in the audit but do not count against
`MAX_CHANGED_FILES`. A missing page still prevents a verdict.

A split proposal contains a saved list of issues. A collaborator can use
`@elyoraa /accept` to create the saved items for the current head and base
without another model call. A new proposal replaces the old one. Reviews
on the same commit preserve the list. Proposals from before this upgrade
need a new `/split` before acceptance. See the [system design review](docs/plan/REVIEW_SYSTEM_AUDIT.md)
for failure handling, verification and remaining risks.

### 1. Find new defects independently

The [fresh review prompt](api/prompts/review.md) gets the PR title and
description, base and head revisions, changed paths, and the patch when it
fits. If the queued head no longer matches the fetched PR, the worker skips
the stale job. Mention the bot again to review the current head.

The fresh session only gets scoped Git diffs and file content at the
pinned revisions. The server withholds author attribution, the triggering
comment, discussion and prior findings. Neither PR review phase has mem0
access. PR text and repository content can still quote earlier feedback.

The server reads root `.gitattributes` from the registered clone’s default
branch. Later rules override earlier ones separately for generated and
vendored attributes. Generated files and `ignored_paths` stay visible in
the manifest for metadata review. Their patches do not consume the prompt
budget or require retrieval. A protected file, including a rename from a
protected path, requires manual review and prevents automatic approval.

If the cumulative patch exceeds the byte budget, Elyoraa uses numbered
manifest entries to avoid repeating file paths. The reviewer must fetch
any omitted non-generated text change in full before a verdict. Go tracks
which diff pages it served in that attempt. This confirms availability
of evidence. Review depth still depends on the model.

The reviewer starts with risky changes such as permission checks, writes,
retries and shared state. It considers six questions together for each
related group of changes.

| Check | Question |
| --- | --- |
| Correctness | Which reachable input behaves differently after this change? |
| Error handling | If the second step fails, what state does the first step leave behind? |
| Security | Can an unauthorized caller reach the changed operation? |
| Concurrency | Can a retry, cancellation or concurrent request violate an invariant? |
| Compatibility | Can existing clients or persisted records still use this code? |
| Maintainability | Does duplicated or coupled logic cause a concrete inconsistency? |

The reviewer uses the supplied diff first. It inspects callers, guards,
tests and missing hunks to challenge a suspected defect. After confirming a bug, it
checks related operations for the same failure and groups related findings. Style preferences and
speculative risks should stay out of blocking comments.

### 2. Make each blocker verifiable

A useful finding names the triggering input, explains the consequence,
suggests a focused fix and gives a regression check. For example,

> **High · store.go, line 42** — A retry after a lost response inserts the
> same order twice because each attempt generates a new key. Reuse the
> request's idempotency key across attempts.
>
> **Regression check** — Submit the same request twice with the same key.
> The current path creates two rows. Expect one row and the same order ID.

This is an illustrative finding. The agent has read-only tools and cannot
execute the suggested test. Go checks for a nonempty explanation,
`root_cause`, `baseline` (prior behavior or new contract), `verification`, a recognized severity, a positive line and a changed path.
When GitHub supplies a patch, the line must exist on the head side of a
diff hunk. If the patch is unavailable, a finding on a known file can appear
in the summary without line verification. Exact duplicate comments collapse
to one. These checks cannot establish whether the claimed behavior is real.

### 3. Recheck prior findings separately

After the fresh review passes validation, a [separate session](api/prompts/reconcile.md)
checks up to 30 inline findings. The latest verdict takes priority. Up to
five older findings from recently edited files can fill remaining slots.
The recheck receives recent replies, fresh findings and a bounded fix diff
when available. It classifies each
prior issue as `fixed`, `still_present` or `unclear`. New comments from this
step must link to a supplied finding marked `still_present`. They can add
to the fresh result and cannot remove a fresh finding.

If the lookup fails, the fresh review stands. If the recheck fails, known
prior findings become `unclear`. This alone does not prevent approval after
the independent review. A finding marked still present with no current
comments prevents a clean verdict.

After validation, findings in the same file with identical root cause text
share one comment. Each trigger, location and regression check remains visible.
If the same file receives findings on three consecutive rejected revisions,
the recheck can suggest one parameterized test. After five consecutive
rejected revisions, the summary also recommends reassessing the design and
keeping independent work separate. These suggestions are advisory. The bot
uses up to ten previous verdicts, counts each commit once and stops at an
approval. Missing history may shorten the streak. Discovery receives no
review history and these checks add no extra model session.

### Detect PR growth

Elyoraa saves changed-line totals in a hidden footer on the first complete
bot review. A review triggered by the opening event supplies the opening
size. Otherwise the comparison starts at the first reviewed revision.
For older PRs without a footer, Elyoraa estimates that revision from a
local Git diff against its merge base with the current target. Missing
commits, incomplete manifests and invalid baselines suppress the warning.

After two consecutive rejected revisions, the summary flags growth when
both total changed lines and lines outside recognized test paths have at
least doubled, with at least 100 additional lines outside tests. Counts
include additions and deletions and exclude generated and ignored files.
Test detection uses path conventions such as `__tests__/`, `tests/`,
`*_test.go` and `*.spec.ts`. The warning measures size only. It cannot
change coverage, trigger a split or affect approval.

### 4. Publish a verdict or preserve progress

Elyoraa checks the PR again before publishing. If its head, base, title or
description changed, or it became draft or closed, the bot skips the verdict.
A failed metadata check fails the job. Reviews target the exact reviewed SHA.

| Result | What appears on GitHub |
| --- | --- |
| Complete review with no blockers | COMMENT by default. APPROVE only when enabled by repository policy. |
| Complete review with blockers | Request changes with actionable findings |
| Incomplete coverage, failed finding checks or unresolved checkpoint blockers after bounded recovery | Partial PR comment with no verdict |
| Interrupted run with checkpointed work | Targeted continuation when safe; otherwise partial PR comment with saved findings and coverage |
| Failed run without usable output or a checkpoint | Failure status after applicable retries |

Example `.elyoraa.yml` on the default branch

```yaml
auto_approve: false
block_on_severity: medium
instructions: "Verify that billing writes hold the tenant lock."
focus_paths: ["internal/billing/**"]
conventions_file: docs/invariants.md
```

The blocking threshold can be `low`, `medium` or `high`. A neutral verdict
preserves inline findings below the threshold. Repositories should plan
for human handling of any outstanding change requests. Discovery receives
up to 8 KiB of repository guidance, at most two issue descriptions linked
with closing keywords such as `Fixes #123`, and failed check names when
Checks are enabled. It receives no issue discussion. These inputs can
contain misleading text.

A collaborator can reply exactly `@elyoraa /dismiss` to a bot finding.
While the reply remains visible in the bounded history window, the
recheck omits that finding. Discovery can independently report the same
defect. A checkpoint retraction must identify the server-issued checkpoint
and provide concrete code evidence in its disproof rationale.

A complete review requires a full file manifest, all listed paths, all six
checks, a summary and the high-impact check. Coverage is self-reported.
Partial jobs remain failed and retryable. They do not replace the last formal
review. Repeated time pressure can lower the estimated review rate. Re-mention the bot for a fresh
run or split the PR if the same review repeatedly runs out of time.

`PR_REVIEW_BUDGET_MINUTES` estimates whether the PR fits a review.
`REVIEW_TIMEOUT` limits elapsed time for the job. Neither counts tokens.
The worker reserves 10% of remaining time, up to one minute, for publishing.
Prior lookup and rechecking share at most 20% of the job timeout, capped
at three minutes within the time still available to the model. With a
30-minute job and negligible setup, model work can use up to 29 minutes.
If the fresh pass uses 28 minutes, the recheck has about one minute left.

Long runs can call `mcp__elyoraa__checkpoint` to save assessed paths and
up to 30 findings in memory. The server returns attempt-scoped checkpoint
IDs; final findings can confirm or consolidate those records explicitly.
Validation-incomplete reviews can use bounded targeted recovery for missing
evidence, checkpoint conflicts, formatting, semantics or finding locations.
Updates preserve existing findings and evidence obligations. Complete formal
reviews pass a final validation and current-revision check before publication.
`REVIEW_RECOVERY_ATTEMPTS=0` disables optional model calls while retaining
these safeguards.
See [recovery architecture](docs/plan/REVIEW_RECOVERY.md) and
[budget and retry details](docs/plan/REVIEW_BUDGET.md).

**Custom prompts** should follow the bundled JSON examples. Include
`root_cause`, `baseline` and `verification` on each blocking comment and `high_severity_sweep` on every
complete review. Return prior statuses in the supplied order with their
original paths and lines. Each additional comment needs the zero-based
`prior_index` from the recheck prompt.

## Research and quality measurement

| Research | How it informs this reviewer |
| --- | --- |
| [ContextCRBench, Hu et al.](https://arxiv.org/abs/2511.07017) | In fine-grained review tasks, textual context helped more than code context alone. Keep PR intent alongside the diff and retrieve supporting code selectively. |
| [Anchoring Bias in LLM-as-a-Judge Systems, Kapetanovic et al.](https://arxiv.org/abs/2608.25869) | Prior scores influenced model judgments. This motivates hiding earlier verdicts during discovery. The study evaluated judging tasks, so the benefit for PR review needs separate measurement. |
| [CR-Bench-v2, Pereira et al.](https://arxiv.org/abs/2611.02566) | The benchmark separates known-defect detection from comment usefulness. Track both so that generating more comments cannot by itself count as improvement. |

These studies motivate the design. The time limits and checkpoint cadence
are engineering choices. No production accuracy or token savings have been
established for Elyoraa.

To compare versions, replay the same pinned PRs with the same model and
budget. Include clean changes, known regressions, and second revisions
where an old defect was fixed and an unrelated defect was introduced.
Have reviewers who do not know which version produced each result match
findings by failure mechanism. Count each root cause once.

- **Detection** — known defects found divided by known defects. Report newly
  introduced defects on second reviews separately.
- **Precision** — confirmed defects divided by reported defects. Separately
  count suggestions a maintainer could act on and stale findings repeated.
- **Verdict safety** — count buggy PRs approved and clean PRs blocked.
  Report incomplete runs separately so abstaining cannot inflate accuracy.
- **Cost** — compare provider tokens per confirmed defect, elapsed time and
  runs ending without useful output. Include retries and rechecks.

Run the automated checks from `api/` with `go test ./...`. They exercise
coverage, location checks, checkpoint identity/reconciliation, and bounded recovery. Measuring
model accuracy requires labeled PRs and actual model runs.

## Architecture

```
GitHub webhook
   │  (HMAC verify, dedup, rate limit, size gate, .elyoraa.yml policy)
   ▼
Job queue ─────────────── memory │ BoltDB file │ Postgres (multi-replica)
   │
   ▼
Worker ──► bare clone fetch (installation token, GIT_ASKPASS)
   │       worktree for the PR head
   ▼
Per-job trusted dir: generated crush.json
   │   • all native Crush tools disabled
   │   • PreToolUse hook limits tools by phase. PR review and recheck exclude mem0.
   ▼
crush run --quiet (prompt on stdin, stdout = agent text only)
   │
   ▼
Loopback MCP server (per-run bearer token):
   read_file · list_files · search · git (read-only argv) · sync
   checkpoint (fresh review only, in memory)
   │
   ▼
Review posted via the GitHub App (output passes redactSecrets)
```

Layered Go layout: `handler > usecase > repository`. See
[`api/README.md`](api/README.md) for the implementation details and
[`docs/plan/`](docs/plan/) for the design notes.

## Security model

- **No shell, no writes, no network for the agent.** Native Crush tools are
  disabled and a `PreToolUse` hook denies anything that isn't an elyoraa
  repository tool, the fresh review checkpoint, or mem0 outside PR review and recheck.
- **Read-only tools, enforced in Go.** The `git` tool takes argv (no shell)
  with a command/flag allowlist; file reads are rooted at the worktree with
  symlink, `.git`, env-file, and private-key filtering; all tool output is
  bounded.
- **Tokens never reach the agent.** GitHub App installation tokens are
  minted server-side only; the `sync` tool refreshes just the job's
  registered repo. Fetches use a `GIT_ASKPASS` helper locked to
  `GIT_BASE_URL`.
- **Untrusted repos can't execute config.** Crush runs from a private,
  per-job directory — a reviewed repo's `crush.json`/`crushrc` is never
  loaded. Only the operator's trusted global config applies.
- **Action authorization in Go.** Agent-declared actions
  (`request_review`, `create_issues`, …) are validated server-side against
  the trigger's PR-author/COLLABORATOR association — the prompt can't
  escalate privileges.
- **Ops endpoints are gated.** `GET /review-attempts`, `GET /jobs*`, `POST /jobs/retry/{key}`, and
  `/metrics` require `Authorization: Bearer $ADMIN_TOKEN` (404 when unset).
  Webhook bodies are size-capped; everything written back to GitHub passes
  secret redaction.

## Quick start

### Requirements

- A **GitHub App** with pull-request and issues read/write, contents, and
  webhook permissions, plus its private key.
- The [Crush fork](https://github.com/andikapradanaarif/crush) installed as
  `crush` (or set `CRUSH_BIN`) with configured providers —
  `~/.config/crush` and `~/.local/share/crush`.
- `git`, and (optionally) Docker for deployment, Postgres for the audit
  log / HA queue.

### 1. Register repositories

By default the bare clones in `WORKSPACE_BASE` determine registration.
For replicated deployments set the same `REGISTERED_REPOS=owner/repo,owner/other`
on each replica. This replaces disk registration with an explicit list.
Workers clone missing repositories on demand using the installation token.
Intake reads default-branch policy through GitHub in this mode. Prefer
local disks. Shared volumes must support cross-host advisory file locks.

For manual registration, clone each repo you want reviewed.

```bash
git clone --bare https://github.com/{owner}/{repo}.git \
  $WORKSPACE_BASE/{owner}/{repo}.git
```

The required fetch refspecs self-repair on first use; every job refreshes
the clone (branches and PR heads) before reviewing.

### 2. Run locally

```bash
cd api
cp .env.example .env   # fill in GITHUB_APP_ID, private key path, webhook secret
make dev               # fails fast on missing git/crush/key/workspace
```

The server auto-loads `.env` (or `ENV_FILE`). `go build`, `go vet`, and
`go test` all run cleanly from `api/`.

### 3. Deploy with Docker

```bash
cd api/deploy
cp .env.example .env   # WORKSPACE_HOST_PATH, CRUSH_*_HOST_PATH, app creds
docker compose up --build
```

The image builds elyoraa **and** the pinned Crush fork (`CRUSH_REPO` /
`CRUSH_REF` build args) — no host crush binary, bubblewrap, or elevated
sandbox capabilities needed.

### 4. Push and roll out via GHCR

```bash
cd api
GHCR_TOKEN=<pat-with-write:packages> ./deploy/deploy-ghcr.sh
```

Deploys pull `ghcr.io/<owner>/elyoraa:<sha>` (or `:latest`). Set
`ELYORAA_IMAGE` to the SHA tag, then `docker compose pull &&
docker compose up -d`. Rollback = redeploy the previous SHA. A
`deploy-ghcr` GitHub Actions workflow automates this (optionally
SSH-deploys with `deploy_remote=true`).

## Configuration

All settings come from environment variables — see
[`api/.env.example`](api/.env.example) and
[`api/deploy/.env.example`](api/deploy/.env.example) for the annotated
list. Highlights:

| Variable | Default | Purpose |
|---|---|---|
| `GITHUB_APP_ID` / `GITHUB_APP_PRIVATE_KEY` / `GITHUB_WEBHOOK_SECRET` | — | Required GitHub App credentials |
| `WORKSPACE_BASE` | `/var/lib/elyoraa/workspace` | Bare-clone registry |
| `REGISTERED_REPOS` | unset | Optional comma-separated list of exact owner/repository names |
| `MAX_CONCURRENT_RESPONDS` | `1` | Additional dedicated reply workers. Zero shares the review pool. Gate jobs stay with reviews. |
| `GITHUB_CHECK_RUNS` | `false` | Grant the app Checks read/write before enabling. Completed status updates are neutral. |
| `CRUSH_BIN` / `CRUSH_MODEL` | `crush` / unset | Agent binary / model override (`RESPOND_MODEL`, `GATE_MODEL` per-type) |
| `QUEUE_BACKEND` | `memory` | `file` (BoltDB, survives restarts) or `postgres` (multi-replica) |
| `DATABASE_URL` | unset | Postgres audit log (+ `postgres` queue backend) |
| `MENTION_ROUTER` / `SIZE_GATE_MODE` | `keywords` / `deterministic` | `agent` variants use LLM routing/triage |
| `REVIEW_TIMEOUT` | `30m` | Whole-job budget (keep ≥ `PR_REVIEW_BUDGET_MINUTES`) |
| `PR_REVIEW_BUDGET_MINUTES` / `PR_LINES_PER_MINUTE` | `15` / `100` | Size-gate budget and fallback rate |
| `MENTION_RATE_LIMIT` / `MENTION_RATE_WINDOW` | `20` / `1h` | Per author and repository. PostgreSQL replicas share a window. |
| `ADMIN_TOKEN` | unset | Required for `/review-attempts`, `/jobs*` and `/metrics` |
| `ELYORAA_PAUSED` | `false` | Acknowledge-and-drop kill switch for all events |

## Operations

- `POST /webhook/gh` — GitHub webhook endpoint.
- `GET /health` returns component names and readiness flags. Failed checks
  return HTTP 503. The endpoint stays available while paused.
- `GET /jobs`, `GET /jobs/{key}`, `POST /jobs/retry/{key}` — job tracking
  and re-enqueue (admin-gated).
- `GET /review-attempts?repo=owner/repo&pr=280` — admin-only review
  history and quality counts. See [attempts and replay](docs/plan/REVIEW_SYSTEM_AUDIT.md#review-history-and-scoring)
  for human scoring, retention and issue creation safeguards.
- `GET /metrics` — Prometheus-style counters, including
  `elyoraa_review_attempts_total{outcome}` and
  `elyoraa_reactions_total` for +1/-1 reactions on bot comments.

Jobs are deduplicated by key, retried with backoff on transient Crush
failures, and reconciled at startup (`processing`/`queued` records with no
surviving queue row are failed visibly). Shutdown drains in-flight jobs up
to `SHUTDOWN_DRAIN_TIMEOUT`; with `QUEUE_BACKEND=file` or `postgres`,
killed jobs re-run on boot. With `postgres`, N replicas are safe — workers
claim via `FOR UPDATE SKIP LOCKED` with lease-based requeue.

## Project layout

```
├── api/               # the Go service (module github.com/andikapradanaarif/elyoraa)
│   ├── cmd/           # server + migrate entrypoints
│   ├── internal/      # config, handler, usecase, repository, service, queue, cache
│   ├── migration/     # versioned Postgres migrations
│   ├── prompts/       # Crush prompt templates
│   └── deploy/        # Dockerfile, compose, git-askpass, GHCR script
├── docs/plan/         # design docs (reviewer, mention router, chat deploy engine)
└── AGENTS.md          # contributor/agent notes (build, deploy, internals)
```

## License

Not yet specified — see `LICENSE` when added.
