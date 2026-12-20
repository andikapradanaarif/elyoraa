# Review Recovery Architecture

Last updated: 2026-12-20

This document describes the implemented bounded autonomous recovery system for
elyoraa PR reviews. It is implementation documentation, not a proposal. For the
research justification see [REVIEW_RECOVERY_RESEARCH.md](REVIEW_RECOVERY_RESEARCH.md)
and [REVIEW_INTELLIGENCE_RESEARCH.md](REVIEW_INTELLIGENCE_RESEARCH.md). For the
larger review architecture see [REVIEW_INTELLIGENCE_V2.md](REVIEW_INTELLIGENCE_V2.md).

---

## Goals and non-goals

The recovery system exists because validation failures used to discard useful,
truthfully collected work and require a developer to request a complete new
review. The implemented system instead:

1. preserves independent fresh discovery;
2. classifies the actual failure before choosing a terminal outcome;
3. reconciles current-attempt checkpoints deterministically;
4. runs narrowly scoped continuation passes only while time and call budget remain;
5. preserves verified findings and evidence across those passes;
6. separates semantic correctness from inline publication validity;
7. retries or reconciles GitHub publication without restarting model discovery;
8. publishes an honest partial report only when safe recovery is exhausted or impossible.

Recovery is not a mechanism for increasing approval rate. It cannot bypass
output validation, evidence receipts, checkpoint protection, security policy,
severity policy, target freshness, or publication validation. It also is not a
durable workflow engine: process-local checkpoint state is intentionally scoped
to the live review attempt.

---

## Implemented state machine

`ReviewUsecase.Process` remains the synchronous owner of the job. Recovery is a
bounded set of explicit transitions inside that job rather than parallel workers
or a general-purpose workflow engine.

```mermaid
stateDiagram-v2
    [*] --> Preparing
    Preparing --> Discovering
    Discovering --> ValidatingOutput
    ValidatingOutput --> ReconcilingCheckpoints: structured output valid
    ValidatingOutput --> RecoveringOutput: malformed or validation-incomplete output
    ValidatingOutput --> RecoveringEvidence: provider stop with checkpointed evidence
    ReconcilingCheckpoints --> VerifyingEvidence: all blocking checkpoints dispositioned
    ReconcilingCheckpoints --> RecoveringCheckpoints: conflict or invalid reference
    RecoveringOutput --> ValidatingOutput: candidate passes normal validation
    RecoveringCheckpoints --> ReconcilingCheckpoints: candidate passes normal validation
    RecoveringEvidence --> VerifyingEvidence: missing evidence reduced/resolved
    VerifyingEvidence --> CompletingCoverage: diff receipts complete
    VerifyingEvidence --> RecoveringEvidence: files or patch pages missing
    CompletingCoverage --> ValidatingFindings: all files and six passes complete
    CompletingCoverage --> RecoveringEvidence: bounded coverage debt remains
    ValidatingFindings --> ReconcilingHistory: semantic validation passed
    ValidatingFindings --> RecoveringFindings: semantic inconsistency
    RecoveringFindings --> ValidatingFindings: candidate passes normal validation
    ReconcilingHistory --> ResolvingLocations
    ResolvingLocations --> FinalValidation: all finding locations verified
    FinalValidation --> PreparingPublication: complete validated snapshot
    FinalValidation --> Partial: evidence, coverage, findings or dispositions incomplete
    ResolvingLocations --> RecoveringLocations: unresolved/contradicting location
    RecoveringLocations --> ResolvingLocations: candidate passes normal validation
    PreparingPublication --> Publishing: target revalidated at pinned SHA
    Publishing --> Completed: write confirmed or marker reconciled
    Publishing --> RecoveringPublication: confirmed safe rejection or uncertain outcome
    RecoveringPublication --> Publishing: bounded fallback after target revalidation
    RecoveringPublication --> Failed: unsafe/unknown write outcome
    RecoveringOutput --> Partial: budget exhausted or no truthful progress
    RecoveringCheckpoints --> Partial: unresolved blocking lead remains
    RecoveringEvidence --> Partial: evidence remains incomplete
    RecoveringFindings --> Partial: semantics remain invalid
    RecoveringLocations --> Partial: location remains unsafe
    PreparingPublication --> Stale: head/base/title/state changed
    Partial --> [*]
    Completed --> [*]
    Failed --> [*]
    Stale --> [*]
```

