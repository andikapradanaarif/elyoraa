# Review recovery verification

## Original P0 failures

The four permanent probes below failed against the original working-tree implementation before any behavior changed. They exercise the same safety properties as the independent review probes.

| Finding | Reproduction and worker reachability | Correction and regression |
|---|---|---|
| Outstanding evidence erased | `startTargeted` rebuilt the pending offsets from its target list. `Process` reconciles checkpoints before checking patch debt, so a checkpoint-only pass could clear an unread file and preserve the model's coverage claim. | Keep review-wide obligations and completed receipts, with a separate per-session cursor starting at zero. The final gate recomputes missing obligations from required paths and receipts. `TestRecoveryPreservesOutstandingEvidence`, `TestTargetedEvidenceReceiptTransitions`, and worker cases A and G. [progress.go](../../api/internal/usecase/progress.go) [evidence.go](../../api/internal/usecase/evidence.go) |
| Formatting dropped a blocker | A response truncated after a complete high finding passed repair when the candidate supplied an empty finding array. The original validator checked candidate-to-source support only. The malformed-output branch could then run an otherwise clean candidate through auto-approval. | A bounded streaming parser recovers complete objects and rejects duplicate keys, conflicting inventories, and audit claims from prose. Repair preserves source and candidate findings bidirectionally, including exact severity. `TestStructuredRepairCannotDropHighFinding`, `TestStructuredSalvageRequiresUnambiguousFields`, fuzz seeds, and worker case B. [recovery_salvage.go](../../api/internal/usecase/recovery_salvage.go) |
| Partial adjudication reached formal publication | The semantic probe accepted `partial:true`. Semantic and location candidates could replace the review after the earlier coverage check. | Scope-specific adjudication cannot change completeness. Incremental continuation can commit verified progress. The final gate checks completeness after all recovery, history, and location changes. `TestSemanticRecoveryRejectsPartialResult`, `TestFinalReviewGateRejectsIncompleteState`, and worker case C. [recovery_state.go](../../api/internal/usecase/recovery_state.go) [final_review.go](../../api/internal/usecase/final_review.go) |
| Checkpoint ID replaced an unrelated defect | A valid ID was enough to overwrite a high finding in one file with a low finding in another. Later reconciliation used only the replacement. | Preserve the immutable original; verify the replacement against both original and current identity, enforce the severity floor, and validate a batch before mutation. `TestCheckpointRejectsUnrelatedDowngrade`, `TestCheckpointAtomicUpdateAndFailedTransaction`, and worker case D. [progress.go](../../api/internal/usecase/progress.go) |

The evidence receipt verifies delivery of the tracked patch bytes. It cannot establish semantic comprehension. Formatting salvage stops at ambiguous finding content and preserves complete fragments for a partial report. Checkpoint disproof checks provenance of a cited pinned-head excerpt, with semantic adjudication left to the reviewer. These boundaries also apply when optional recovery is disabled.

## P1 and durability review

