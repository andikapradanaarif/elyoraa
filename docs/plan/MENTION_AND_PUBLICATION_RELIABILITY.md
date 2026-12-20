# Mention UX and Review Publication Reliability

Last updated: 2026-12-20

This document describes elyoraa's hybrid mention-acknowledgement lifecycle,
mention-detection grammar, Check Run state machine, conservative finding
location recovery, summary-only verdicts, and `CreateReview` publication
recovery.

---

## Lifecycle Diagram

```mermaid
flowchart TD
    A["Human mention webhook"] --> B["Validate signature, bot filter & mention syntax"]
    B -->|Ignored| Z["Intentional silent ignore (unregistered/disabled/bot/non-mention)"]
    B -->|Draft or closed PR| F["Bounded feedback comment (no LLM)"]
    B --> C["Rate limit & daily cap check"]
    C -->|Limited or capped| F
    C --> D["Deduplicate & admit to durable queue"]
    D -->|Duplicate (different comment)| F2["Duplicate status + Check Run link"]
    D -->|Redelivery (same delivery)| Z2["Silent drop"]
    D -->|Queue full| F3["Queue-full feedback (no 👀 reaction)"]
    D --> E["Durable submit succeeded"]
    E --> G["👀 reaction on exact trigger (or bounded comment fallback)"]
    E --> H["Queued Check Run (if GITHUB_CHECK_RUNS=true)"]
    G --> I["Worker pickup -> in_progress Check Run"]
    H --> I
    I --> J["Independent discovery + optional reconciliation"]
    J --> K["Semantic validation (checkFindingSemantics)"]
    K -->|Recoverable inconsistency| KR["Bounded targeted semantic/checkpoint recovery"]
    K --> L["Location resolution (resolveReviewLocations)"]
    KR -->|Validated candidate| L
    KR -->|Budget exhausted / no progress| OP["Category-specific partial report (no verdict)"]
    L -->|Exact| M["Inline comment"]
    L -->|Unique code_anchor in hunk| M
    L -->|Verified file / outside hunk| N["Summary-only section in formal review"]
    L -->|Invalid path / contradicting anchor| LR["One bounded location-recovery pass"]
    LR -->|Corrected/validated| M
    LR -->|Still unsafe| O["Location partial report (no /split, no approve)"]
    M --> P["Fail-closed verdict across inline + summary"]
    N --> P
    P --> Q["CreateReview with hidden publication marker"]
    Q -->|422 invalid location| R["Verify target + retry once summary-only"]
    Q -->|5xx / timeout / EOF| S["Reconcile via FindMarkedReview (no blind POST)"]
    Q -->|422 stale commit| T["Cancel cleanly (no stale verdict)"]
    Q -->|201 / reconciled| U["Terminal Check Run (neutral)"]
```

---

## Production Incident Root Causes

1. **Why PR #303 and PR #290 appeared silent:** Production runs with
   `GITHUB_CHECK_RUNS=true`. Previously, `enqueueReview` skipped posting any
   queued comment *or* reaction whenever `queueStatus` created a Check Run.
   Because Check Runs live outside the conversation thread, users commenting
   `@elyoraa please re-review` saw no immediate feedback next to their comment
   (even though the Check Runs started in 3–4 seconds). On PR #290, an earlier
   comment (`elyoraa please re-review.`) omitted `@`, so strict `@handle`
   matching silently ignored it for 30 minutes.
2. **Why PR #303 produced a partial review:** It was **not**
   `backend/migration/backfill_credit_facility_state_down.sql:8` (that line
   is valid: `+UPDATE user_balance_limits`). The failing finding was
   `backend/internal/usecase/payment_usecase.go:687`, which is 4 lines past
   GitHub's 3-line unified-diff hunk ending at line 683. Because
   `ValidReviewLocations` ran as an all-or-nothing gate, one valid out-of-hunk
   finding discarded all 5 verified findings after 15m27s.

---

## Hybrid Acknowledgement Semantics

| Trigger / Outcome | Reaction | Check Run | Comment |
| --- | --- | --- | --- |
| Auto PR (`opened`, `reopened`, `ready_for_review`) | None | `queued` -> `in_progress` -> terminal | None when Check Runs enabled |
| Accepted human mention (`MENTION_ACK_MODE=reaction`) | `👀` on exact trigger (`issue_comment`, `pr_review_comment`, `issue`) | `queued` -> `in_progress` -> terminal | Fallback only if reaction fails/unsupported (`pr_review`) |
| Accepted human mention (`MENTION_ACK_MODE=comment`) | None | Same | Concise queued acknowledgement |
| Duplicate active review (new comment) | None | Existing Check Run linked | Concise duplicate notice with short SHA |
| Webhook redelivery (same delivery ID) | None | Unchanged | Silent |
| Rate limit / daily cap | None | None | Bounded feedback with actual retry/reset time |
| Draft / closed PR (human mention) | None | None | Concise feedback (no LLM) |
| Queue full | **None** | Cancelled | Concise queue-full notice |
| Unregistered / disabled repo | None | None | Intentionally silent (registry/security boundary) |

Operational feedback is bounded by `feedbackDeduper` (5-minute window per
PR + outcome + head, max 2,000 entries) so rapid mentions cannot amplify API
traffic. `👀` indicates *"received and accepted"*, never completion or approval.