`PARTIAL` is terminal for the current job: it never counts as a completed review
and never changes the PR verdict. `FAILED` remains retryable through the existing
manual/administrative paths. Cancelled, superseded, shutdown, stale-revision,
protected-path, and incomplete-manifest outcomes are separate terminal classes
and are not hidden inside ordinary recovery statistics.

### Legal recovery cycles

A recovery transition is legal only when all of the following hold:

- the parent job context is active and the job has not been superseded;
- the pinned PR target is revalidated when the GitHub client is available;
- at least 20 seconds remain before the parent deadline;
- `REVIEW_RECOVERY_ATTEMPTS` budget remains;
- the objective is local (`<=10` missing files and `<=12` missing files/passes);
- the objective was generated in Go from validator state, not from model
  self-description;
- the candidate will pass the same validators as a fresh output before use.

A repeated continuation must reduce measurable work: fewer missing files/passes,
fewer unresolved locations, or a resolved checkpoint/evidence inconsistency.
Location recovery uses a deterministic unresolved-location fingerprint so an
identical failure cannot spend another pass merely because the model reworded
its prose. The global cross-objective budget is the hard outer bound.

---

## Failure matrix

| Phase | Failure class | Previous behavior | Implemented behavior | Terminal fallback |
|---|---|---|---|---|
| Model execution | transient provider/tool failure after checkpointed work | often restarted or posted partial immediately | bounded evidence continuation using current-attempt checkpoint ledger | provider/budget partial or failed status |
| Structured output | missing/truncated/invalid final JSON | whole-run retry, then failure | deterministic parse first, including exactly one unambiguous bare JSON object; if unusable, a bounded formatting/continuation objective with raw malformed output treated only as untrusted evidence | malformed/validation failure, never inferred approval |
| Checkpoint reconciliation | final output omitted or ambiguously reworded an active blocker | immediate partial, often with incorrect split advice | server-ID validation, exact/strong deterministic matching, evidence-preserving merge, then bounded checkpoint recovery | checkpoint partial listing leads as unconfirmed |
| Diff evidence | omitted file or incomplete patch page | entire result incomplete | targeted continuation only for pending files/pages, with contiguous UTF-8 receipt enforcement | evidence/coverage partial |
| Risk coverage | one of six audit passes missing | incomplete result | targeted category completion; missing names cannot simply be appended | coverage partial |
| Finding semantics | missing root cause/baseline/verification or invalid structured fields | partial | bounded semantic repair preserving all existing findings | semantic partial |
| Historical reconciliation | prior history unavailable | disclose and preserve fresh review | unchanged: never blocks a complete fresh review indefinitely | complete review with disclosure |
| Finding location | valid finding outside inline diff location | all-or-nothing invalidation | exact inline, unique anchor relocation, verified summary-only, then bounded location recovery | location partial with no split recommendation |
| GitHub publication | confirmed invalid-location rejection | job failure/review rerun | preserve validated output, revalidate target, retry once summary-only | publication failure |
| GitHub publication | uncertain timeout/EOF after write risk | duplicate risk or manual investigation | hidden publication marker reconciliation before any repeat write | explicit uncertain/failure state |
| Target freshness | head/base/title/state changed | stale verdict risk | target revalidation before recovery and `verifyTarget` before formal write; stale publication cancelled | stale/superseded outcome |
| Genuine budget exhaustion | not enough time to inspect truthfully | retry could repeat cost | no semantic recovery when no truthful completion time exists; split guidance only for actual scale/budget problems | budget partial/failure |

---

## Stable checkpoint identity and lifecycle

