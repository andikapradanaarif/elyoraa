# Review Recovery Research Synthesis

Last verified: 2026-12-20

This document records the recovery-specific research and official engineering
documentation behind the implementation in [REVIEW_RECOVERY.md](REVIEW_RECOVERY.md).
It separates demonstrated results from engineering hypotheses. The broader code
review literature remains in [REVIEW_INTELLIGENCE_RESEARCH.md](REVIEW_INTELLIGENCE_RESEARCH.md).

> **Verification rule:** Claims below come from directly checked primary paper
> pages or official documentation. Commercial product behavior is limited to
> publicly documented behavior; no proprietary internal algorithm is assumed.

---

## 1. Verified primary literature

### 1.1 ALAS — validator isolation and localized repair

- **Source:** Longling Geng and Edward Y. Chang, *ALAS: Transactional and Dynamic Multi-Agent LLM Planning*, [arXiv:2511.03094](https://arxiv.org/abs/2511.03094), November 2025.
- **Demonstrated in its setting:** ALAS separates planning from non-circular validation, keeps a versioned execution log for grounded checks and restore points, and performs localized repair with explicit retry/compensation/loop-guard policies. On job-shop scheduling benchmarks it reports 83.7% success, 60% lower token usage, and 1.82× faster execution under comparable settings.
- **Applicability to elyoraa:** validation of a recovery candidate must be external to the model that generated it; recovery should edit the smallest failing neighborhood while preserving valid work outside it.
- **Setting difference:** ALAS addresses multi-agent scheduling workflows, not untrusted repository content or adversarial prompt-injection conditions.
- **Implementation consequence:** adopted as deterministic Go validators plus narrowly scoped `recoveryObjective`s. elyoraa did not adopt a workflow IR or a general planning database.

### 1.2 COCO — contextual rollback rather than naive retry

- **Source:** Churong Liang et al., *COCO: Cognitive Operating System with Continuous Oversight for Multi-Agent Workflow Reliability*, [arXiv:2508.13815](https://arxiv.org/abs/2508.13815), v1 August 2025, v2 March 2026.
- **Demonstrated/proposed:** the Contextual Rollback Mechanism preserves structured execution snapshots and diagnostics so a restart can use error context rather than discarding state. COCO also uses convergence controls and cross-validation; the paper reports a 6.5% average performance improvement across its benchmarks.
- **Applicability:** continuation must include concise current-attempt state and machine-generated failure diagnostics, not merely repeat the same prompt.
- **Important adaptation:** elyoraa does **not** persist prompt histories, reasoning traces, or raw source content in telemetry. It uses bounded checkpoint records, evidence receipts, validation errors, and attempt-scoped ledger snapshots.
- **Implementation consequence:** adopted context-preserving continuation; rejected unbounded monitoring/rollback infrastructure.

### 1.3 Dual-State Action Pair — deterministic guards around stochastic generation

- **Source:** Matthew Thompson, *The Dual-State Architecture for Reliable LLM Agents*, [arXiv:2512.20660](https://arxiv.org/abs/2512.20660), v1 December 2025, v2 March 2026.
- **Demonstrated/proposed:** couples stochastic generation with deterministic post-condition verification and proposes context refinement, informed backtracking, and escalation. The paper reports diagnostic reliability gains but also warns — using SWE-Bench Pro experiments — that execution recovery is necessary yet insufficient for autonomous software engineering.
- **Applicability:** elyoraa's structured-output, evidence, checkpoint, semantic, location, and target-freshness validators are deterministic guard functions. When guards cannot be satisfied, escalation means an honest partial/human retry, never manufactured approval.
- **Setting difference:** the paper's formal retry model does not include elyoraa's hard webhook/job deadline and external GitHub side effects.
- **Implementation consequence:** adopted bounded validation-driven recovery and explicit no-progress termination.

### 1.4 PGS — property-oriented and structurally minimal feedback

- **Source:** Lehan He et al., *Effective LLM Code Refinement via Property-Oriented and Structurally Minimal Feedback*, [arXiv:2506.18315](https://arxiv.org/abs/2506.18315), June 2025; v2 May 2026.
- **Demonstrated in its setting:** property-oriented, structurally minimal counterexample feedback improves code refinement compared with coarse test-driven feedback; the abstract reports up to 13.4% pass@1 improvement and over 64% repair of initially failing problems.
- **Applicability:** a recovery prompt should contain the exact missing property — for example two file paths, one missing audit pass, a checkpoint conflict, or a parse error — rather than a full transcript or vague instruction to "do better."
- **Setting difference:** PGS evaluates functional code synthesis, not review finding correctness.
- **Implementation consequence:** adopted machine-generated minimal objectives and tightly clipped malformed-output evidence.

### 1.5 Structured reflection for tool failure recovery

- **Source:** Junhao Su et al., *Failure Makes the Agent Stronger: Enhancing Accuracy through Structured Reflection for Reliable Tool Interactions*, [arXiv:2509.18847](https://arxiv.org/abs/2509.18847), September 2025; v3 April 2026.
- **Demonstrated in its setting:** making error diagnosis and correction an explicit structured action improved multi-turn tool-call success and reduced redundant calls on BFCL v3 and the authors' Tool-Reflection-Bench.
- **Applicability:** supports concise evidence-based correction after tool/output failure.
- **Important boundary:** this does not justify unguided self-critique or permission for the model to grade its own final review. Elyoraa uses deterministic validation as the judge and asks the model only to perform a bounded correction task.
- **Implementation consequence:** adopted structured correction tasks; rejected unconditional self-reflection loops.

### 1.6 JSONSchemaBench — constrained decoding is not a complete correctness boundary

- **Source:** Saibo Geng et al., *JSONSchemaBench: A Rigorous Benchmark of Structured Outputs for Language Models*, [arXiv:2501.10868](https://arxiv.org/abs/2501.10868), January 2025; v3 February 2025.
- **Demonstrated:** the benchmark evaluates constrained decoding across 10K real-world JSON schemas and six frameworks, emphasizing coverage, efficiency, and output quality differences.
- **Applicability:** even if a provider or decoder can produce syntactically valid JSON, schema compliance does not establish that files were inspected, evidence is true, or findings are semantically valid.
- **Implementation consequence:** elyoraa does not depend on structured decoding alone. Strict output validation is only the first guard; evidence receipts, checkpoint reconciliation, semantic validation, and location validation remain independent.

### 1.7 Code-review-specific evidence still bounds recovery expectations

The broader review benchmark literature remains essential:

- **CRBugBench** ([arXiv:2610.13668](https://arxiv.org/abs/2610.13668)) found that multi-agent/multi-pass review added only about +2.8% average gain at roughly 3.68× token cost in its setting.
- **MCR-Bench** ([arXiv:2608.27442](https://arxiv.org/abs/2608.27442)) shows that multi-round defect-state tracking is difficult and degrades across rounds.
- **CR-Bench-v2** ([arXiv:2611.02566](https://arxiv.org/abs/2611.02566)) reports low known-defect detection rates even for strong systems on harder defect-centric tasks.
- **Anchoring research** ([arXiv:2608.25869](https://arxiv.org/abs/2608.25869)) shows that prior judgments can structurally bias later judgments in evaluation settings.

**Consequence:** recovery must not become an unconditional multi-pass review system,
must not merge findings merely to improve completion metrics, and must not leak
historical judgments into fresh discovery. It is a local correctness mechanism,
not a recall-maximizing fan-out architecture.

---

## 2. Official engineering documentation and product evidence

| Source | Publicly documented behavior | Relevance and decision |
|---|---|---|
| [Temporal OpenAI Agents SDK integration](https://docs.temporal.io/develop/python/integrations/openai-agents) | Model calls can run as durable Activities that retry without being repeated during workflow replay; agents survive worker restarts. | This is the mature pattern for durable step execution. Elyoraa deliberately did not add a workflow engine because same-process recovery satisfies the highest-priority failure modes and cross-process semantic resumption needs a separately validated versioned journal. |
| [Claude Code Review documentation](https://code.claude.com/docs/en/code-review) | Multiple agents inspect changes and a verification step checks findings before reporting; the product documentation emphasizes that review can miss bugs. | Supports independent verification before publication. Elyoraa does not copy multi-agent fan-out because CRBugBench warns about cost and the public documentation does not disclose internals sufficient for exact replication. |
| [Claude Code checkpoint/rewind documentation](https://code.claude.com/docs/en/commands) | CLI checkpoints support rewinding conversation/code state in an interactive coding tool. | Useful conceptual precedent for checkpointed agent state, but interactive conversational rewind differs from server-side review validation. Elyoraa checkpoints are evidence leads, not full conversational snapshots. |
| GitHub REST behavior (as already documented in [MENTION_AND_PUBLICATION_RELIABILITY.md](MENTION_AND_PUBLICATION_RELIABILITY.md)) | Review creation is not exactly-once from the client's perspective when a response is lost. | Supports hidden publication markers and read-before-repeat reconciliation. |

---

## 3. Mechanism selection matrix

| Mechanism | Research support | Implementation decision | Expected benefit | Cost | Main failure mode | Evaluation |
|---|---|---|---|---|---|---|
| Server-owned checkpoint IDs | ALAS versioned execution state; MCR-Bench lifecycle difficulty | **Enabled** | Stable identity survives wording refinement | negligible | IDs are attempt-local and do not solve cross-process durability | checkpoint unit/concurrency tests |
| Deterministic conservative equivalence | MCR-Bench; anchoring research | **Enabled** | fewer false omissions without biased semantic merging | negligible | ambiguous true equivalents may remain unresolved | PR #318-style fixtures, negative polarity tests |
| Bounded localized recovery | ALAS localized repair; DSAP hierarchy | **Enabled** | complete recoverable work without broad rerun | up to two targeted passes/job | systemic provider failure can waste bounded cost | recovery integration/fault-injection tests, journal cost fields |
| Minimal validation feedback | PGS; structured reflection | **Enabled** | smaller prompts and clearer correction task | lower than full retry | feedback may omit needed context; validator still fails closed | malformed-output and missing-evidence fixtures |
| Unguided self-reflection | overcorrection literature and CRBugBench cost evidence | **Rejected** | unreliable; can inflate false positives or cost | high | model rationalizes or removes inconvenient findings | not used |
| Constrained decoding as sole output guard | JSONSchemaBench | **Rejected as sufficient** | syntax validity only | provider/tool dependent | valid JSON can still be false/incomplete | strict server validators remain |
| Durable workflow engine | Temporal documentation | **Deferred** | strong crash recovery semantics | high operational complexity | migrating semantic model state unsafely could create false confidence | revisit only with versioned journal design and replay tests |
| Publication marker reconciliation | GitHub side-effect reliability practice | **Enabled** | avoids duplicate non-idempotent writes | one bounded read path | marker history can be unavailable or write outcome remains uncertain | publication fault-injection tests |
| Semantic equivalence verifier as separate model call | DSAP informed backtracking; PGS targeted feedback | **Partially adopted** through unified bounded recovery rather than a separate verdict authority | can resolve difficult checkpoint conflicts | model cost and bias risk | verifier may merge distinct defects if unconstrained | explicit-ID/deterministic validation dominates; uncertain results unresolved |

---

## 4. Engineering hypotheses requiring production measurement

The implementation is justified architecturally, but these are **not** measured
production outcomes yet:

1. Targeted recovery should reduce preventable partial reviews compared with
   whole-run retry/manual re-review.
2. Recovery token cost should be lower than complete rediscovery for localized
   evidence or checkpoint failures.
3. Checkpoint IDs should reduce duplicate leads caused by wording refinement.
4. Conservative ambiguity may trade a small number of avoidable partials for a
   lower false-merge rate.
5. Summary-only publication should preserve recall/verdict correctness without
   increasing noisy file-level comments.

Measure these through `reviewscore` replay, labeled historical fixtures, and
production attempt telemetry. Do not treat synthetic deterministic tests as
proof of live-model quality improvement.

---

## 5. Non-goals informed by research

- No unconditional multi-agent review fan-out.
- No model-owned authority to erase findings, lower severity, or approve.
- No hidden historical-review context in fresh discovery.
- No persistence of private reasoning traces or full provider transcripts.
- No blind repetition of non-idempotent GitHub writes.
- No claims that recovery proves complete defect detection.



## Evidence and evaluation boundary

The implementation treats formatting repair as representation recovery. A
truncated finding inventory remains uncertain, even if a model can produce
schema-valid JSON. Continuation uses fresh source context and staged work
products, with previous judgments exposed only during scoped adjudication.
Delivery receipts and preserved findings are measurable safety properties.
Defect detection, disproof accuracy, and the production partial-review rate
require human-adjudicated evaluation. See [the architecture](REVIEW_RECOVERY.md).
