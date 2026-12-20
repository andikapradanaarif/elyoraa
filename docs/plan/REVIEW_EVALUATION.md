# Offline Evaluation Framework (`reviewscore` V2)

Last updated: 2026-12-20

`api/cmd/reviewscore` provides read-only, reproducible offline evaluation for
review quality, convergence, cost efficiency, calibration error, and bias
sensitivity. It preserves full backward compatibility with the single-PR hash
labeling command (`go run ./cmd/reviewscore labels.json < attempts.json`).

---

## Leakage Prevention

Dataset format `schema_version: "v2"` structurally separates `input`
(`ModelInput`) from `ground_truth` (`GroundTruth`):

- `validateDataset` rejects cases where `head_sha` matches a listed
  `future_revisions` entry, where `body` or `guidelines` contain a future SHA,
  or where a defect is already listed as `resolved_rev == head_sha`.
- `replay --dry-run` emits only `ModelInput` plus a truncated SHA-256
  `input_hash`; `ground_truth`, false-positive IDs, and future revisions are
  never serialized.
- No GitHub write operations exist in `reviewscore`. Live model replay requires
  an external isolated checkout harness with historical retrieval disabled
  (`--live` fails closed rather than spending tokens silently).

---

## Metrics & Statistical Rules

- **Undefined denominators return `null` (`n/a`), never `100%`.**
- **Unadjudicated findings are counted separately** and never folded into false
  positives or the precision denominator.
- **Complete vs incomplete cases are always reported separately.**
- **Micro and macro PR averages** are both reported.
- **Paired comparisons** compute deterministic **PR-level bootstrap 95% CIs**
  (1,000 iterations, seed 42) so correlated findings inside one PR do not
  overstate confidence.
- **Bias sensitivity** compares perturbed `bias_variant` runs (e.g.
  `prior_rejected`, `prior_approved`, `dismissed`) against baseline runs on
  identical revisions.

Tracked metrics:
- `first_round_known_defect_recall`
- `finding_precision` & `blocking_precision` (plus `unadjudicated_findings`)
- `previously_missed_defect_rate`, `newly_introduced_defect_rate`, `recurrence_rate`
- `duplicate_finding_rate`
- `evidence_coverage`, `complete_review_rate`, `timeout_rate`
- `convergence` (`median_distinct_revisions`, breakdown by failure cause)
- `cost_efficiency` (tokens, tool calls, durations, valid defects per 100k tokens)
- `recovery` (`recovery_attempts`, `recovery_successes`, `recovery_progress`, `recovery_ms`,
  `recovery_model_calls`, `recovery_tool_calls`, `recovery_input_tokens`,
  `recovery_output_tokens`, `recovery_cached_tokens`,
  `recovery_usage_reports`, `attempts_with_recovery`,
  `recovered_completions`, pass success and recovered-completion rates)
- `bias_sensitivity`
- `calibration` backtest (`mae_minutes`, `median_ae_minutes`,
  `timeout_prediction_recall`, `false_oversize_rate`, `underestimated_rate`)

---

## Recovery Measurement Rules

- Recovered completions require a new, validated formal publication. Count
  incremental progress and per-objective resolution separately. Exclude
  replayed publications and terminal partials from recovered completions.
- Keep primary discovery tokens/tool calls separate from recovery deltas.
  `recovery_usage_reports` identifies whether providers returned usage data;
  missing reports mean unknown cost, not zero cost.
- Include recovery duration and calls in end-to-end cost, while reporting them
  separately so reviewers can distinguish ordinary review cost from localized
  repair overhead.
- A successful ordinary first-pass review should have zero recovery model
  calls. Alert on nonzero recovery cost for runs that never entered a
  validation-failure path.
- Finding preservation, duplicate rate, and false approvals still require
  human-adjudicated labels; telemetry counters alone cannot prove correctness.

## CLI Workflows (from `api/`)

```bash
# Legacy single-PR hash scoring (unchanged)
go run ./cmd/reviewscore labels.json < attempts.json

# Validate dataset and score replay results
go run ./cmd/reviewscore evaluate \
  --dataset cmd/reviewscore/testdata/dataset_v2.json \
  --results cmd/reviewscore/testdata/baseline_results.json \
  --format text

# Paired baseline vs candidate comparison (with PR-level bootstrap CIs)
go run ./cmd/reviewscore compare \
  --dataset cmd/reviewscore/testdata/dataset_v2.json \
  --baseline cmd/reviewscore/testdata/baseline_results.json \
  --candidate cmd/reviewscore/testdata/candidate_results.json \
  --format json

# Generate leakage-checked replay inputs without calling a live model
go run ./cmd/reviewscore replay \
  --dataset cmd/reviewscore/testdata/dataset_v2.json \
  --dry-run

# Backtest effort calibration against exported /review-attempts JSON
go run ./cmd/reviewscore backtest \
  --attempts attempts.json \
  --fallback-rate 100

# Render text/JSON from a previously saved EvalReport JSON
go run ./cmd/reviewscore report --input report.json --format text
```

---

## Sample Output (Synthetic CI Fixtures)

Generated from `cmd/reviewscore/testdata/` (not live model performance):

```text
Evaluation Report (dataset=synthetic-ci-fixtures variant=baseline)
  Cases: 3 (complete=3, incomplete=0, timeouts=0)
  First-round recall: 50.0% (1/2)
  Finding precision:  66.7% (2/3; unadjudicated=1)
  Blocking precision: 66.7% (2/3)
  Evidence coverage:  100.0% (5/5)
  Duplicate rate:     0.0% (0/4)
  Complete rate:      100.0% | Timeout rate: 0.0%
  Macro PR: recall=50.0% precision=66.7% coverage=100.0% (n=2)
  Convergence: median_revisions=1.50 converged=1/2
  Missing data: missing_usage=1 unadjudicated=1 missing_results=0

Comparison: baseline=baseline vs candidate=candidate (paired_prs=2)
  blocking_precision               66.7% -> 100.0% (delta=33.3%)
  complete_review_rate             100.0% -> 100.0% (delta=0.0%)
  duplicate_finding_rate           0.0% -> 0.0% (delta=0.0%)
  evidence_coverage                100.0% -> 100.0% (delta=0.0%)
  finding_precision                66.7% -> 100.0% (delta=33.3%)
  first_round_known_defect_recall  50.0% -> 100.0% (delta=50.0%)
  timeout_rate                     0.0% -> 0.0% (delta=0.0%)
```

## Storing Private Historical Datasets

Keep real repository histories and adjudicated defect labels outside this git
repository (for example in an encrypted local directory), never in CI fixtures.
Export only non-sensitive metadata and avoid persisting raw credentials, full
prompts, or private model reasoning.