The MCP checkpoint tool returns a server-issued ID in machine-readable JSON.
IDs have the form `cp_0001` and are unique within the live attempt. They are
not trusted across jobs or process restarts.

```json
{
  "status": "saved",
  "message": "Saved. 900 seconds left. Finish now if close to the limit.",
  "findings": [
    {
      "checkpoint_id": "cp_0001",
      "path": "backend/migration/example.sql",
      "line": 2
    }
  ]
}
```

The ledger keeps the original observation, the current refinement, and a
bounded lifecycle history in memory. Limits are 30 active checkpoints, 60
created records, and 16 lifecycle events per record. Checkpoint payloads,
metadata, and retraction rationale are size-limited. The complete batch is
validated before any record or coverage claim changes.

### Lifecycle

- `saved` — initial active lead.
- `updated` — identity-preserving refinement with the same valid ID and equal or higher severity.
- `confirmed` — one final finding explicitly and plausibly references the ID.
- `consolidated` — several active IDs are explicitly and plausibly represented
  by one final root-cause finding.
- `retracted` — the model supplied the checkpoint identity, a bounded disproof
  rationale and an exact excerpt served from the pinned head for the affected
  file in the current tool session. The server verifies the source provenance.
  The model judges whether the excerpt disproves the reported trigger.
- `unresolved` — active observation without a supported final disposition.

The final gate verifies every active checkpoint against the exact findings
being published, including checkpoints confirmed by an earlier validation.
A severity reduction requires evidence-backed disproof of the original
observation and a separate finding for the residual defect. An ordinary
update can preserve or raise the original severity.

A byte-identical checkpoint resubmission is idempotent. A replacement payload
must carry the server-issued ID. Cross-attempt IDs are unknown by construction.
Every unretracted checkpoint needs a final disposition, including low-severity
ones. An explicit ID narrows the match search. Ambiguous and contradictory
relationships remain unresolved. Implicit matching is one-to-one. Explicit
consolidation verifies pairwise identity and compatible evidence.

### Explicit final references

Final findings may use `checkpoint_id` or `checkpoint_ids`. Go validates every
reference before use and strips protocol metadata before publication. Unknown,
inactive, duplicated, cross-attempt, or visibly unrelated references invalidate
the reference and trigger checkpoint recovery; they never prove equivalence.

### Backward-compatible implicit matching

Older model output may omit IDs. The deterministic fallback compares normalized
structured identity across path/rename mapping, symbol, root cause, trigger,
consequence, invariant-like tokens, affected region, and correction evidence.
Same path/line alone is never sufficient. Token containment handles concise
checkpoint → refined final rewrites, while negation/polarity mismatch vetoes a
match. Ambiguous matches remain unresolved.

When a valid match is found, the final wording remains user-facing while the
stronger evidence is preserved. Severity is never silently lowered during
checkpoint consolidation.

---

## Recovery prompt and candidate validation

`prompts/review_recovery.md` is deliberately smaller than the discovery prompt.
It receives only current-revision information and the machine-generated task:
missing files/passes, pending patch receipts, checkpoint IDs, validation error,
and a tightly clipped malformed-output excerpt where applicable. It does not
receive prior verdicts, historical findings, reviewer identities, reactions, or
mem0 state.

### Scoped updates and commit

| Objective | Input | Authorized update |
|---|---|---|
| Evidence, coverage, provider continuation | Pinned revisions, PR intent, guidelines, manifest, missing work | Add scoped coverage and newly observed findings |
| Checkpoint adjudication | Affected checkpoint IDs and related current findings | Confirm, refine, explicitly consolidate, or retract the scoped checkpoint |
| Formatting | Bounded original response and structurally recovered prefix | Restore representation while preserving substantive fields |
| Location | Affected findings and verifier failure | Correct path, line, side, range, or anchor |
| Semantic validation | Affected findings and missing fields | Supply evidence and correct the scoped finding while preserving identity and severity |

