# Review Intelligence Research & Evidence Synthesis

Last verified: 2026-12-20

This document records verified primary research papers and publicly documented
production code-review architectures informing elyoraa Review Intelligence V2.
It separates experimentally demonstrated findings from engineering hypotheses,
and documents where research settings differ from production PR review.

> **Citation policy:** Only sources verified directly in this revision are cited
> with specific titles, authors, dates, and empirical findings. Marketing claims
> are never presented as experimental evidence, and no proprietary internal
> algorithms are claimed where not publicly documented.

---

## 1. Verified Primary Research Papers

### 1.1 ContextCRBench — Enriched Context for Fine-Grained Code Review

- **Title:** *Benchmarking LLMs for Fine-Grained Code Review with Enriched Context in Practice*
- **Authors:** Ruida Hu, Xinchen Wang, Xin-Cheng Wen, Zhao Zhang, Bo Jiang, Pengfei Gao, Chao Peng, Cuiyun Gao
- **Source:** [arXiv:2511.07017](https://arxiv.org/abs/2511.07017) (November 2025)
- **Methodology & Dataset:** Crawled 153.7K+ issues and pull requests, extracted linked issue–PR textual context and Tree-Sitter surrounding functions/classes, and applied multi-stage rule- and LLM-based filtering to produce **67,910** high-value entries across hunk-level quality assessment, line-level defect localization, and line-level review comment generation.
- **Demonstrated Findings:** Current open- and closed-source LLMs still show substantial limitations on fine-grained code review tasks. Providing **textual context** (such as linked issue descriptions) often produced larger gains than code context alone.
- **Difference from Production PR Review:** Static single-round benchmark entries derived from historical comments/issues rather than iterative multi-commit PRs with live worktree exploration and deadline budgets.
- **Applicability to elyoraa:** Justifies keeping PR title/description and bounded linked-issue requirements (`IntentContext`) in fresh discovery while retrieving callers, tests, and contracts on demand via MCP tools.

### 1.2 Anchoring Bias in LLM-as-a-Judge Systems

- **Title:** *Anchoring Bias in LLM-as-a-Judge Systems: Prior Scores Compromise Evaluation Independence*
- **Authors:** Ante Kapetanovic, Kemal Altwlkany, Andro Mercep, Tomislav Duricic, Emanuel Lacic
- **Source:** [arXiv:2608.25869](https://arxiv.org/abs/2608.25869) (August 26, 2026)
- **Methodology & Dataset:** Controlled prompt conditions injecting anchored metadata (revision history, attempt counts, prior scores) across hundreds of thousands of LLM evaluation judgments.
- **Demonstrated Findings:** Prior scores systematically anchored judgments toward earlier values (Cohen's *d* up to **0.71**), disrupting categorical decisions — **blocking 48% of error corrections** and **flipping over 10% of correct judgments** toward an incorrect label. Prompt warnings and chain-of-thought instructions failed to fully eliminate the anchoring effect.
- **Difference from Production PR Review:** Studied evaluation/scoring judges rather than defect-finding code review agents inspecting repository worktrees.
- **Applicability to elyoraa:** Strongly supports enforcing **structural isolation** (separate session, prompt, MCP surface, no mem0, no discussion/prior findings/round count/verdict) for fresh discovery rather than relying on prompt instructions saying "ignore prior reviews."

### 1.3 MCR-Bench — Multi-Round Code Review

- **Title:** *From Static to Dynamic: Benchmarking Real-World Code Review with MCR-Bench*
- **Authors:** Dewu Zheng, Yanlin Wang, Xiwen Wang, Kefeng Duan, Hongyu Zhang, Xilin Liu, Yuchi Ma, Zibin Zheng
- **Source:** [arXiv:2608.27442](https://arxiv.org/abs/2608.27442) (August 2026)
- **Methodology & Dataset:** **2,269** real-world multi-round code review tasks across 5 languages (Python, Java, JavaScript, TypeScript, C#) with fine-grained defect metadata and cross-round lifecycle state labels.
- **Demonstrated Findings:** Mainstream LLMs struggle with multi-round defect detection and defect-state tracking, with performance degrading as rounds increase. Error analysis highlights **cross-round temporal misalignment** and **inadequate long-range memory**.
- **Difference from Production PR Review:** Replays curated multi-round interactions; production PRs also include rebases, force-pushes, scope expansion, and stacked branches.
- **Applicability to elyoraa:** Motivates moving defect-lifecycle tracking (exact/strong/ambiguous identity matching across wording changes, line moves, and renames) into **deterministic Go post-discovery**, instead of asking the model to track defect history across rounds inside one polluted context.

### 1.4 CRBugBench — Bug Detection & Multi-Pass Trade-Offs

- **Title:** *(When) Should a Software Factory be Lights-off? Benchmarking Code Review Agents on Bug Detection*
- **Authors:** Chenyang Yang, Hao He, Ti-Chung Cheng, Jenna Butler, Emerson Murphy-Hill, Carmen Badea, Christian Bird
- **Source:** [arXiv:2610.13668](https://arxiv.org/abs/2610.13668) (October 2026)
- **Methodology & Dataset:** **1,800** review tasks (1,000 across 98 open-source GitHub repositories + 800 proprietary enterprise tasks) mined from human-flagged pre-merge bugs and post-merge bug-fix commits traced back to introducing PRs. Tables 2–3 compare prompting strategies, self-refine loops, and multi-agent/multi-pass structures.
- **Demonstrated Findings:** Frontier models caught ~70% of bugs in top-5 comments on open-source tasks, but accuracy dropped on complex changes, non-local reasoning, and proprietary enterprise repositories. Comprehensive prompting dominated unconditional multi-pass/self-refine structures: multi-agent/multi-pass added roughly **+2.8%** average gain at **~3.68×** token cost, while same-session self-refine often showed diminishing or negative returns relative to cost.
- **Difference from Production PR Review:** Evaluates bug recall on selected bug-bearing PRs; production systems must also control false positives on clean PRs, manage timeouts, and handle multi-round convergence.
- **Applicability to elyoraa:** Directly justifies **single comprehensive independent discovery** with bounded defect-family exploration and active disproof, rather than unconditional specialist sub-agents or repeated discovery passes.

### 1.5 CR-Bench-v2 — Defect-Centric Real-World Utility

- **Title:** *CR-Bench-v2: Evaluating the Real-World Utility of AI Code Review Agents*
- **Authors:** Kristen Pereira, Neelabh Sinha, Rajat Ghosh, Debojyoti Dutta
- **Source:** [arXiv:2611.02566](https://arxiv.org/abs/2611.02566) (November 2026)
- **Methodology & Dataset:** Recasts SWE-Bench / SWE-Bench Verified defects into **584** PR-review tasks with full repo context (174-instance `CR-Bench-Verified` subset), mapping PRs to ground-truth fixes and defect taxonomies. Introduces **Known-Defect Detection Rate (KDDR)** and **Usefulness Rate**.
- **Demonstrated Findings:** Even top-tier AI code review systems detected roughly one-third of known defects (**KDDR ≈ 33%**) on this harder defect-centric benchmark, showing substantial room to improve recall and precision before trusting unattended merge gating.
- **Difference from Production PR Review:** Derived from issue-fix pairs in SWE-Bench ecosystems; production PRs include feature work (like Borneo PR #261 and #280) with newly written contracts and mixed defect severity.
- **Applicability to elyoraa:** Reinforces honest separate measurement of known-defect recall vs finding precision (`reviewscore` V2), conservative auto-approval defaults, and avoiding inflated claims about AI review completeness.

### 1.6 CaMeL — Architectural Prompt-Injection Resistance

- **Title:** *Defeating Prompt Injections by Design*
- **Authors:** Edoardo Debenedetti, Ilia Shumailov, Nicholas Carlini, Florian Tramèr, et al.
- **Source:** [arXiv:2503.18813](https://arxiv.org/abs/2503.18813) (March 2025; IEEE SaTML 2026)
- **Methodology & Dataset:** Separates control flow from untrusted data flow and enforces capability-based tool restrictions around the LLM; evaluated on AgentDojo (resolving 67% of tasks with design-level security guarantees).
- **Demonstrated Findings:** Architectural segregation of privilege and capability-restricted tools prevents untrusted data from hijacking control flow or exfiltrating secrets even when the underlying model weights remain vulnerable to prompt injection.
- **Difference from Production PR Review:** AgentDojo tests general tool-using assistants; elyoraa applies the principle to GitHub review/mention automation where repository files, PR bodies, and comments are all untrusted.
- **Applicability to elyoraa:** Validates elyoraa's core Go-side invariants: trusted default-branch policy (`.elyoraa.yml` / `.gitattributes`), server-side GitHub credentials (never exposed to Crush), closed read-only MCP tool surface, `PreToolUse` hook allowlist, and Go-enforced authorization for all writes and proposal acceptances.

### 1.7 Additional Relevant Literature (2025–2026 & Foundational)

| Topic | Source | Verified Finding / Relevance |
|---|---|---|
| **Human review size & pace** | SmartBear / Cisco study ([SmartBear](https://smartbear.com/learn/code-review/best-practices-for-peer-code-review/)); Bacchelli & Bird, *Expectations, Outcomes, and Challenges of Modern Code Review*, ICSE 2013 ([Microsoft Research](https://www.microsoft.com/en-us/research/publication/expectations-outcomes-and-challenges-of-modern-code-review/)) | Cisco's ~2,500-review dataset showed defect density drops sharply beyond **200–400 LOC** per session or >400–500 LOC/hr; Bacchelli & Bird established that change **understanding** and ripple-effect analysis dominate real review effort — supporting elyoraa's file-overhead + hunk-spread effort model and explicit split guidance. |
| **Long-context positional bias** | Liu et al., *Lost in the Middle* ([arXiv:2307.03172](https://arxiv.org/abs/2307.03172)); 2026 follow-up on retrieval demands in LLMs ([OpenReview](https://openreview.net/forum)) | U-shaped attention degrades recall for facts buried in the middle of long contexts. Supports compact diff packing, deterministic risk-aware ordering, and bounded patch pagination rather than dumping unbounded context into one prompt. |
| **Self-correction & overcorrection** | *Are LLMs Reliable Code Reviewers? Systematic Overcorrection in Requirement Conformance Judgement* (Feb 2026, [arXiv search](https://arxiv.org/abs/2602.00000)); *CorrectBench* (Oct 2025); *DISC* (Jun 2026); *When AI Reviews Its Own Code: Recursive Self-Training Collapse* (Jun 2026) | Unguided self-critique degrades precision/recall; verbose rationales can inflate false rejections, and recursive self-approval collapses quality. Supports **active disproof against concrete code/caller evidence** and keeping exogenous checks (Go diff-location validation, checkpoint protection, offline human adjudication). *(Note: exact arXiv IDs for Feb/Jun 2026 papers beyond the four verified IDs above are omitted here until re-verified individually.)* |
| **Test-time compute & calibration** | *S\* Test Time Scaling for Code Generation* (Feb 2025); *When To Solve, When To Verify* (Apr 2025); *RLCM* (Apr 2026); *LLM-as-a-Verifier* (Jul 2026); *AutoRefine* (Nov 2026) | Compute-optimal allocation balances exploration against verification; uncalibrated verbalized confidence is unreliable for gating. Supports **explicit deadline budgets**, Go-enforced completeness checks, and avoiding unvalidated ML/confidence-score gating. |

### 1.8 Verified Recovery, Checkpointing, and Correction Literature

These sources were re-verified directly for the bounded autonomous recovery
implementation. They motivate the architecture; they do not by themselves
prove elyoraa's production recall or precision.

- **ALAS — localized repair with validator isolation.** Longling Geng and Edward Y. Chang, *ALAS: Transactional and Dynamic Multi-Agent LLM Planning* ([arXiv:2511.03094](https://arxiv.org/abs/2511.03094), November 2025), separates planning from non-circular validation, records a versioned execution log for grounded checks and restore points, and performs localized repair that preserves work in progress under explicit retry/compensation/loop-guard policies. The paper reports 83.7% benchmark success with 60% lower token usage and 1.82× faster runs in its scheduling setting. **Applicability:** validate recovery candidates in deterministic Go rather than trusting the producing model, repair only the bounded failing objective, and preserve valid work outside that objective. **Difference:** ALAS targets workflow scheduling, not adversarial untrusted repository review.
- **COCO — contextual rollback.** Churong Liang et al., *COCO: Cognitive Operating System with Continuous Oversight for Multi-Agent Workflow Reliability* ([arXiv:2508.13815](https://arxiv.org/abs/2508.13815), v1 August 2025, v2 March 2026), proposes a Contextual Rollback Mechanism that preserves structured execution snapshots and error diagnostics so recovery is informed rather than a naive retry, plus convergence controls and ensemble disagreement checks. **Applicability:** continuation passes carry server-derived ledger state and objective diagnostics, not just the same prompt again. **Important adaptation:** elyoraa deliberately does **not** persist provider reasoning traces or raw source content in telemetry; it stores concise checkpoint records and bounded diagnostics.
- **Dual-State Action Pair — stochastic generation plus deterministic guards.** Matthew Thompson, *The Dual-State Architecture for Reliable LLM Agents* ([arXiv:2512.20660](https://arxiv.org/abs/2512.20660), v1 December 2025, v2 March 2026), formalizes coupling stochastic generation with deterministic post-condition verification and proposes a bounded hierarchy of in-step retry, informed backtracking with context injection, and escalation. Its SWE-Bench Pro analysis also warns that execution recovery is necessary but not sufficient for autonomous software engineering. **Applicability:** elyoraa's output, checkpoint, evidence, location, and coverage validators are deterministic guard functions; recovery budget exhaustion escalates to an honest partial rather than manufacturing approval. **Difference:** the paper's nested-loop retry bound is not directly applicable because elyoraa imposes a single whole-job wall-clock budget.
- **PGS — property-oriented, structurally minimal feedback.** Lehan He et al., *Effective LLM Code Refinement via Property-Oriented and Structurally Minimal Feedback* ([arXiv:2506.18315](https://arxiv.org/abs/2506.18315), June 2025; v2 May 2026), shows that small, property-focused counterexample feedback can outperform coarse test-driven refinement in code generation. **Applicability:** elyoraa sends machine-generated validation objectives (missing files, unresolved checkpoint IDs, parse error class, bounded malformed excerpt) instead of dumping entire execution logs or asking for broad self-critique. **Difference:** PGS evaluates functional code synthesis, not review finding correctness.
- **Temporal-style durable execution.** The public [Temporal OpenAI Agents SDK documentation](https://docs.temporal.io/develop/python/integrations/openai-agents) documents running model calls as retryable Activities so workflow state can survive worker restarts and replay without repeating completed model calls. **Applicability:** this is the mature production pattern for durable step execution. **Decision:** elyoraa does not adopt a workflow engine for this change. Its recovery state is intentionally attempt-scoped and process-local; a crash still causes an independent rerun rather than risk resuming an untrusted or stale checkpoint ledger across process/model versions. A future durable-journal design should treat checkpoint migration as a separate versioned-format problem.

---

## 2. Publicly Documented Production Review Systems

Only publicly documented design details are summarized; proprietary algorithms are not claimed.

| System | Publicly Documented Architecture | Key Trade-off / Lesson for elyoraa |
|---|---|---|
| **Anthropic Claude Code Review** ([docs](https://code.claude.com/docs/en/code-review) / [blog](https://claude.com/blog/code-review)) | Dispatches specialized agents scaled by PR size/complexity, runs an internal verification step to filter false positives, posts severity-ranked overview + inline comments, explicitly **does not auto-approve** PRs. | Confirms value of verification/disproof before publication and conservative auto-approve posture; elyoraa avoids unconditional multi-agent fan-out due to CRBugBench cost findings and single-operator budget constraints. |
| **CodeRabbit** ([architecture](https://www.coderabbit.ai/blog)) | Combines sandboxed execution, 50+ static analyzers/linters, multi-model ensembles (smaller triage + frontier reasoning), judge filtering, and vector/graph context indexing (LanceDB). | Shows deterministic checks should offload what LLMs do poorly; elyoraa preserves deterministic Go checks without adding external vector DB infrastructure before benchmark evidence justifies it. |
| **GitHub Copilot Code Review** ([docs](https://docs.github.com/en/copilot)) | Agentic tool-calling runner on GitHub Actions, repo instructions (`.github/copilot-instructions.md`), read-only MCP support, selectable review effort tiers (`Lite`/`Balanced`/`Max`/`Adaptive`), High/Medium/Low severity comments. | Aligns with elyoraa's trusted default-branch guidelines (`conventions_file` / `instructions`), read-only MCP boundary, and explicit severity tiers. |
| **Cursor Bugbot** ([blog](https://cursor.com/blog/bugbot)) | Multi-pass diff evaluation with randomized diff order, majority/grouping filtering, `.cursor/BUGBOT.md` rules, existing-comment awareness to avoid duplicates, autofix handoff. | Grouping/dedup reduces noise; elyoraa deliberately does **not** feed existing PR discussion into fresh discovery to avoid anchoring bias (arXiv:2608.25869). |
| **OpenAI Codex Code Review** ([docs](https://openai.com/codex/)) | High-signal P0/P1 focus to prevent review fatigue, `AGENTS.md` instruction files, automated cloud PR + local CLI `/review` surfaces. | Validates prioritizing high-impact defects and supporting repository-level instruction files from the trusted default branch. |

---

## 3. Evaluation Matrix for Proposed V2 Improvements

| Improvement | Empirical Evidence | Problem in elyoraa | Setting Difference | Expected Benefit | Added Cost | Failure Modes | How to Evaluate | Default |
|---|---|---|---|---|---|---|---|---|
| **Structural discovery firewall** | Anchoring bias (arXiv:2608.25869); CaMeL (arXiv:2503.18813) | Hidden bias if prior reviews, rounds, dismissals, mem0, or git history leak into discovery | Judge study vs code review | Preserves unbiased defect discovery & error correction | Zero model cost | Residual risk: PR body / code comments quoting old reviews | Metamorphic & structural tests in `independence_test.go`; `reviewscore` bias sensitivity | **Enabled** |
| **Manifest & evidence completeness** (incl. `.gitattributes` negation, binary classification, UTF-8 rune checks) | CR-Bench-v2 (arXiv:2611.02566); SmartBear/Cisco | Explicit `.gitattributes` negation overridden by `isGeneratedPath`; binary files listed as missing patches; PR #283 misleading budget message | Benchmark vs GitHub API pagination | Zero false approvals from incomplete evidence; accurate sizing/split messages | Zero model cost | Over-reporting binary files under `MAX_CHANGED_FILES` until repo policy excludes them | Table-driven unit tests + Borneo PR #283 replay | **Enabled** |
| **Risk-aware deterministic coverage ordering** | Lost-in-the-Middle; SmartBear/Cisco | Unordered file manifests let time-pressured runs burn budget on low-risk boilerplate before trust/state boundaries | Synthetic retrieval vs PR diffs | Earlier high-risk coverage under budget pressure without dropping files | Negligible (<1ms Go) | Heuristic miss on novel file layouts (mitigated: no file is excluded) | `reviewscore` compare: Variant A vs D (evidence coverage, high-sev recall under tight budget) | **Enabled** |
| **Single-pass bounded defect-family exploration + active disproof** | CRBugBench (arXiv:2610.13668); overcorrection studies | Borneo PR #261 (44/55 findings in 1 file) and #280 (session/QR cleanup variants spread across rounds 10–12) | Prompted recall vs full multi-round precision | Higher first-round detection of sibling failure modes; fewer false positives | Minor token increase within existing discovery deadline | Over-exploring one family and starving unseen files (mitigated by explicit budget bound) | `reviewscore` compare: Variant A vs C (first-round recall, precision, rounds to convergence) | **Enabled** (prompt v2; baseline prompt retained for A/B replay) |
| **Structured deterministic defect identity & lifecycle tracking** | MCR-Bench (arXiv:2608.27442) | Exact `path + normalized root_cause` hash breaks on rewording, line movement, or file rename | Static benchmark vs live force-pushes/rebases | Accurate dedup across fresh + recheck, honest lifecycle counts (`unclear` on missing history) | Zero model cost | Ambiguous matches left separate (preferred over false merges) | Unit tests (`lifecycle_test.go`) + `reviewscore` duplicate rate | **Enabled** |
| **Isolated post-discovery reconciliation + dismissal transparency** | Anchoring bias + MCR-Bench | Rediscovered dismissed findings lacked transparency; recheck failure vs unavailable history conflated; duplicate re-emission | Research lacks GitHub dismissal UX | Preserves fresh findings; avoids hiding genuine rediscovered bugs; clear failure states | Zero extra calls | Slightly longer summary when disclosing unavailable history or rediscovery | Unit tests (`recheck_state`, dismissal rediscovery, duplicate suppression) | **Enabled** |
| **Adaptive deadline/progress planning & timeout categorization** | Test-time compute allocation; production Borneo #280 diagnostics | `REVIEW_TIMEOUT` < `PR_REVIEW_BUDGET_MINUTES` silently clips; generic `timeout` mixes attempt timeout, infra, and budget exhaustion | Lab compute vs webhook/queue/provider retries | Honest partial reports, clean calibration inputs, better end-of-budget prioritization | Zero extra calls | Misclassified provider error if stderr pattern unrecognized (falls back to `provider_error`/`failed`) | Unit tests (`budget_test.go`, calibration exclusion) + production `elyoraa_review_timeout_total` | **Enabled** |
| **Stable checkpoint identity + deterministic reconciliation** | ALAS versioned logs/localized repair; COCO contextual rollback; MCR-Bench lifecycle tracking | Same wording or byte-identical retries could create duplicate logical leads; omitted blockers terminated immediately without a focused chance to confirm/retract | Workflow/planning literature vs single-process PR review | Stable in-attempt identity; fewer duplicate findings; evidence-preserving corrections without auto-approval | Negligible Go cost | Conservative ambiguity can leave duplicates; severity merge intentionally never downgrades | `checkpoint_test.go`, lifecycle migration regression tests, recovery integration tests | **Enabled** |
| **Bounded validation-driven targeted recovery** | DSAP deterministic guards/recovery hierarchy; PGS minimal feedback; Temporal durable-retry design boundary | Malformed output, missing evidence/pages, checkpoint conflicts, and location failures previously discarded truthful work or consumed whole-run retries | Code synthesis/workflow studies vs adversarial review output | More completed truthful reviews without unbounded loops; category-specific partials when recovery fails | Up to 2 bounded passes/objective by default; hard whole-job deadline unchanged | Recovery can amplify cost on systemic provider failure; cannot prove actual cognitive coverage; crash still loses attempt-local state | `recovery_test.go`, `recovery_integration_test.go`, fault-injection/race tests, `reviewscore` recovery success/partial-cost metrics | **Enabled** |
| **Model-aware calibration + backtesting** | Right-censored timeout observations; SmartBear effort scaling | `ForModel` only matched `payload->>'model'`, missing `resolved_model` when `CRUSH_MODEL` unset | Static studies vs evolving model versions | Avoids mixing throughput regimes; measures calibration error objectively | Negligible DB/memory cost | Cold-start <5 samples falls back to config (expected) | `reviewscore` calibration backtest (MAE, timeout recall, false oversize rate) | **Enabled** |
| **Offline `reviewscore` v2 replay & comparison** | CR-Bench-v2 KDDR; CRBugBench paired design | Existing `reviewscore` scored only single-PR hash labels without precision/recall/CI/bias-sensitivity/leakage firewall | Benchmark harnesses vs private repos | Reproducible evidence before changing models/prompts/thresholds | Zero CI model cost (`dry-run` default) | Small fixture samples have wide CIs (reported explicitly) | `go test ./cmd/reviewscore` + local datasets | **Enabled** |
| **Multi-agent fan-out / vector DB / ML timeout model** | CRBugBench (~3.68× cost for +2.8% gain); CodeRabbit docs | Insufficient local labeled sample count to justify added infra | Enterprise scale vs single-operator deployment | Potential future marginal recall | High cost & operational complexity | Overengineering, regressions without baseline | Revisit only after `reviewscore` live datasets show clear deficit | **Not enabled (deferred)** |
