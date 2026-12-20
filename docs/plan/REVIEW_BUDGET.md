# Review budget and independence

> **Review Intelligence V2 update (2026-12-20):** See [REVIEW_INTELLIGENCE_V2.md](REVIEW_INTELLIGENCE_V2.md), [REVIEW_INTELLIGENCE_RESEARCH.md](REVIEW_INTELLIGENCE_RESEARCH.md), [REVIEW_RECOVERY.md](REVIEW_RECOVERY.md), and [REVIEW_EVALUATION.md](REVIEW_EVALUATION.md) for verified citations, risk-aware coverage ordering, explicit `.gitattributes` negation, binary-file separation, deterministic defect-lifecycle matching, timeout taxonomy, bounded recovery, and `reviewscore` V2.

## Why this workflow

[ContextCRBench](https://arxiv.org/abs/2511.07017) found useful gains from
textual context in fine-grained review. Keep PR intent and the diff, then
retrieve callers, tests and contracts when they can confirm or disprove a
specific concern. Check the six risk categories together for related changes.

[Research on anchoring in LLM judges](https://arxiv.org/abs/2608.25869)
found that prior scores can influence independent judgments. That study
concerns evaluation tasks. Applying the principle to code review is a design
choice. Every fresh run sees the current PR without the trigger, discussion,
mem0 or previous review. Git access during discovery is limited to
single-path cumulative diffs and file content at the pinned base and head.
The server does not supply the PR author or permit log and blame queries.
The description or repository can still quote old feedback.
Only the separate reconciliation session receives previous findings. It can
add findings and statuses but cannot remove fresh comments.

## Incremental reviews

[MCR-Bench](https://arxiv.org/abs/2608.27442) describes the difficulty of
tracking defects across revisions. [CRBugBench, Tables 2–3](https://arxiv.org/html/2610.13668v1)
reports model-dependent returns from extra passes. Elyoraa uses one full
discovery session and applies incremental analysis during reconciliation.
This removes a redundant screening session on clean re-reviews. An obvious
blocker still goes through the full discovery pass. Retries can add calls.

```mermaid
flowchart TD
    A[Pin head and fetch PR] --> B[Independent full review]
    A --> C[Fetch recent bot verdicts and inline comments]
    B --> D{Coverage and evidence valid?}
    D -->|No| E[Partial result or failure]
    D -->|Yes| F[Select prior findings and build fix diff]
    C --> F
    F --> G[Recheck selected findings in isolation if any]
    G --> H[Validate merged findings and refresh PR metadata]
    H --> I{Revision still current?}
    I -->|Yes| J[Post verdict on pinned SHA]
    I -->|No| K[Skip stale verdict]
```

- Discovery uses the cumulative manifest. When the patch exceeds
  `MAX_PATCH_BYTES`, use manifest indices to avoid duplicate path headers.
  Select the smallest complete non-generated patches that fit and emit them
  in manifest order. List omitted files for targeted inspection. No review
  marker is needed on older PRs.
- Omitted text changes require a scoped diff. Serve cached GitHub hunks or
  request the pinned Git diff when hunks are absent. Track contiguous
  64 KiB pages per attempt. Cache the most recent scoped local diff up to 1 MiB. Larger local diffs stay incomplete. A skipped page, failed read or truncated local
  Git result leaves coverage incomplete. Generated paths and zero-churn
  entries without hunks still require the manifest audit. The six checks
  and depth of reasoning are self-reported. The receipt records bytes served.
- In an offline replay of Borneo PR 261 at head `265f3350`, the conventional
  headers and patches measured 101,113 bytes. The numbered representation
  measured 99,905 bytes and retained all 12 patches byte for byte. This
  measures input packing only. Production recall and time to approval
  require a separate replay with a fixed model.
- The history reader matches the exact configured bot login. It samples
  up to four pages of reviews starting with the first page and then working
  backwards from the last. It considers up to ten recent verdicts and the
  newest 300 inline comments. On overflow, it also requests the latest
  change-request review's own comments. Latest findings can include up to
  three recent replies each. The history window can miss older context.
- The latest findings take priority. When the last reviewed commit is an
  ancestor, include up to five older examples, one per modified PR path,
  within the same 30-finding limit. Compare exact path and text to suppress
  repeats. Older claims must still be verified against current code. A
  rewritten branch falls back to the latest findings without a fix diff.
- Only include the fix diff when all paths are ordinary modifications on
  the current manifest, pass path filtering, and the complete patch fits
  both 32 KiB and the configured patch limit. A missing diff does not
  remove latest findings. The recheck can inspect the worktree directly.
- Compare `independent review finished` and `review reconciliation finished`
  by job key. Prompt bytes exclude CLI instructions and tool results.
  The final metadata read narrows the publication race. It is separate
  from GitHub's write, which still pins the commit.

## Early effort estimate

The [estimator](../../api/internal/usecase/size.go) counts raw additions
and deletions separately from the effort used to route the job. The weights
below are starting heuristics chosen for this implementation. The cited
studies do not establish their numerical values.

- Exclude generated, vendored and ignored paths from the estimate. The
  worker also checks repository Linguist attributes.
- Count a rename without content changes as 10 equivalent lines.
- For Markdown and reStructuredText with a supplied patch and no recognized
  code fence or code directive, use one third of churn rounded up, with a
  minimum of 10. Missing patches get the ordinary estimate.
- For other files use at least 40 equivalent lines per file. Add 10 to raw
  churn per additional diff hunk, up to 40 extra, before applying the floor.
- A repeated byte-identical patch with both additions and deletions and at
  most 10 changed lines costs at most 20 for each subsequent copy.

Divide total effort by the calibrated rate and round up to whole minutes.
The worker keeps the enqueue rate so rounding cannot compound. Only the
attempt journal supplies calibration samples. Filter by repository and
configured model, then try the same model globally, then the configured
rate. Pin `CRUSH_MODEL` when switching providers. With an implicit model
the latest available reported model is a hint until another run completes.
Read at most 60 records per lookup and use at most 30 eligible samples.
Five completed reviews supply a median clamped to 30–400 equivalent lines
per minute. Repeated reviews of one revision are independent observations.

A timeout gives a lower bound on required time. It supplies no completed
throughput sample. Count it as time pressure, along with partial coverage
that used at least 80% of the configured routing budget in the last discovery
attempt. With at least five eligible samples and at least two pressure
events, lower the baseline rate by their percentage of eligible runs, capped
at 25%. Keep the 30-unit floor unless the fallback is already lower.
The thresholds are initial engineering choices. Incomplete manifests,
provider errors, cancellations and missing evidence do not contribute.
A history lookup failure leaves the previous estimate in place.

The estimator does not infer semantic complexity or count provider tokens.
Compare estimated and actual fresh-pass minutes across file counts, patch
types and timeouts before tuning the weights. The [routing tests](../../api/internal/usecase/effort_test.go)
pin example decisions and the explicit-review bypass.

## What happens under pressure

The size gate estimates effort. REVIEW_TIMEOUT bounds the whole job.
The following defaults are engineering choices to evaluate locally.

- Reserve 10% of remaining time, capped at one minute, for publication.
  History lookup overlaps discovery and uses COMMENT_TIMEOUT. Waiting
  for history and reconciliation share at most 20% of the job timeout,
  capped at three minutes and limited to time left before that reserve.
- Tell Crush the available seconds. Remind it after five repository calls
  without a checkpoint and ask for final output in the last 30 seconds.
  Small reviews can skip checkpoints.
- A checkpoint stores changed paths and up to 30 model-reported findings
  in this process. The server issues attempt-scoped checkpoint IDs
  (`cp_0001`, …); byte-identical redelivery is idempotent, replacement content
  updates the record, and retraction requires concrete code evidence. No
  GitHub write happens during the model run. Final JSON can confirm one or
  more records by ID. Ambiguous or omitted unretracted blockers trigger
  deterministic reconciliation plus bounded checkpoint recovery rather than
  immediate loss of all work.
- Structured-output, checkpoint, evidence, coverage, semantic, and unsafe
  location failures use validation-driven continuation passes. The default
  cross-objective budget is `REVIEW_RECOVERY_ATTEMPTS=2`, each pass is capped
  by `REVIEW_RECOVERY_TIMEOUT=4m`, and the enclosing `REVIEW_TIMEOUT` remains
  a hard ceiling. A repeat continuation requires measurable durable progress;
  broad or impossible objectives fail closed. Superseded jobs discard
  progress. A server crash or failure before the first checkpoint can still
  lose work.
- Recovery cost is recorded separately from the original independent pass in
  the attempt journal. If no candidate passes the ordinary validators, the
  result is a category-specific partial comment or failure — never an
  approval. A failed run with saved work stops blind whole-run retrying when
  recovery is enabled because retrying the same broad prompt would spend
  substantially more without targeting the validation defect.
- Without saved work, skip a retry if backoff would leave less than a
  quarter of an attempt or 30 seconds, whichever is smaller. Recognized
  permanent quota and context errors stop immediately.
- Incomplete reviews remain failed or partial for manual retry and never count
  as completed work. Coverage is model-reported. The server checks the paths,
  categories, and evidence receipts but cannot establish how thoroughly they
  were inspected.

## How to evaluate

Replay identical pinned base/head pairs with the same model, time budget
and provider settings. Include clean PRs, oversized patches and second
reviews with both fixed findings and unrelated new bugs. Use human-adjudicated
defects, hide the workflow identity from adjudicators, and repeat runs to
capture variation. Compare precision, recall on new defects, stale findings
repeated, false approvals, timeouts with no useful output, and provider tokens
per confirmed defect. Count partial results separately from completed reviews.
The wall clock bounds elapsed work. Provider usage logs are needed to measure
actual token savings.