The response envelope remains compatible with the review JSON schema. Go
merges fields by objective. Discovery continuations never receive existing
findings or the checkpoint ledger. Location and checkpoint prompts contain
only affected observations. Formatting has no repository tools. All
targeted invocations use private tool and Crush sessions. Historical context
is fetched separately and used only in the dedicated recheck.

Recovery stages receipts, checkpoints, and retractions in a private copy.
The tool session is sealed when the subprocess finishes. Commit then checks
the live revision, session generation and context, and applies only a
validated candidate. A failed pass preserves earlier state and carries
forward newly checkpointed discoveries and supported in-scope blocking output
from a rejected continuation as unresolved leads. Draft retractions
and partial page offsets from the failed pass are discarded.

### Structured-output salvage

A streaming parser recognizes one review object, rejects duplicate keys
(including case aliases), and extracts complete comment objects and complete
audit fields. A missing final brace at a field boundary can be repaired
when the comments array is closed and all recovered findings are preserved
exactly. Complete elements from a truncated comments array can be shown
in a partial report. A missing or ambiguous finding inventory cannot be
completed by formatting. Multiple JSON fences, incomplete objects, and
audit words appearing only in prose do not supply coverage.

### Evidence receipts

The review-wide ledger keeps all outstanding omitted patch obligations for
the pinned comparison. Each tool invocation gets separate contiguous
offsets. Targeting one file leaves other receipts unchanged and begins that
file at byte zero even when another model already received it. Coverage
continuation requires current-session patch delivery for newly claimed text
files, including files whose patch was inline in the original prompt.

Receipts are tied to the path and patch content. A receipt advances only
after the MCP response is written and flushed, with request cancellation and
session validity checked before committing. The tool rejects gaps, stale
sessions and changed content. A receipt establishes evidence delivery.
File inspection and risk-pass completion remain model attestations bounded
by that evidence.

### Substantive audit and named outstanding work

The server distinguishes representation, finding adjudication and inspection.
Formatting preserves the original audit. Semantic repair may fill in a missing
summary but cannot supply the high-severity sweep. Missing risk passes and a
missing sweep use independent evidence continuation. The coordinator requires
complete delivery of the reviewable text diffs in that invocation before
accepting a claimed pass or sweep. Earlier model sessions' receipts cannot
satisfy this requirement. For a PR-wide audit, the scope is the full reviewable
text manifest within the local recovery cap. Broad or unavailable scope leaves
the audit incomplete without initiating another full review. Delivery is a
prerequisite for the model's inspection attestation.

Structurally recognized `remaining_files`, `missing_files`, `missing_passes`
and `remaining_passes` are named obligations, even when the same response also
lists them as completed. Go clears a named item only when an assigned
continuation claims it with the required new receipts. Unclassified work such
as unresolved findings, deployment uncertainty, and incomplete response
fragments stays outstanding. Another file or pass cannot discharge it.

Terminal messages distinguish disabled recovery, budget exhaustion, limited
time, unclassified uncertainty, stale or unverified revision, excessive scope,
missing receipts and lack of measurable progress.

### Final publication gate

All complete formal verdicts are built from a defensively copied review
that passes the final gate after recovery and historical reconciliation.
The gate rechecks manifest, receipt, file and pass coverage, required
structured fields, partial state, checkpoints, preserved fresh findings,
severity, semantics and verified locations. The verdict includes both
inline and verified summary-only findings. The publisher rechecks the current
target, open/draft/merged state, automatic opt-out, context and worker
authority before each non-idempotent write. PostgreSQL performs a synchronous
check of the claim and lease. Memory and BoltDB use the in-process
supersession context.

---

## Location and publication recovery

Location validity is separate from finding validity. The deterministic resolver
uses this hierarchy:

1. exact manifest path plus valid diff side/line;
2. unique normalized `code_anchor` relocation inside diff hunks;
3. source-verified line or anchor on the pinned head or base published as
   summary-only, including when GitHub omits the patch;
4. bounded targeted correction;
5. location partial without approval.

A verified summary-only medium/high finding participates in verdict calculation.
The model never gets permission to attach a finding to an unrelated changed line
just because GitHub accepts inline comments there.