| Area | Finding and reachability | Correction and evidence |
|---|---|---|
| Explicit identity | **Confirmed.** Explicit references treated ambiguity as a match and allowed sparse token overlap. An identical normalized cause could precede contradictory triggers. | Order conflict checks before exact cause matching. Use exact or strong acceptance only. Exercise opposite applicability, contradictory consequences, and unrelated symbols in `TestExplicitCheckpointConflictingConditions`. The migration rewording fixture and explicit consolidation fixture still pass. [checkpoint.go](../../api/internal/usecase/checkpoint.go) [lifecycle.go](../../api/internal/usecase/lifecycle.go) |
| Finding multiplicity | **Confirmed.** Candidate matching reused the same index, and a checkpoint retraction could cover another finding through approximate identity. Grouping could collapse distinct findings that shared a cause and discard location evidence. | Match one-to-one by default. Explicit consolidation requires distinct checkpoint references, pairwise identity, and compatible evidence. Retraction consumes an exact observation once. The formal path deduplicates identical findings and verifies each remaining location. Worker case I keeps both blockers. [recovery.go](../../api/internal/usecase/recovery.go) [checkpoint.go](../../api/internal/usecase/checkpoint.go) |
| Transactional recovery | **Confirmed.** The model could mutate the live ledger through MCP before the final response validated. | Stage the ledger, scope mutable operations, seal the tool session after process exit, and commit only against a current execution and revision. Rollback retains newly checkpointed observations as unresolved leads and keeps the original findings. Worker case E and the atomic transaction test exercise this. [recovery_state.go](../../api/internal/usecase/recovery_state.go) [review.go](../../api/internal/usecase/review.go) |
| Discovery independence | **Confirmed for continuation inputs.** Recovery shared findings across objectives. Fresh discovery already isolated prior-review rounds. | Evidence continuation receives current requirements and its own inspection scope. Checkpoint and location adjudication receive only related findings. Structured repair has no repository tools. The dedicated history phase retains its own context. `TestRecoveryPromptScopedInputs` and `TestDiscoveryIndependenceMetamorphic` exercise the boundaries. [review_recovery.md](../../api/prompts/review_recovery.md) [crush.go](../../api/internal/usecase/crush.go) |
| Full-output replacement | **Confirmed.** A corrected full output could replace unrelated state. | Preserve the existing schema as the response envelope and merge authorized fields by objective. Location updates can change only coordinates and anchors. Semantics and checkpoint updates retain unrelated findings and coverage. [recovery_state.go](../../api/internal/usecase/recovery_state.go) |
| Budget and progress | **Partially confirmed.** The existing shared counter prevented hidden targeted retries, but preflight preparation was inconsistently charged and one narrow objective could take the combined budget. | Account for metadata, rendering, status, execution and validation within the shared limit. Apply 60-second formatting/location and 90-second checkpoint/semantic limits. Evidence continuation can use the remaining budget. The location resolver must reduce unresolved findings before commit. Coverage uses missing-file/pass counts and machine receipts to measure progress. [recovery.go](../../api/internal/usecase/recovery.go) |
| Telemetry | **Confirmed.** Candidate acceptance counted as success during incremental coverage and recovered work could enter throughput calibration as ordinary discovery. An existing remote review could inherit a regenerated verdict. | Journal discovery time, original and recovered finding counts, incremental progress, per-event invocation and validation states, partial category, distinct final checkpoint dispositions, and replay status. Exclude recovered/replayed attempts from live discovery throughput calibration. Use actual GitHub state on replay. Provider execution beyond a local Crush invocation is observable only when the provider reports usage. [journal.go](../../api/internal/repository/queue/journal.go) [attempts.go](../../api/internal/usecase/attempts.go) [reviewscore](../../api/cmd/reviewscore/eval.go) |
| Publication | **Partially confirmed.** Pre-write lookup and uncertain-write read-back already existed. Lookup could misattribute the recorded outcome; the bot COMMENT fallback skipped a new target check. | Look up the standalone marker for the exact bot and head, require a submitted state, recognize the actual recorded verdict, and recheck revision, eligibility and worker authority before each fallback write. A live PostgreSQL claim and lease are checked synchronously. The reliability fixture covers pending review, stale bot fallback, pre-write lookup failure, inline rejection and uncertain acceptance. [ack.go](../../api/internal/service/github/ack.go) [review.go](../../api/internal/usecase/review.go) [postgres.go](../../api/internal/dedup/postgres.go) |
| Restart and durable scope | **Confirmed.** Discovery receipts and checkpoints are process-local. | Restart uses independent discovery and reconciles any prior submission via the logical delivery marker. A dismissed or differently submitted review is reported as it actually exists. Recovery state and source excerpts are never persisted as portable evidence. [Recovery architecture](REVIEW_RECOVERY.md) |

## Authority flow

```mermaid
flowchart LR
    D[Independent discovery] --> S[Pinned review state and required receipts]
    S --> V[Validate]
    V -->|Bounded unresolved task| R[Private recovery invocation]
    R --> M[Validate scoped changes]
    M -->|Commit authorized changes| S
    M -->|Reject mutations and retain new checkpoint leads| S
    V -->|Incomplete after recovery| P[Partial thread report]
    V -->|Current work complete| H[Isolated historical recheck and location verification]
    H --> F[Mandatory final gate]
    F -->|Incomplete| P
    F -->|Validated snapshot| W[Marker lookup, current target and worker authority]
    W --> G[GitHub formal verdict]
```

## Failure injection

The fixture uses a local repository, a fake Crush subprocess, the production review coordinator and local HTTP endpoints with auto-approval enabled. The four original failures were reproduced at the smallest validator boundary. The end-to-end scenarios exercise the corrected worker.

