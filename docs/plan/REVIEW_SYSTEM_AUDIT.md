# PR review system design review

December 19, 2026

> **Review Intelligence V2 update:** Subsequent V2 safeguards (explicit `.gitattributes` negation, binary-asset separation, UTF-8 rune checks, blocking-checkpoint partial omission checks, fail-closed `verdict`, dismissal rediscovery transparency, deterministic defect identity/lifecycle, timeout categorization, `EffectiveModel()` calibration, migration `006`, bounded Prometheus metrics, and `reviewscore` V2) are documented in [REVIEW_INTELLIGENCE_V2.md](REVIEW_INTELLIGENCE_V2.md) and [REVIEW_EVALUATION.md](REVIEW_EVALUATION.md). For mention acknowledgement, Check Run lifecycle, location recovery, and publication reliability (PR #303 and PR #290), see [MENTION_AND_PUBLICATION_RELIABILITY.md](MENTION_AND_PUBLICATION_RELIABILITY.md). For bounded autonomous recovery, stable checkpoint identity, and recovery telemetry, see [REVIEW_RECOVERY.md](REVIEW_RECOVERY.md).

## Incident and reproduction

Four partial comments reported a truncated file list.
Three runs claimed all 50 listed files and one claimed 35. Each run lacked
evidence for the rest of the PR. These comments establish incomplete
coverage. They do not establish a model timeout.

The first two size checks answer different questions. The webhook estimates
whether review fits the configured budget. A human can override that
estimate. The worker must still obtain a complete manifest to give a verdict.
Previously the worker enforced the latter condition only after discovery.

The later head `650b4512` has exactly 50 files against `23e3841d`, so it
passes a 50-file cap. At 100 equivalent lines per minute, the local estimator
measured 4,924 units, rounded up to 50 minutes. A 40-minute budget at a
calibrated 124 units per minute would admit this same diff. Server routing
requires the effective rate and job origin. Check the worker's
`review sizing` log. Truncated estimates describe only the listed files.

The first-parent history contains the head of PR 290 at `f79b6326`.
Comparing against it leaves 10 files and 398 changed lines, down from
50 files and 3,944 lines. A smaller diff is useful only if this is the
intended dependency. Elyoraa never retargets a PR or drops parent changes
from discovery.

## Decisions and guarantees

| Stage | Decision | Failure behavior |
| --- | --- | --- |
| Webhook and mention routing | Estimate effort using repo policy and recent completed reviews. Explicit commands preserve intent. | The worker checks current PR state even for overrides, retries and dispatched work. |
| Queue | A review and a split share a key for a head. A new delivery can supersede old work. | Trackers reject stale outcomes and annotations from a different identified delivery. Enqueue resets prior measurements. |
| Worker | A normal review needs the whole file list. A split may inspect a partial manifest and local Git. | A truncated review gets a direct split command before discovery. The file count may equal the cap. |
| Discovery | Inspect the cumulative change independently. Require file and pass coverage plus retrieval of omitted text patches. | Missing evidence, incomplete output and saved progress yield no verdict. A model claiming coverage still needs human evaluation for quality. |
| Recheck | Revalidate earlier findings separately within the remaining budget. | An unavailable recheck leaves prior items unclear. History and growth cannot remove fresh findings. |
| Publication | Check the head, base SHA and branch, title, body and open state before publishing findings or proposals. | Changed targets cancel the result. Failed proposal writes cannot establish a completed proposal. |
| Acceptance | Require collaborator permissions and a completed proposal for the same base and head. | A proposal-only job cannot create issues even if its model emits an action block. |

The stack check runs only when giving split guidance. It inspects at most
100 first-parent commits in the comparison, considers the nearest other
cached PR head, checks that head against GitHub and counts the remaining
paths locally. It spends at most three seconds and skips the check when
less than ten seconds remain. Missing refs, closed or moved parents and
ambiguous results leave generic guidance. It can miss a parent after a
rebase or merge. A matching ancestor alone cannot prove intent.

## Review history and scoring

The authenticated endpoint `GET /review-attempts` returns up to 500 recent
records in reverse completion order. Filter by `repo=owner/repo` or add
`pr=280` for one PR. Each run that reaches the review stage has a separate
entry, even for the same head and delivery. Internal discovery retries
appear in `model_tries_ms`. The last try supplies `model_ms`. Queue wait,
elapsed worker time, recheck duration, file coverage, outcome, changed
lines, calibrated rate and effort are separate fields. The manifest can
be truncated, in which case changed lines cover only listed files.
The discovery record includes model, review ID, severity by cause, prompt
revision, tool calls and retractions. The pinned Crush fork writes
`CRUSH_EVAL_TELEMETRY` into a private temporary directory. The journal
sums discovery token counts across reported attempts. Check `usage_reports`
against `tries` before interpreting zeros or comparing costs. Interrupted
attempts may have no report. Reaction events on verified bot comments use
`reaction:<delivery>` keys in the operations journal. Join on review ID
when the event provides it. No reaction changes the verdict.

Setup failures before the review stage, split-only jobs and crashes before
the final journal write have no entry. Recording failures are logged.

The first observed verdict in the returned window may be later than the
first review on GitHub. Repeated occurrences compare a hash of file path
and normalized cause text across verdicts for one PR. Rewording or moving
a defect can change its hash. The `causes` array follows the order of
first occurrence in the model output before GitHub sorts inline comments.
The hashes exclude review text from the exported history. Recheck counts
reflect the model's classifications. Neither the counters nor the hashes
establish factual correctness.

For human evaluation, save the history of **one PR** as `attempts.json`.
Replace the example keys below with the corresponding hashes. Label every
distinct reported cause as `original`, `introduced` or `false_positive`.
Count known original defects missed in every verdict as `missed_original`.
Use a complete review window and reconcile wording changes before scoring.

```json
{
  "causes": {
    "first-hash": "original",
    "second-hash": "introduced",
    "third-hash": "false_positive"
  },
  "missed_original": 1
}
```

From `api/`, run `go run ./cmd/reviewscore labels.json < attempts.json`.
The command reports first-verdict recall against known original defects,
the number introduced later and the false share of distinct reported
causes. Undefined ratios return null. Labels stay local. The measurement
does not affect discovery or approval.

## Review and routing safeguards

- A mention requires a standalone `@handle`. An acceptance without permission
  or a matching split proposal goes through normal budget routing.
- With the PostgreSQL queue, migration `004` adds a shared sliding window
  for mentions. Use the same limit and window on all replicas. Failure to
  reserve capacity stops the mention. File and memory queues count locally.
- The server excludes application secrets from Crush and passes the mem0
  credential only to memory-enabled runs. Provider configuration remains
  trusted. Git content requests require one file. Non-review sessions can
  also inspect summary statistics and commit history without patches.
- A saved blocker omitted from final output no longer discards the review
  immediately. Server-issued checkpoint IDs and deterministic reconciliation
  decide whether the blocker was explicitly confirmed, updated, or retracted.
  Genuine conflicts enter bounded checkpoint recovery; only an unresolved
  conflict records a checkpoint-category partial report. This signal still
  includes legitimate corrections and needs human evaluation before changing
  the approval rule.

## Issue write recovery

On a non-PR issue, both routers require collaborator permissions and an
earlier completed conversation before creating issues. Keyword jobs
capture this evidence before the next job overwrites the same tracker
key. This check establishes prior conversation only. The model still
interprets the proposal and acceptance.

After authorization, freeze the first redacted issue batch per delivery.
Reserve a separate key per source repository, source number and normalized
title before sending a creation request. Confirm the URL after success.
A repeated title under the same source reuses that URL even on another
delivery. Distinct tasks need distinct titles. Each batch has at most
ten unique titles. A fresh delivery with a reworded title can create a new
issue. This covers writes made with the journal in place.

If the request outcome is unknown, a retry checks up to 500 recent issues
by the configured bot, including closed issues, for the exact hidden marker.
If there is no verified match, the operation stays pending and the batch
stops. Inspect GitHub and the operation ID in server logs. This deliberately
avoids a second write after a lost response. A crash before the request or
a definitive rejection can also leave a pending key requiring manual
reconciliation.

Migration 005 stores an active proposal per PR. Its version binds the
head, base, delivery and rendered issue list. Publication moves through
`publishing` to `open` only after GitHub acknowledges the comment. A new
version supersedes that slot. Acceptance atomically marks the version
`accepted` and the same delivery can resume through the write journal.
Request a fresh split if publication was interrupted. The issue-thread
analysis workflow still uses conversational proposals.

The file backend keeps both journals in BoltDB. PostgreSQL uses migration
003. The memory backend loses both journals on restart. Memory and BoltDB
keep the latest 10,000 review entries across all repositories. PostgreSQL
retains entries until pruned by the operator. Issue claims and redacted
plans have no automatic expiry. Protect backups like the queue itself.
Removing claims or switching to empty storage loses replay protection.

## Verification

The worker test uses a real local bare clone, pull refs and a simulated
GitHub App API. It checks the no-model path, a parent hint, a stale partial
and a failed comment write. Delivery replacement tests run on memory,
BoltDB and PostgreSQL. Set TEST_DATABASE_URL only to a disposable database.
The integration tests truncate queue tables. Run the packages serially
with `go test -p 1 ./...` when they share one database.


## Recovery authority and publication

Review-wide patch debt survives scoped model sessions. Formatting repair must
preserve a structurally known finding inventory. Recovery commits validated
changes to a private ledger, and each formal verdict passes final validation
and a current-target check. PostgreSQL workers also check their active lease
before submission. Reviewers should track missing provider usage, unresolved
evidence, retraction correctness, and ambiguous publication separately.
[Recovery architecture](REVIEW_RECOVERY.md)