Formal publication remains non-idempotent externally, so the implementation
uses the existing hidden marker reconciliation design:

- before the first POST, a bounded lookup checks the bot, PR, commit and
  standalone logical delivery marker. It reports the submitted review's
  actual outcome. A pending or unrecognized marked review or a failed lookup
  blocks the write;
- after that read, `verifyTarget` rechecks repository, PR state, base/head,
  title/body, draft and open state immediately before writing;
- confirmed invalid-location rejection retries once with inline findings moved
  into the formal summary after target revalidation. A bot-authored PR's
  rejected approval also revalidates the target before a COMMENT fallback;
- stale revision cancels publication;
- timeout/EOF/5xx uncertainty searches recent bot reviews for
  `<!-- elyoraa-pub:<hash> -->` before any repeat write;
- if existence cannot be established, the write is not blindly repeated.

Publication retry never invokes the review model again.

---

## User communication and terminal reports

The existing status comment/Check Run is updated with bounded recovery progress,
for example that validation is incomplete and a targeted checkpoint, evidence,
or location pass is running. Raw JSON errors, internal checkpoint IDs, provider
messages, and reasoning are not exposed.

Only after recovery exhaustion does elyoraa publish a partial report. The report
distinguishes checkpoint, evidence, coverage, semantic, location, provider,
budget, publication, cancellation, and supersession causes where the information
is available. Checkpoint conflicts do not recommend splitting. Genuine scale or
repeated budget exhaustion can still recommend a coherent split.

---

## Telemetry

Structured attempt telemetry is stored in the existing additive review-attempt
journal. New optional fields are backward-compatible JSON and require no schema
migration beyond the pre-existing payload storage:

- `recovery_attempts`
- `recovery_successes` for a resolved objective and `recovery_progress` for
  validated incremental work
- `discovery_model_ms`, `original_findings`, `recovered_findings`, and
  `publication_replayed`
- `recovery_model_calls`
- `recovery_input_tokens`
- `recovery_output_tokens`
- `recovery_cached_tokens`
- `recovery_usage_reports`
- `recovery_tool_calls`
- `recovery_events[]` (`kind`, `result`, machine-generated `detail`, `elapsed_ms`)
- `checkpoint_conflicts`
- `checkpoint_resolved`

Recovery wall time includes target verification, prompt rendering, status
updates, execution and validation. Model calls count attempted Crush
invocations after preflight, separately from provider usage reports. Recovered
reviews and replayed publications are excluded from online discovery throughput
calibration. Objective success and formal publication are recorded separately. `recovery_usage_reports`
distinguishes actual zero reported usage from a missing provider usage report;
absent reports mean token measurements are unavailable rather than proof of zero
cost. Recovery events never contain provider reasoning, raw repository content,
or model-generated high-cardinality strings.

Bounded Prometheus telemetry uses closed labels:

- `elyoraa_review_recovery_total{kind,result}`
- `elyoraa_review_partial_total{category}`

Detailed high-cardinality analysis belongs in the authenticated attempt journal,
not metric labels.

---

## Configuration

| Setting | Default | Meaning |
|---|---:|---|
| `REVIEW_RECOVERY_ATTEMPTS` | `2` | Total targeted recovery passes across the whole review job. `0` disables optional model calls. Nonempty failed discovery responses are preserved with deterministic safeguards enabled. |
| `REVIEW_RECOVERY_TIMEOUT` | `4m` | Maximum combined targeted-recovery time per job. The parent `REVIEW_TIMEOUT` deadline still dominates. |
| `REVIEW_TIMEOUT` | existing | Hard whole-job bound including discovery, retries, recovery, reconciliation, and publication. |
| `CRUSH_MAX_RETRIES` | existing | Applies to broad independent discovery. Targeted recovery passes internally use one attempt; outer validation owns repetition. |
| `QUEUE_JOB_LEASE` | existing | Worker ownership/reclamation. Recovery does not create parallel workers or bypass leasing. |
| `SHUTDOWN_DRAIN_TIMEOUT` | existing | Graceful in-flight job completion window. Cancellation is never converted into a fake partial success. |