| Case | Earlier failure mode | Verified worker result |
|---|---|---|
| A. Checkpoint recovery with unread patch | Target setup could erase another file's receipt. | Witness-backed retraction succeeds. The unrelated file stays unread and the worker posts a partial thread report without a formal review. |
| B. Truncated original blocker | Formatting could omit a high finding and publish a clean review. | The repair is rejected and the high finding appears in the partial report. The disabled-recovery variant preserves the same finding without rerunning discovery. |
| C. Partial adjudication | The worker could accept a partial candidate after the initial coverage check. | Partial semantic and location candidates produce no formal review. A valid location-only correction preserves the blocker and requests changes. |
| D. Checkpoint replacement | A high finding could become an unrelated low finding through the same ID. | MCP rejects the update atomically and the original high finding remains in the partial result. |
| E. Failed recovery mutation | A retraction could take effect before malformed output was rejected. | A malformed response rolls back the staged retraction. A timed-out pass keeps its newly checkpointed blocking lead in the partial result. |
| F. Equivalent checkpoint wording | A legitimate refinement could be duplicated or force a partial. | One recovery pass preserves the finding. A separate historical subprocess rechecks a prior deployment-dependent finding and adds it to the same request-changes review. The fixture checks that the historical marker is absent from both discovery and recovery. The PR #318-shaped identity fixture verifies migration wording equivalence separately. |
| G. Multiple categories | Checkpoint recovery could falsely discharge evidence or consume hidden retry calls. | Checkpoint adjudication followed by actual diff delivery takes two calls. The final complete review retains the blocker and requests changes. |
| H. Stale revision | Review data could survive recovery after its comparison changed. | The current-head read cancels the result before a formal write. |
| I. Ambiguous consolidation | A generic finding could absorb distinct blockers. | Both original observations remain in the partial report and there is no formal review. |
| J. Accepted write with lost response | Retrying the write could duplicate the review. | The worker reconciles the approval after the simulated lost response. A new worker with an empty process-local ledger then recognizes the same approval on replay. The fixture observes one write overall. |

## Final path audit

- Every `APPROVE`, complete `COMMENT`, and `REQUEST_CHANGES` originates from `validateFinalReview`. It checks the pinned manifest, current ledger, required files and six passes, explicit completeness, summary and sweep, valid severities, active checkpoint dispositions, preserved fresh findings, and location results. The publisher uses the defensive copy and checks the exact target and worker authority before writing. The confirmed-rejection fallbacks reuse that validated state.
- `PARTIAL` is a PR thread result with its own journal category. It does not create a formal review. It preserves available observations and identifies remaining work or uncertainty.
- `FAILED` keeps the job eligible for administrative retry. Publication uncertainty leaves an advisory and blocks an automatic repeat write. A later retry reconciles the existing logical marker first.
- `CANCELLED` and `SUPERSEDED` use the existing job cancellation context and ownership paths. PostgreSQL checks synchronous claim/lease state as well as its cancellation watcher. Revision or policy changes abort write attempts.
- No recovery path deletes authoritative patch requirements. The only published finding removals are exact deduplication, supported explicit consolidation and scoped checkpoint disproof. Rejected transactions do not change original observations or accepted coverage. Historical reconciliation may add a valid blocker and cannot replace a fresh one.

### Additional findings fixed during review

- Empty or unspecified completeness and explicit unfinished-work fields now fail closed. Duplicate JSON fields cannot alias known keys through ASCII case or Unicode spelling.
- A provider process writing both stdout and stderr preserves its stdout review evidence. A full retry does not discard a nonempty failed response.
- Coverage continuation requires current-session patch delivery even for files whose patches were inline in the previous process. A nonempty API patch that omits reported changed lines falls back to pinned Git.
- In-flight tool writes are sealed before candidate validation. Receipts advance after MCP response delivery, and repeated identical checkpoint updates are idempotent.
- A still-present historical finding without a current match or additional finding cannot silently coexist with a complete clean verdict. Stronger historical severity is not suppressed by a lower-severity fresh match.
- The final gate derives the publication findings from each verified location record. It rejects changed finding content and severity. A missing GitHub patch requires source-backed location verification on the relevant side, including pinned base paths on renames.
- The history decoder rejects duplicate keys and competing review inventories. A rejected evidence continuation retains eligible blocking leads from its complete output as well as those explicitly saved.

## Rollout and remaining limits

Use a canary with deterministic safeguards first and `REVIEW_RECOVERY_ATTEMPTS=0`. Enable two calls and the four-minute shared budget once the canary publication and partial outcomes look correct. Measure actual time, token reporting, blocker preservation, distinctions between partial and failed outcomes, and uncertain publication before adjusting budgets. No configuration variable or migration was added. Roll back optional model calls by setting attempts to zero. The previous image SHA remains a binary rollback option and carries that version's earlier validation behavior.

