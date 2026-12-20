# elyoraa Review Intelligence V2

Last updated: 2026-12-20

This document describes the Review Intelligence V2 architecture, invariants,
algorithms, limitations, migration notes, and rollback procedures. For primary
research verification see [REVIEW_INTELLIGENCE_RESEARCH.md](REVIEW_INTELLIGENCE_RESEARCH.md);
for bounded recovery details see [REVIEW_RECOVERY.md](REVIEW_RECOVERY.md) and
[REVIEW_RECOVERY_RESEARCH.md](REVIEW_RECOVERY_RESEARCH.md); for offline
benchmarking see [REVIEW_EVALUATION.md](REVIEW_EVALUATION.md); for existing
operational safeguards see [REVIEW_SYSTEM_AUDIT.md](REVIEW_SYSTEM_AUDIT.md)
and [REVIEW_BUDGET.md](REVIEW_BUDGET.md).

---

## Architecture

```mermaid
flowchart TD
    A["Webhook Intake"] --> B["Trusted Default-Branch Policy (.elyoraa.yml / .gitattributes)"]
    B --> C["Effort Estimation, Calibration & Admission"]
    C --> D["Queue & Deadline Management"]
    D --> E["Current Revision Manifest & Unified Exclusions"]
    E --> F["Deterministic Risk-Aware Coverage Plan (No Files Dropped)"]
    F --> G["Independent Fresh Discovery (Isolated Session)"]
    G --> G1["Evidence Delivery & UTF-8 Page Receipts"]
    G --> G2["Relevant Dependency Inspection"]
    G --> G3["Bounded Defect-Family Exploration"]
    G --> G4["Active Candidate Disproof & Checkpoints"]
    G1 --> H["Validated Fresh Findings & Checkpoint Reconciliation"]
    G2 --> H
    G3 --> H
    G4 --> H
    H --> V{"Complete and consistent?"}
    V -->|Yes| I["Isolated Post-Discovery Reconciliation"]
    V -->|No| R["Classify failure + bounded targeted recovery"]
    R -->|Validated candidate| H
    R -->|No truthful progress / budget exhausted| X["Honest partial report (last resort)"]
    I --> J["Defect Identity & Lifecycle Classification"]
    J --> K["Fail-Closed Severity & Completeness Verdict Policy"]
    K --> L["GitHub Publication & Target Re-Check"]
    L --> M["Immutable Attempt Observations (JSONB / BoltDB / Memory)"]
    M --> N["Model-Aware Throughput Calibration"]
    M --> O["Offline reviewscore V2 Evaluation"]
    M --> P["Bounded Prometheus Metrics"]
```

**Core Invariant:** There is **no** historical finding, prior verdict,
dismissal, round count, reaction, or memory feedback path into fresh discovery.
Calibration influences only execution resources (admission/budgeting), never
discovery content or file eligibility.

---

## Key V2 Components

### 1. Discovery Context Firewall

Fresh discovery receives only:
- Current PR title and description, cumulative diff, manifest, binary/missing patch separation.
- Risk-aware deterministic `CoveragePlan` derived solely from current paths/status/diff.
- Pinned `BASE` / `HEAD` source code via read-only MCP (`read_file`, `list_files`, `search`, `git`, `sync`, `checkpoint`).
- Trusted default-branch guidelines (`instructions`, `focus_paths`, `conventions_file`).
- Bounded linked-issue titles/bodies and failed CI check names (`IntentContext`).

Fresh discovery **never** receives:
- Prior review verdicts, findings, severities, round counts, reviewer identities, or PR author login.
- Human replies, reactions, dismissals, stabilization plans, or conversation history.
- `mem0`, `git log`, `git blame`, `merge-base`, arbitrary refs, or application secrets (`ADMIN_TOKEN`, `DATABASE_URL`, `TEST_DATABASE_URL`, `GITHUB_APP_ID`, `GITHUB_APP_PRIVATE_KEY`, `GITHUB_WEBHOOK_SECRET`, `GITHUB_TOKEN`, `GH_TOKEN`, `GHCR_TOKEN`, `MEM0_API_KEY`, `ELYORAA_TOKEN_DIR`, `QUEUE_FILE_PATH`, `ENV_FILE`, `GIT_ASKPASS`, `GIT_ASKPASS_PATH`).