The two recovery settings are validated at startup: attempts must be `>=0` and
the combined recovery timeout must be positive. They are process configuration, not
repository-controlled policy, so a PR cannot increase its own recovery budget.

---

## Durable execution boundary

The implementation deliberately does **not** persist the checkpoint ledger as a
resumable discovery snapshot. A byte receipt proves only that bytes were sent to
a previous model session; it does not prove that a new session understands the
same evidence. Safely migrating that semantic state across process restarts,
model versions, and prompt versions would require a versioned durable journal
and independent revalidation design.

The current levels are:

- **same live attempt:** checkpoint/evidence state is reused in memory;
- **new targeted invocation in same job:** server-generated objective and ledger
  context are supplied, then candidate output is revalidated;
- **worker restart or reclaimed job:** independent discovery restarts. Prior
  attempt telemetry remains diagnostic, not proof of coverage;
- **new PR revision:** independent discovery always restarts.

Durable publication recovery is stronger because it is an external side effect:
the existing repository/PR/head/delivery marker identifies a submitted
review after a restart. GitHub supplies no atomic revision comparison and
idempotency key for review creation. A target change after the final read or a
commit that remains invisible beyond a reconciliation window can still leave
an uncertain result. The worker never repeats an uncertain write within the
same attempt. A manual retry first reconciles the existing marker again.

---

## Security and bias invariants

- Recovery cannot expand MCP tools or GitHub permissions.
- It cannot access mem0 or prior PR discussion through fresh discovery.
- It cannot mint or see installation tokens.
- It cannot make direct GitHub writes.
- Repository, PR, base/head, and attempt boundaries prevent cross-attempt
  checkpoint references.
- Recovery prompts are not instructed to approve, minimize findings, force
  equivalence, or preserve every checkpoint.
- Historical reconciliation remains a separate post-discovery context.
- Repository policy remains trusted only from the default branch.

---

## Rollback and operational procedure

1. Deploy deterministic safeguards first to a canary with
   `REVIEW_RECOVERY_ATTEMPTS=0`.
2. Enable targeted recovery on the canary with `REVIEW_RECOVERY_ATTEMPTS=2`
   and `REVIEW_RECOVERY_TIMEOUT=4m`.
3. Monitor recovery result and partial category, replay and publication
   uncertainty, model and tool costs, and human-adjudicated blocker
   preservation. Compare similar PR sizes and models.
4. Adjust budgets only after reviewing those measurements. A configuration
   rollback to zero keeps deterministic safeguards in force. A full rollback
   uses the previous image SHA and restores that image's behavior.

There is no new migration. The existing journal accepts additive JSON fields.
Checkpoints and receipts stay in memory and are recreated after restart.

---

## Known limitations

- Recovery is not durable execution. A crash or forced shutdown still loses the
  live in-memory checkpoint ledger and evidence session.
- Checkpoint matching is conservative and can leave genuine equivalents separate
  when structure is ambiguous; this is preferable to false merging but can still
  produce a partial.
- `files_reviewed` and `passes_completed` remain attestations constrained by
  evidence receipts, not proof of human-like comprehension.
- A provider outage or systematic malformed-output bug can consume recovery
  budget without producing a candidate.
- Recovery adds inference cost only on validation-incomplete reviews. Ordinary
  valid first-pass reviews incur no recovery call.
- Historical conditional/disputed findings (for example deployment-dependent
  migration applicability) are still handled by the existing reconciliation and
  human review process; recovery does not accept a developer assertion as proof.
- `REVIEW_RECOVERY_TIMEOUT` is a combined wall-clock budget across all targeted
  passes. Formatting and location work receive at most 60 seconds per pass,
  checkpoint and semantic work at most 90 seconds, and evidence continuation
  can use the remaining budget. The model deadline leaves the existing
  publication reserve.