Provider findings and risk-pass claims still require evaluation with representative human-adjudicated data. Heuristics may leave equivalent sparse findings unresolved. Provenance of a code excerpt does not prove semantic disproof. A failed recovery preserves new leads saved through the checkpoint tool and complete, in-scope blocking findings in a rejected continuation when their required patch was delivered. Output too ambiguous to recover is represented as uncertainty. Receipt tracking cannot prove the model read or understood served bytes.

GitHub submission and current-target verification are separate operations. An external target update can race the final read. Review creation has no remote idempotency transaction, so a write that remains invisible to the bounded marker lookup is uncertain. No process-local inspection or checkpoint state survives replay, lease expiry or restart. Historical deployment assumptions still require repository evidence or human confirmation. These limits govern production readiness independently of passing local fixtures.

## Local performance

Medians of three 200 ms Go microbenchmark runs on the local Intel i7-9750H macOS host.

| Operation | Median time | Allocated bytes/op | Allocations/op |
|---|---:|---:|---:|
| Checkpoint reconciliation with 30 records | 551 µs | 350,452 | 1,772 |
| Candidate validation with 40 findings | 1.25 ms | 632,669 | 4,170 |
| Stage 50 files and 30 checkpoints | 12.0 µs | 25,456 | 43 |
| Track delivery on a 50-file manifest | 69.4 µs | 15,016 | 67 |
| Salvage a truncated response with 40 complete findings | 322 µs | 133,578 | 1,873 |
| Final validation of a clean 50-file review | 10.0 µs | 4,232 | 11 |

An ordinary complete first pass added zero model calls in the worker fixture.
The default maximum is two additional recovery invocations within the shared
four-minute budget, shortened by the job deadline and the per-objective
limits. Recovery adds one metadata read and existing status reporting per
attempt. Formal publication retains its marker and final metadata reads.
Confirmed fallbacks recheck the target, and PostgreSQL adds a synchronous
read of existing claim and queue rows. There are no new persistence tables
or source snapshots. Allocated bytes measure Go benchmark allocation, not
worker resident memory or model/provider cost.

The offline baseline evaluation replayed three synthetic rounds and
reported one missing usage sample and one unadjudicated finding. The
leakage-checked dry run and existing baseline/candidate comparison tests
also passed. These fixtures exercise the evaluator and coordinator contracts.
Production recovery rates and semantic accuracy remain unmeasured.

## Commands and coverage

Build, vet, unit and race gates passed on darwin/amd64 with Go 1.27.5 and the module toolchain, Go 1.25.0. Both runs included isolated PostgreSQL.

| Check | Coverage |
|---|---|
| `go build ./...` and `go vet ./...` | Entire API module |
| `go test -p 1 -count=1 ./...` | Core packages, memory and BoltDB queues, disposable PostgreSQL 18, reviewer fixtures and reviewscore |
| `go test -race -p 1 -count=1 ./...` | Same packages and isolated database, including the production coordinator and claim/lease fixture |
| Focused recovery suite | Four permanent P0 probes, worker cases A–J, PR #318-shaped compatibility, checkpoint isolation, final gate and publication replay |
| Five recovery fuzz properties | 42,595 executions across five short two-worker campaigns, in addition to deterministic CI seeds |
| `reviewscore evaluate` and `reviewscore replay --dry-run` | Checked-in fixture data |
| `git diff --check` | Working-tree whitespace checks |

PostgreSQL ran in a temporary cluster with a private Unix socket. The GitHub
and Crush fixture requests ran locally. No paid model call or production
GitHub write was used for verification.

## Prompt coverage index