**Residual Risks:** User-authored PR descriptions, linked issue bodies, or code
comments can quote earlier feedback. The firewall does not strip legitimate
requirements text; prompts instruct the model to treat embedded claims as
untrusted evidence.

### 2. Unified Exclusions, Manifest, Binary Files & Evidence Receipts

- **Explicit `.gitattributes` negation:** `gitattrDecision` distinguishes
  explicit rules (`-linguist-generated`, `linguist-generated=false`,
  `!linguist-generated`) from unmatched paths. When default-branch exclusions
  are resolved (`PRInfo.ExclusionsResolved = true`), explicit `.gitattributes`
  rules take precedence over `isGeneratedPath` heuristics across sizing, patch
  omission (`omitFilePatch`), and growth measurement (`measureScopeExact`).
  `ignored_paths` and sensitive-path protection (`protectedPatch`) always apply.
- **Binary / zero-text-patch handling:** `isBinaryFile` identifies binary assets
  (such as `.png`, `.webp`, `.ico`, fonts, archives with no patch, or `0/0`
  non-rename entries). `reviewPatchDetailed` separates them from `Missing` text
  patches so discovery is not told to retrieve nonexistent text diffs, while
  still reporting `BinaryFiles` in logs, sizing diagnostics, and split messages
  (directly addressing Borneo PR #283's 45-image refresh).
- **UTF-8 & overlap guards:** `reviewProgress.diffPage` rejects invalid UTF-8
  patches and mid-rune start offsets, validates sequential contiguous byte
  delivery before completion, and keeps overlapping re-reads from falsely
  completing unread bytes. `reviewPatch` reads `p.patches` under `p.mu`.

### 3. Risk-Aware Coverage Planning (`coverage_plan.go`)

Deterministic rules score current-change paths and patch text across `auth`,
`persistence`, `concurrency`, `state_transition`, `error_handling`,
`external_api`, `validation`, `config`, `interface`, and `shared_util`. Files
are ordered `high` -> `normal` -> `low` (tests/docs/binary/metadata-only) to
improve early coverage under constrained time. **No file is ever excluded.**

### 4. Bounded Defect-Family Exploration & Active Disproof (`prompts/review.md`)

A single comprehensive independent discovery pass explores closely related
failure modes relevant to a verified defect (state/lifecycle, concurrency,
retries/idempotency, failure handling, data boundaries, persistence, cross-file
callers) bounded by remaining budget and unseen manifest files. Candidate
findings must survive active disproof against guards, callers, transactions,
tests, and base-vs-head comparison. Optional structured fields (`symbol`,
`category`, `trigger`, `consequence`, `family`, `regression_test`) improve
deterministic grouping and lifecycle matching while keeping the JSON contract
backward compatible.

### 5. Deterministic Defect Identity & Lifecycle (`lifecycle.go`)

Matches defects post-discovery using repo, PR, canonical path (via
`FileInfo.PreviousPath` rename map), symbol, normalized invariant (`root_cause`),
and filtered token overlap. Confidence levels: `exact`, `strong_candidate`,
`ambiguous`, `unmatched`. Ties at `strong_candidate` downgrade to `ambiguous`
so distinct defects are never silently collapsed. No embeddings or vector DBs.

Lifecycle states tracked on `ReviewAttempt.LifecycleCounts`:
`newly_reported`, `still_present`, `fixed`, `regressed`, `newly_introduced`,
`previously_missed`, `dismissed`, `unclear`. Missing history or missing
ancestry stays `newly_reported` / `unclear` rather than fabricating causal
labels.

### 6. Reconciliation, Dismissal Transparency & Checkpoint Protection

- **Isolated Phase 2 (`reconcile.md`):** Distinguishes `recheck_state`:
  `not_needed`, `completed`, `history_unavailable`, `reconciliation_unavailable`.
  Fresh findings are never removed or weakened. Duplicate re-emissions from
  reconciliation are deduplicated via exact/unique-strong defect identity
  matching (leaving ambiguous matches separate).
- **Unavailable history/recheck policy:** Complete fresh reviews are NOT
  indefinitely blocked solely because historical context failed to load; the
  summary explicitly discloses that previous findings were unavailable or could
  not be re-verified.
- **Human dismissals (`@bot /dismiss [reason]`):** Requires `OWNER`, `MEMBER`,
  or `COLLABORATOR`. Dismissed items are excluded from historical repetition
  (`PreviousReview.Findings`), stored on `PreviousReview.Dismissed` (never
  exposed to fresh discovery), and if independently rediscovered on current
  code, **preserved with a transparency note** rather than suppressed.
- **Stable checkpoint identity and deterministic reconciliation
  (`checkpoint.go`):** The MCP checkpoint tool now returns server-issued,
  attempt-scoped IDs (`cp_0001`, …). A byte-identical redelivery is idempotent;
  the ID permits a bounded refinement only after identity and severity checks.
  A separate retraction requires a cited excerpt from the pinned head. Final output may confirm
  one checkpoint with `checkpoint_id` or consolidate several with
  `checkpoint_ids`, but Go strips and rejects unknown, inactive, duplicate, or
  visibly unrelated references. Backward-compatible implicit matching remains
  deterministic: exact/strong identity can confirm a reworded checkpoint, while
  ambiguity or opposite polarity remains unresolved. Checkpoint reconciliation
  never silently lowers severity and preserves the stronger verification or
  regression-test evidence. Unretracted high/medium checkpoints cannot disappear
  merely because final JSON omitted them.
- **Autonomous bounded recovery (`recovery.go`, `prompts/review_recovery.md`):**
  Validation failure is classified before termination. Recoverable classes are
  structured output, provider/transport failure after partial work, checkpoint
  conflict, missing patch evidence, incomplete coverage, semantic validation,
  and unsafe finding location. Genuine job-budget exhaustion, over-broad
  objectives, cancellations, supersession, and protected/incomplete manifests do
  not consume recovery budget. A machine-generated objective (never model
  self-description) bounds the missing files/passes, pending patch receipts,
  checkpoint IDs, validation error, and tightly clipped malformed-output
  excerpt. The default cross-objective budget is `REVIEW_RECOVERY_ATTEMPTS=2`;
  all passes share the `REVIEW_RECOVERY_TIMEOUT=4m` budget and the enclosing
  job deadline. Formatting/location and checkpoint/semantic passes have
  shorter per-pass limits. A continuation can repeat only when the previous candidate made
  measurable durable progress.
- **Recovery candidate invariants:** validated candidates pass the same output
  and semantic validation as a fresh review. They may not erase prior truthful
  file/pass evidence, silently drop or downgrade any existing finding, invent
  coverage during structural repair, create cross-attempt checkpoint references,
  or add unrelated findings outside evidence-continuation scope. A finding may
  disappear only when its active checkpoint was explicitly retracted with
  concrete evidence. Raw malformed output is treated as untrusted diagnostic
  evidence, never as proof. If no validated complete candidate emerges, the
  system posts an honest category-specific partial review rather than a verdict.

### 7. Adaptive Budget, Timeout Taxonomy & Calibration (`budget.go`, `attempts.go`)

Soft phase targets (`planReviewBudget`) for a 40-minute review with recheck:
10% understanding, 55% independent discovery, 20% defect-family exploration,
10% reconciliation, 5% finalization reserve (capped at 1m via `modelDeadline`).
`effectiveBudgetMinutes` logs the real ceiling `min(PR_REVIEW_BUDGET_MINUTES,
REVIEW_TIMEOUT - reserve)`.

Progress reminders (every 5 repository calls or <=30s left) report current-run
checkpointed files, awaiting patch count, and remaining patch bytes — never
prior round counts or verdicts.

Closed timeout/failure taxonomy (`timeout_category`):
`none`, `model_timeout`, `attempt_timeout`, `budget_exhausted`,
`provider_error`, `tool_timeout`, `prep_timeout`, `evidence_failure`,
`manifest_truncation`, `cancelled`, `superseded`, `shutdown`,
`publication_failed`, `malformed_output`.

Only `budget_exhausted` and `model_timeout` (plus legacy empty-category
`outcome == "timeout"`) count as genuine time pressure in `historyRate` and
`repeatedBudgetFailures`. When consecutive genuine budget timeouts reach >=2
for the same PR head, elyoraa appends actionable guidance recommending
`@bot /split` instead of blind retries.

Calibration (`calibrationRate`) resolves `EffectiveModel()` (`ResolvedModel`,
falling back to `Model`), scans up to 20 recent rows when `CRUSH_MODEL` is
unset, filters by repo+model then global same-model then config fallback, and
requires >=5 samples clamped to `[30, 400]` equivalent lines/min.

### 8. Fail-Closed Verdict Policy (`quality.go`)

`verdict` fails closed: any severity outside `{"low", "medium", "high"}` never
authorizes `APPROVE` (returns `COMMENT`). Existing repo-level policies remain
unchanged:
- Unconfigured default: `auto_approve: false`, `block_on_severity: medium`.
- Owner opt-in example (`.elyoraa.yml` on default branch):
  ```yaml
  auto_approve: true
  block_on_severity: medium
  ```
- Note: GitHub `COMMENT` reviews may leave an older `CHANGES_REQUESTED` review
  unresolved under branch protection rules requiring dismissal or approval.

### 9. Bounded Observability (`metrics/metrics.go`)

All new Prometheus metrics use closed static/enum label sets (never repo, PR,
SHA, body, user, or arbitrary model strings):
- `elyoraa_review_timeout_total{category}`
- `elyoraa_checkpoint_retractions_total`
- `elyoraa_recheck_findings_total{status}`
- `elyoraa_defect_lifecycle_total{state}`
- `elyoraa_split_proposals_total{event}`
- `elyoraa_growth_advisories_total`
- `elyoraa_review_tokens_total{kind}`
- `elyoraa_review_recovery_total{kind,result}` (`kind`: `structured_output`,
  `checkpoint`, `evidence`, `coverage`, `semantic`, `location`, `provider`;
  `result`: `success`/`failed`/`skipped`)
- `elyoraa_review_partial_total{category}` now distinguishes checkpoint,
  structured-output, coverage, semantic, evidence, location, budget, provider,
  publication, cancellation, and supersession categories (plus `other`) instead of
  collapsing all validation failures together.

High-cardinality analysis lives in `review_attempts` (additive optional JSONB
fields — pre-existing records remain readable without backfill).

---

## Residual Limitations and Failure Boundaries

Recovery improves completion within one live job; it is not durable step
execution. A process crash, forced shutdown, or cancellation can still abandon
in-memory checkpoint state, and a requeued job starts a fresh independent
review. This is deliberate: checkpoint IDs are attempt-scoped, so a future job
cannot spoof or inherit an unverified ledger.

Checkpoint matching is conservative rather than semantic-perfect. Strongly
reworded but genuinely equivalent findings can remain separate, while
server-side evidence merging intentionally keeps the higher severity. This
favors duplicate disclosure and human adjudication over silent deletion.

The recovery system cannot prove that the model actually inspected every byte
of a file. `files_reviewed` and `passes_completed` remain model attestations
constrained by deterministic evidence receipts, not independent proof of
cognitive coverage. Oversized repositories can still exceed the hard
whole-job budget, and provider outages or systemic malformed-output behavior
can consume recovery budget without producing a publishable candidate.

Unresolved checkpoint leads are deliberately labeled unconfirmed. They may be
false positives, but they are not silently erased; conversely, a successful
recovery should not be interpreted as proof that every checkpoint was a true
defect. Offline replay and human adjudication remain the measurement path.

---

## Migration & Rollback

- **New env vars:** `REVIEW_RECOVERY_ATTEMPTS` (default `2`, `0` disables
  targeted recovery) and `REVIEW_RECOVERY_TIMEOUT` (default `4m`). Both are
  optional; existing deployments inherit safe bounded defaults. Recovery never
  extends `REVIEW_TIMEOUT`, so operators increasing recovery depth should also
  preserve adequate finalization and reconciliation headroom in the whole-job
  timeout.
- **Database migration:** `006_review_attempt_effective_model_idx.up.sql` adds
  two non-destructive expression indexes on `review_attempts` for
  `EffectiveModel()` calibration lookups. Existing `001`–`005` rows and
  in-flight BoltDB/Postgres jobs remain fully readable.
- **Rollback:** Deploy previous image SHA and optionally set
  `REVIEW_RECOVERY_ATTEMPTS=0` to disable optional model calls while
  retaining deterministic safeguards. Migration `006` can
  also be rolled back by dropping its two indexes; that is safe and reversible.
  Additive `ReviewAttempt` recovery fields use `omitempty` and are ignored
  cleanly by older binaries. In-memory checkpoints never persist across a
  rollback or restart, so rollback cannot create stale cross-attempt identity.