---

## Mention Syntax (`mentions.go`)

Before matching, fenced code blocks (` ``` ` / `~~~`) and Markdown quote lines
(`> ...`) are stripped.

- **Default (`MENTION_BARE_COMMANDS=false`):** Requires explicit `@handle`
  (case-insensitive) with strict left/right boundaries. Rejects partial
  usernames (`@elyoraabot`), emails (`user@elyoraa.dev`), URLs
  (`https://example.com/@elyoraa/review`), domains/extensions, quotes, fenced
  code, and bot-authored comments.
- **Opt-in (`MENTION_BARE_COMMANDS=true`):** Additionally accepts a bare
  handle ONLY at the start of an actionable line followed by a supported command
  or request phrase (`/review`, `/rereview`, `/split`, `/accept`,
  `please review`, `please re-review`, `please rereview`, `recheck`, etc.).
  Never matches prose like `"I installed elyoraa yesterday."` or filenames like
  `docs/elyoraa.md`.

---

## Location Validation & Publication Recovery

Semantic validity (`checkFindingSemantics`) is separate from inline
publishability (`resolveReviewLocations`):

1. `exact_inline` — canonical manifest path (rename-aware), valid `RIGHT`/`LEFT`
   side and line (CRLF, `\ No newline at end of file`, zero-length hunks
   supported), valid optional `start_line`.
2. `verified_relocated_inline` — exact **unique** normalized `code_anchor`
   inside the file's diff hunks (ambiguous matches never relocate).
3. `verified_summary_only` — verified changed file whose patch was omitted, or
   valid in-bounds HEAD line (optionally anchor-verified in the worktree, e.g.
   PR #303's `payment_usecase.go:687`). Published in the formal review body
   under `### Additional verified findings` without fabricating an inline line.
4. `invalid_path` / `unresolved_location` — unknown/protected path, out-of-bounds
   line, or contradicting `code_anchor`. Before giving up, elyoraa runs one
   bounded location-recovery continuation containing only the invalid findings
   and deterministic location diagnostics. The candidate must pass the same
   semantic and location validators. If it does not, approval remains blocked
   and elyoraa posts a tailored **location partial report** (does **not**
   suggest `/split`).

**Verdict rule:** `verdict()` evaluates **all verified findings** (inline AND
summary-only). A verified medium/high summary-only finding produces
`REQUEST_CHANGES` even if the inline comments array is empty.

**Bounded validation recovery:** malformed structured output, checkpoint
conflicts, missing evidence/coverage, semantic inconsistencies, and unsafe
locations are first classified in Go and given a bounded targeted continuation
when enough job budget remains. Recovery cannot approve or erase checkpointed
work by itself; it can only produce a candidate that passes the ordinary
validators or explicitly retract a disproven checkpoint. Partial reports remain
the last-resort truthful outcome, not the first response to any validation
failure.

**`CreateReview` recovery:**
- Before the first POST, one bounded `FindMarkedReview` read checks the stable
  logical delivery/head marker. A hit suppresses the write; a failed read is
  treated as an uncertain outcome and prevents a blind write.
- `422 invalid_location` (confirmed uncreated): re-verify target, retry **once**
  with all inline findings moved to the summary body (no model rerun).
- `422 stale_revision`: cancel cleanly without retry or stale verdict.
- `5xx` / timeout / EOF (`uncertain`): never blindly re-POST. Search recent bot
  reviews for the hidden `<!-- elyoraa-pub:<hash> -->` marker via
  `FindMarkedReview`.

---

## Configuration & GitHub App Permissions

| Env | Default | Allowed Values | Effect |
| --- | --- | --- | --- |
| `MENTION_ACK_MODE` | `reaction` | `reaction`, `comment`, `disabled` | Controls immediate human-mention ack (`👀` reaction vs comment vs disabled) |
| `MENTION_BARE_COMMANDS` | `false` | `true`, `false` | Enables strict leading bare-handle commands |
| `CHECK_PROGRESS_INTERVAL` | `2m` | Go duration `>= 0` | Minimum interval between coalesced `in_progress` Check Run updates (`0` disables) |

**Required GitHub App permissions (minimum set):**
- `Issues: write` — issue comments and reactions on issue/PR conversation comments.
- `Pull requests: write` — reviews, inline review comments, and reactions on inline review comments.
- `Checks: write` — optional, required only when `GITHUB_CHECK_RUNS=true`.
- Note: GitHub's REST Reactions API has no endpoint for submitted
  `pull_request_review` bodies; elyoraa falls back cleanly to a deduplicated
  comment acknowledgement on that trigger surface.

---

## Troubleshooting

- **Missing `👀` reaction:** Check `MENTION_ACK_MODE`, `Issues: write` /
  `Pull requests: write` permissions, and `elyoraa_mention_acknowledgement_failures_total`.
- **Silent mention:** Confirm explicit `@handle` (or enable
  `MENTION_BARE_COMMANDS`), verify the comment is not quoted/fenced/bot-authored,
  and confirm the repository is registered and enabled in `.elyoraa.yml`.
- **Uncertain publication failure:** Check PR reviews for the hidden
  `<!-- elyoraa-pub:... -->` marker before re-running `@elyoraa /review`.