| Requested points | Implementation and verification |
|---|---|
| 1–3. Workspace and original reproduction | Read AGENTS.md, preserved the pre-existing working tree and untracked implementation, added the four probes and ran them before behavior changes. See Original P0 failures. |
| 4. Evidence ownership and session isolation | Pinned requirements, complete receipts, content fingerprints, private cursors, contiguous/overlapping delivery, cancellation, and stale-generation checks. Worker A and G and `FuzzRecoveryEvidenceMonotonicity` cover loss, scopes, and invalid commits. A receipt establishes delivery. |
| 5. Formatting and uncertainty | Single-object decoding, schema-aware streaming salvage, exact finding and severity preservation, explicit uncertainty, and partial reporting. Worker B includes disabled recovery and empty provider output. `FuzzMalformedRepairPreservesFindings` and `FuzzRecoveryFindingPreservation` exercise omissions and severity changes. |
| 6. Final publication authority | Manifest, receipts, passes, uncertainty, checkpoints, finding identity, and verified locations are checked after history. Authority includes revision, policy and lease checks. Worker C and H, `TestFinalGateDerivesPayloadFromVerifiedLocations`, and `FuzzFinalApprovalSafety` cover complete, incomplete, cancelled and unsafe results. |
| 7–9. Checkpoint updates, identity and multiplicity | Original observations are immutable. A batch validates before mutation, history and record creation are bounded, IDs alone authorize no match, and claimed consolidations require mutual identity and compatible evidence. Dedicated tests cover duplicate operations, idempotency, unchanged opaque IDs, unrelated updates, verified renames, and severity correction through witnessed disproof plus a separate finding. |
| 10. Transactional recovery | Staged checkpoint, receipt and finding mutations commit only after validation. Worker E, G, and the transaction tests cover malformed and timed-out attempts, preserved original and new leads, cancellation, and late writes. |
| 11–12. Context and scoped updates | Distinct recovery prompt inputs, isolated session directories and restricted MCP. Worker F verifies real historical input reaches only the recheck subprocess. Recovery retains the wire schema and Go enforces a different write scope for each objective. |
| 13–14. Budget, progress and telemetry | Shared attempt/time limits, objective caps, deadline reserve, no hidden retry, invocation/received/validated event fields, candidate progress and actual publication outcome. Prompt-render failure is tested independently of inference. Local invocation and provider usage remain distinct. |
| 15–16. Publication and restart | Verified snapshot, stale-target checks on write/fallback, live lease ownership, exact GitHub marker/state replay, and lost response reconciliation. Worker J creates a new worker for replay. Arbitrary cross-process discovery resumption remains outside the implemented authority model. |
| 17–18. Migration and failure scenarios | PR #318-shaped wording, same-line distinct defects, opposite applicability, witnessed disproof, and active historical deployment recheck. Worker A–J exercises production coordinator boundaries with local HTTP and Crush fixtures. |
| 19. Properties | Fuzz targets cover evidence monotonicity, atomic checkpoint mutations and idempotency, approval eligibility, malformed salvage, and formatting/location finding and severity preservation. Execution isolation is additionally checked with stale-session and cross-execution tests. |
| 20. Performance | Local benchmarks cover 30 checkpoints, 40 findings, a 50-file manifest, salvage, staging and the final gate. The ordinary worker fixture incurs zero recovery invocations. |
| 21. Final audit | See Final path audit and Additional findings fixed during review for the reachable formal/partial/failure/cancellation paths, destructive mutations, and GitHub race boundaries. |
| 22–23. Verification and docs | See Commands and coverage. Recovery architecture, research, evaluation, audit, V2 architecture, README files, AGENTS.md and env examples describe the implemented behavior. |
| 24–26. Configuration, acceptance and report | Existing defaults and config schema are retained. The deterministic safeguards also run at zero recovery attempts. The rollout recommendation, verification report, and production limits are included here. |

## Substantive audit follow-up

Four new worker fixtures were added before changing behavior. The original
worker approved a missing security pass and a missing high-severity sweep
without repository reads. It also remained partial after reading an explicitly
outstanding file and attributed unclassified uncertainty to budget exhaustion.

| Follow-up probe | Required result |
|---|---|
| Missing risk pass with no diff delivery or incomplete inspection scope | Partial thread result, with no formal verdict |
| Missing risk pass with complete current-session delivery | Eligible for complete publication |
| Missing high-severity sweep without diff delivery | Partial thread result |
| Missing high-severity sweep after complete current-session delivery | Eligible for complete publication |
| Named file debt, including a contradictory earlier completion claim | Discharges only after assigned current-session delivery and a completion claim |
| Named pass and opaque uncertainty | A named pass can clear with required delivery. An unrelated file or pass cannot clear opaque uncertainty. |
| Recovery failure explanation | Reports the actual budget, timing, scope, revision, evidence, or progress condition |

A current-session receipt establishes delivery, while the model attests to
inspection and the conclusions it reached. PR-wide risk passes and the sweep
require delivery of the whole reviewable text scope. Recovery retains the
existing local scope cap, so an audit outside that bound stays partial.
