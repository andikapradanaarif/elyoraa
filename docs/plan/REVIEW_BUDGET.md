# Review budget and independence

## Why this workflow

[ContextCRBench](https://arxiv.org/abs/2511.07017) found useful gains from
textual context in fine-grained review. Keep PR intent and the diff, then
retrieve callers, tests and contracts when they can confirm or disprove a
specific concern. Check the six risk categories together for related changes.

[Research on anchoring in LLM judges](https://arxiv.org/abs/2608.25869)
found that prior scores can influence independent judgments. That study
concerns evaluation tasks. Applying the principle to code review is a design
choice. Every fresh run sees the current PR without the trigger, discussion,
mem0 or previous review. A PR body or commit can still quote old feedback.
Only the separate reconciliation session receives previous findings. It can
add findings and statuses but cannot remove fresh comments.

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
The worker keeps the enqueue rate so rounding cannot compound. Completed
reviews supply up to 30 recent samples, preferring final attempt time.
Calibration needs five valid samples. It tries the repository, then the
global pool, then the configured fallback. The learned median is limited
to 30–400 equivalent lines per minute. Older records use their original
line counts. Only the overall rate adapts. The weights are fixed, and
successful reviews alone can underestimate the cost of difficult PRs.

The estimator does not infer semantic complexity or count provider tokens.
Compare estimated and actual fresh-pass minutes across file counts, patch
types and timeouts before tuning the weights. The [routing tests](../../api/internal/usecase/effort_test.go)
pin example decisions and the explicit-review bypass.

## What happens under pressure

The size gate estimates effort. REVIEW_TIMEOUT bounds the whole job.
The following defaults are engineering choices to evaluate locally.

- Reserve 10% of remaining time, capped at one minute, for publication.
  Prior lookup and reconciliation share at most 20% of the job timeout,
  capped at three minutes and limited to time left before that reserve.
- Tell Crush the available seconds. Remind it after five repository calls
  without a checkpoint and ask for final output in the last 30 seconds.
  Small reviews can skip checkpoints.
- A checkpoint stores changed paths and up to 30 model-reported findings
  in this process. No GitHub write happens during the model run. Final JSON
  supersedes checkpoints unless it omits all saved blockers. That conflict
  produces a partial comment. A failed run with saved work stops retrying and
  publishes progress without changing the PR verdict. Superseded jobs
  discard progress. A server crash or failure before the first checkpoint
  can still lose work.
- Without saved work, skip a retry if backoff would leave less than a
  quarter of an attempt or 30 seconds, whichever is smaller. Recognized
  permanent quota and context errors stop immediately.
- Incomplete reviews remain failed for manual retry and stay out of rate
  calibration. Coverage is model-reported. The server checks the paths and
  categories but cannot establish how thoroughly they were inspected.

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
