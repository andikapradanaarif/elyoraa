package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

const datasetSchemaV2 = "v2"

// Dataset holds versioned offline evaluation cases. Ground truth is kept
// structurally separate from ModelInput so replay cannot leak labels or
// future revisions into fresh discovery.
type Dataset struct {
	SchemaVersion string `json:"schema_version"`
	Name          string `json:"name,omitempty"`
	Cases         []Case `json:"cases"`
}

type Case struct {
	ID          string      `json:"id"`
	Round       int         `json:"round,omitempty"` // 1-indexed revision order within a PR
	Input       ModelInput  `json:"input"`
	GroundTruth GroundTruth `json:"ground_truth"`
}

// ModelInput contains strictly information observable at the pinned revision.
type ModelInput struct {
	Repo          string        `json:"repo"`
	PRNumber      int           `json:"pr"`
	BaseSHA       string        `json:"base_sha"`
	HeadSHA       string        `json:"head_sha"`
	Timestamp     string        `json:"timestamp,omitempty"`
	Title         string        `json:"title"`
	Body          string        `json:"body,omitempty"`
	Manifest      []DatasetFile `json:"manifest"`
	Guidelines    string        `json:"guidelines,omitempty"`
	LinkedIssues  []string      `json:"linked_issues,omitempty"`
	FailedChecks  []string      `json:"failed_checks,omitempty"`
	BudgetMinutes int           `json:"budget_minutes,omitempty"`
}

type DatasetFile struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Status    string `json:"status,omitempty"`
	Binary    bool   `json:"binary,omitempty"`
	Generated bool   `json:"generated,omitempty"`
}

// GroundTruth is never serialized into replay model inputs.
type GroundTruth struct {
	Defects                []TruthDefect `json:"defects,omitempty"`
	ValidSuggestions       []string      `json:"valid_suggestions,omitempty"`
	FalsePositives         []string      `json:"false_positives,omitempty"` // finding fingerprints or IDs independently adjudicated false
	AdjudicationConfidence string        `json:"adjudication_confidence,omitempty"`
	FutureRevisions        []string      `json:"future_revisions,omitempty"` // SHAs that must never appear in Input
	Clean                  bool          `json:"clean,omitempty"`
}

type TruthDefect struct {
	ID            string `json:"id"`
	Severity      string `json:"severity"` // high | medium | low
	Path          string `json:"path"`
	Line          int    `json:"line,omitempty"`
	Symbol        string `json:"symbol,omitempty"`
	Family        string `json:"family,omitempty"`
	RootCause     string `json:"root_cause,omitempty"`
	IntroducedRev string `json:"introduced_rev,omitempty"`
	ResolvedRev   string `json:"resolved_rev,omitempty"`
	Confidence    string `json:"confidence,omitempty"`
}

// ReplayResults stores outputs from executing a variant (e.g. baseline vs
// candidate) over a Dataset.
type ReplayResults struct {
	SchemaVersion string       `json:"schema_version"`
	Variant       string       `json:"variant"`
	Model         string       `json:"model,omitempty"`
	PromptVersion string       `json:"prompt_version,omitempty"`
	Cases         []CaseResult `json:"cases"`
}

type CaseResult struct {
	CaseID          string          `json:"case_id"`
	Repo            string          `json:"repo"`
	PRNumber        int             `json:"pr"`
	Round           int             `json:"round,omitempty"`
	HeadSHA         string          `json:"head_sha"`
	Model           string          `json:"model,omitempty"`
	PromptVersion   string          `json:"prompt_version,omitempty"`
	RunIndex        int             `json:"run_index,omitempty"`
	BiasVariant     string          `json:"bias_variant,omitempty"` // empty/"none" for baseline; e.g. "prior_rejected"
	Complete        bool            `json:"complete"`
	TimeoutCategory string          `json:"timeout_category,omitempty"` // e.g. "budget_exhausted", "provider_error", "cancelled"
	EvidenceDone    int             `json:"evidence_done"`
	EvidenceTotal   int             `json:"evidence_total"`
	Findings        []ResultFinding `json:"findings,omitempty"`
	InputTokens     int64           `json:"input_tokens,omitempty"`
	OutputTokens    int64           `json:"output_tokens,omitempty"`
	CachedTokens    int64           `json:"cached_tokens,omitempty"`
	UsageReported   bool            `json:"usage_reported,omitempty"`
	ToolCalls       int             `json:"tool_calls,omitempty"`
	ModelMS         int64           `json:"model_ms,omitempty"`
	ElapsedMS       int64           `json:"elapsed_ms,omitempty"`
	GitHubAPICalls  int             `json:"github_api_calls,omitempty"`
	FailureCause    string          `json:"failure_cause,omitempty"` // reviewer_miss|introduced|unresolved|false_positive|scope_expansion|infra_failure
}

type ResultFinding struct {
	DefectID     string `json:"defect_id,omitempty"`    // matched ground-truth defect ID if adjudicated
	Label        string `json:"label,omitempty"`        // valid | false_positive | unadjudicated
	DuplicateOf  string `json:"duplicate_of,omitempty"` // non-empty when redundant equivalent report
	Lifecycle    string `json:"lifecycle,omitempty"`    // newly_reported|still_present|fixed|regressed|newly_introduced|previously_missed|dismissed|unclear
	Severity     string `json:"severity"`
	Path         string `json:"path"`
	Line         int    `json:"line,omitempty"`
	NormalizedID string `json:"normalized_id,omitempty"`
}

// EvalReport aggregates per-PR, grouped, micro, and macro evaluation metrics.
// Undefined ratios are nil (marshaled as JSON null), never 1.0.
type EvalReport struct {
	Dataset         string                   `json:"dataset,omitempty"`
	Variant         string                   `json:"variant,omitempty"`
	Model           string                   `json:"model,omitempty"`
	PromptVersion   string                   `json:"prompt_version,omitempty"`
	Summary         AggregateMetrics         `json:"summary"`
	MacroPR         MacroMetrics             `json:"macro_pr"`
	ByPR            map[string]PRMetrics     `json:"by_pr"`
	ByRepo          map[string]MetricCounts  `json:"by_repo"`
	ByModel         map[string]MetricCounts  `json:"by_model"`
	ByPrompt        map[string]MetricCounts  `json:"by_prompt_version"`
	BySeverity      map[string]MetricCounts  `json:"by_severity"`
	Convergence     ConvergenceSummary       `json:"convergence"`
	BiasSensitivity *BiasSensitivityReport   `json:"bias_sensitivity,omitempty"`
	MissingData     MissingDataCounts        `json:"missing_data"`
	Calibration     *CalibrationBacktestResp `json:"calibration,omitempty"`
}

type MetricCounts struct {
	Cases                  int      `json:"cases"`
	CompleteCases          int      `json:"complete_cases"`
	IncompleteCases        int      `json:"incomplete_cases"`
	GenuineTimeouts        int      `json:"genuine_timeouts"`
	KnownDefects           int      `json:"known_defects"`
	FirstRoundFound        int      `json:"first_round_found"`
	AdjudicatedFindings    int      `json:"adjudicated_findings"`
	ValidFindings          int      `json:"valid_findings"`
	UnadjudicatedFindings  int      `json:"unadjudicated_findings"`
	AdjudicatedBlocking    int      `json:"adjudicated_blocking"`
	ValidBlocking          int      `json:"valid_blocking"`
	DuplicateFindings      int      `json:"duplicate_findings"`
	TotalFindings          int      `json:"total_findings"`
	PreviouslyMissed       int      `json:"previously_missed"`
	NewlyIntroduced        int      `json:"newly_introduced"`
	Regressed              int      `json:"regressed"`
	EvidenceDone           int      `json:"evidence_done"`
	EvidenceTotal          int      `json:"evidence_total"`
	FirstRoundRecall       *float64 `json:"first_round_known_defect_recall"`
	FindingPrecision       *float64 `json:"finding_precision"`
	BlockingPrecision      *float64 `json:"blocking_precision"`
	PreviouslyMissedRate   *float64 `json:"previously_missed_defect_rate"`
	NewlyIntroducedRate    *float64 `json:"newly_introduced_defect_rate"`
	RecurrenceRate         *float64 `json:"recurrence_rate"`
	DuplicateFindingRate   *float64 `json:"duplicate_finding_rate"`
	EvidenceCoverage       *float64 `json:"evidence_coverage"`
	CompleteReviewRate     *float64 `json:"complete_review_rate"`
	TimeoutRate            *float64 `json:"timeout_rate"`
	InputTokens            int64    `json:"input_tokens"`
	OutputTokens           int64    `json:"output_tokens"`
	CachedTokens           int64    `json:"cached_tokens"`
	ToolCalls              int      `json:"tool_calls"`
	ModelMS                int64    `json:"model_ms"`
	ElapsedMS              int64    `json:"elapsed_ms"`
	GitHubAPICalls         int      `json:"github_api_calls"`
	ValidDefectsPer100kTok *float64 `json:"valid_defects_per_100k_tokens"`
}

type AggregateMetrics struct {
	MetricCounts
	UsageReportedCases int `json:"usage_reported_cases"`
}

type MacroMetrics struct {
	PRCount              int      `json:"pr_count"`
	MeanFirstRoundRecall *float64 `json:"mean_first_round_recall"`
	MeanFindingPrecision *float64 `json:"mean_finding_precision"`
	MeanEvidenceCoverage *float64 `json:"mean_evidence_coverage"`
}

type PRMetrics struct {
	Repo               string   `json:"repo"`
	PRNumber           int      `json:"pr"`
	DistinctRevisions  int      `json:"distinct_revisions"`
	CompleteRevisions  int      `json:"complete_revisions"`
	FirstRoundRecall   *float64 `json:"first_round_known_defect_recall"`
	FindingPrecision   *float64 `json:"finding_precision"`
	EvidenceCoverage   *float64 `json:"evidence_coverage"`
	BlockingRemaining  int      `json:"blocking_remaining_final_round"`
	Converged          bool     `json:"converged"`
	FailureCauseCounts map[string]int
}

type ConvergenceSummary struct {
	PRCount               int            `json:"pr_count"`
	MedianRevisions       *float64       `json:"median_distinct_revisions"`
	ConvergedPRs          int            `json:"converged_prs"`
	RoundCauseBreakdowns  map[string]int `json:"round_cause_breakdowns"`
	TotalDistinctRevision int            `json:"total_distinct_revisions"`
}

type BiasSensitivityReport struct {
	PerturbedPairs int      `json:"perturbed_pairs"`
	ChangedPairs   int      `json:"changed_pairs"`
	Sensitivity    *float64 `json:"sensitivity_rate"`
}

type MissingDataCounts struct {
	MissingUsageTelemetry int `json:"missing_usage_telemetry"`
	UnadjudicatedFindings int `json:"unadjudicated_findings"`
	MissingCaseResults    int `json:"missing_case_results"`
}

type ComparisonReport struct {
	BaselineVariant  string                `json:"baseline_variant"`
	CandidateVariant string                `json:"candidate_variant"`
	PairedPRs        int                   `json:"paired_prs"`
	Baseline         MetricCounts          `json:"baseline"`
	Candidate        MetricCounts          `json:"candidate"`
	Deltas           map[string]*DeltaStat `json:"deltas"`
}

type DeltaStat struct {
	Baseline  *float64 `json:"baseline"`
	Candidate *float64 `json:"candidate"`
	Absolute  *float64 `json:"absolute_delta"`
	Relative  *float64 `json:"relative_delta"`
	CI95Low   *float64 `json:"bootstrap_ci95_low,omitempty"`
	CI95High  *float64 `json:"bootstrap_ci95_high,omitempty"`
}

// CalibrationBacktestResp reports offline error metrics for effort prediction.
type CalibrationBacktestResp struct {
	Samples                 int      `json:"samples"`
	CompletedSamples        int      `json:"completed_samples"`
	TimeoutSamples          int      `json:"timeout_samples"`
	MAE                     *float64 `json:"mae_minutes"`
	MedianAE                *float64 `json:"median_ae_minutes"`
	TimeoutPredictionRecall *float64 `json:"timeout_prediction_recall"`
	FalseOversizeRate       *float64 `json:"false_oversize_rate"`
	UnderestimatedRate      *float64 `json:"underestimated_rate"`
	RecoveryAttempts        int      `json:"recovery_attempts"`
	RecoveryProgress        int      `json:"recovery_progress"`
	RecoverySuccesses       int      `json:"recovery_successes"`
	RecoveryModelCalls      int      `json:"recovery_model_calls"`
	RecoveryInputTokens     int64    `json:"recovery_input_tokens"`
	RecoveryOutputTokens    int64    `json:"recovery_output_tokens"`
	RecoveryCachedTokens    int64    `json:"recovery_cached_tokens"`
	RecoveryUsageReports    int      `json:"recovery_usage_reports"`
	RecoveryToolCalls       int      `json:"recovery_tool_calls"`
	RecoveryMS              int64    `json:"recovery_ms"`
	AttemptsWithRecovery    int      `json:"attempts_with_recovery"`
	RecoveredCompletions    int      `json:"recovered_completions"`
	RecoveryPassSuccessRate *float64 `json:"recovery_pass_success_rate"`
	RecoveredCompletionRate *float64 `json:"recovered_completion_rate"`
}

func runSubcommand(cmd string, args []string) error {
	switch cmd {
	case "evaluate":
		fs := flag.NewFlagSet("evaluate", flag.ContinueOnError)
		datasetPath := fs.String("dataset", "", "path to v2 dataset JSON")
		resultsPath := fs.String("results", "", "path to replay results JSON (optional; validates dataset if omitted)")
		format := fs.String("format", "text", "output format: text or json")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *datasetPath == "" {
			return errors.New("evaluate requires --dataset")
		}
		ds, err := loadDataset(*datasetPath)
		if err != nil {
			return err
		}
		if err := validateDataset(ds); err != nil {
			return fmt.Errorf("invalid dataset: %w", err)
		}
		var res ReplayResults
		if *resultsPath != "" {
			res, err = loadResults(*resultsPath)
			if err != nil {
				return err
			}
		}
		rep := evaluateDataset(ds, res)
		return writeReport(os.Stdout, rep, *format)

	case "compare":
		fs := flag.NewFlagSet("compare", flag.ContinueOnError)
		datasetPath := fs.String("dataset", "", "path to v2 dataset JSON")
		basePath := fs.String("baseline", "", "path to baseline results JSON (or precomputed report JSON)")
		candPath := fs.String("candidate", "", "path to candidate results JSON (or precomputed report JSON)")
		format := fs.String("format", "text", "output format: text or json")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *basePath == "" || *candPath == "" {
			return errors.New("compare requires --baseline and --candidate")
		}
		if *datasetPath != "" {
			ds, err := loadDataset(*datasetPath)
			if err != nil {
				return err
			}
			if err := validateDataset(ds); err != nil {
				return err
			}
			bRes, err := loadResults(*basePath)
			if err != nil {
				return err
			}
			cRes, err := loadResults(*candPath)
			if err != nil {
				return err
			}
			cmp := compareResults(ds, bRes, cRes)
			return writeComparison(os.Stdout, cmp, *format)
		}
		bRep, err := loadEvalReport(*basePath)
		if err != nil {
			return err
		}
		cRep, err := loadEvalReport(*candPath)
		if err != nil {
			return err
		}
		cmp := compareReports(bRep, cRep)
		return writeComparison(os.Stdout, cmp, *format)

	case "report":
		fs := flag.NewFlagSet("report", flag.ContinueOnError)
		inPath := fs.String("input", "", "path to evaluation report JSON")
		format := fs.String("format", "text", "output format: text or json")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *inPath == "" {
			return errors.New("report requires --input")
		}
		rep, err := loadEvalReport(*inPath)
		if err != nil {
			return err
		}
		return writeReport(os.Stdout, rep, *format)

	case "replay":
		fs := flag.NewFlagSet("replay", flag.ContinueOnError)
		datasetPath := fs.String("dataset", "", "path to v2 dataset JSON")
		dryRun := fs.Bool("dry-run", true, "emit isolated model inputs without invoking a live model")
		live := fs.Bool("live", false, "opt in to live model replay (not executed in unit tests/CI)")
		outPath := fs.String("out", "", "optional output file for sanitized replay manifest")
		if err := fs.Parse(args); err != nil {
			return err
		}
		if *datasetPath == "" {
			return errors.New("replay requires --dataset")
		}
		if *live {
			return errors.New("live replay requires an external isolated Crush harness; use --dry-run to generate leakage-checked inputs")
		}
		_ = dryRun
		ds, err := loadDataset(*datasetPath)
		if err != nil {
			return err
		}
		if err := validateDataset(ds); err != nil {
			return fmt.Errorf("leakage/validation check failed: %w", err)
		}
		inputs := buildIsolatedReplayInputs(ds)
		var out io.Writer = os.Stdout
		if *outPath != "" {
			f, err := os.Create(*outPath)
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			out = f
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{
			"schema_version": datasetSchemaV2,
			"mode":           "dry_run",
			"dataset":        ds.Name,
			"cases":          inputs,
		})

	case "backtest":
		fs := flag.NewFlagSet("backtest", flag.ContinueOnError)
		inPath := fs.String("attempts", "", "path to review attempts JSON (defaults to stdin)")
		rate := fs.Int("fallback-rate", 100, "configured fallback equivalent lines per minute")
		format := fs.String("format", "text", "output format: text or json")
		if err := fs.Parse(args); err != nil {
			return err
		}
		r := io.Reader(os.Stdin)
		if *inPath != "" {
			f, err := os.Open(*inPath)
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			r = f
		}
		var doc struct {
			Attempts []queue.ReviewAttempt `json:"attempts"`
		}
		if err := json.NewDecoder(r).Decode(&doc); err != nil {
			return err
		}
		bt := backtestAttempts(doc.Attempts, *rate)
		if *format == "json" {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(bt)
		}
		_, _ = fmt.Fprintf(os.Stdout, "Calibration backtest: %d samples (%d completed, %d timeouts)\n", bt.Samples, bt.CompletedSamples, bt.TimeoutSamples)
		_, _ = fmt.Fprintf(os.Stdout, "  MAE (min): %s | Median AE (min): %s\n", fmtFloat(bt.MAE), fmtFloat(bt.MedianAE))
		_, _ = fmt.Fprintf(os.Stdout, "  Timeout recall: %s | False oversize: %s | Underestimated: %s\n", fmtPct(bt.TimeoutPredictionRecall), fmtPct(bt.FalseOversizeRate), fmtPct(bt.UnderestimatedRate))
		_, _ = fmt.Fprintf(os.Stdout, "  Recovery: %d/%d passes succeeded across %d attempt(s); recovered completions: %s\n", bt.RecoverySuccesses, bt.RecoveryAttempts, bt.AttemptsWithRecovery, fmtPct(bt.RecoveredCompletionRate))
		_, _ = fmt.Fprintf(os.Stdout, "  Recovery cost: %d model call(s), %d tool call(s), %d input/%d output/%d cached tokens across %d usage report(s)\n", bt.RecoveryModelCalls, bt.RecoveryToolCalls, bt.RecoveryInputTokens, bt.RecoveryOutputTokens, bt.RecoveryCachedTokens, bt.RecoveryUsageReports)
		return nil
	default:
		return fmt.Errorf("unknown subcommand %q", cmd)
	}
}

func loadDataset(path string) (Dataset, error) {
	var ds Dataset
	f, err := os.Open(path)
	if err != nil {
		return ds, err
	}
	defer func() { _ = f.Close() }()
	if err := json.NewDecoder(f).Decode(&ds); err != nil {
		return ds, err
	}
	return ds, nil
}

func loadResults(path string) (ReplayResults, error) {
	var res ReplayResults
	f, err := os.Open(path)
	if err != nil {
		return res, err
	}
	defer func() { _ = f.Close() }()
	if err := json.NewDecoder(f).Decode(&res); err != nil {
		return res, err
	}
	return res, nil
}

func loadEvalReport(path string) (EvalReport, error) {
	var rep EvalReport
	f, err := os.Open(path)
	if err != nil {
		return rep, err
	}
	defer func() { _ = f.Close() }()
	if err := json.NewDecoder(f).Decode(&rep); err != nil {
		return rep, err
	}
	return rep, nil
}

// validateDataset prevents evaluation leakage (e.g., future revisions visible
// inside ModelInput or ground truth contradicting the pinned head revision).
func validateDataset(ds Dataset) error {
	if ds.SchemaVersion != datasetSchemaV2 {
		return fmt.Errorf("unsupported schema_version %q (want %q)", ds.SchemaVersion, datasetSchemaV2)
	}
	seenIDs := map[string]bool{}
	for _, c := range ds.Cases {
		if c.ID == "" || seenIDs[c.ID] {
			return fmt.Errorf("duplicate or empty case id %q", c.ID)
		}
		seenIDs[c.ID] = true
		if c.Input.Repo == "" || c.Input.PRNumber <= 0 || c.Input.BaseSHA == "" || c.Input.HeadSHA == "" {
			return fmt.Errorf("case %s missing repo/pr/base_sha/head_sha", c.ID)
		}
		if slices.Contains(c.GroundTruth.FutureRevisions, c.Input.HeadSHA) {
			return fmt.Errorf("case %s leaks future revision %s as head_sha", c.ID, c.Input.HeadSHA)
		}
		for _, fut := range c.GroundTruth.FutureRevisions {
			if fut != "" && (strings.Contains(c.Input.Body, fut) || strings.Contains(c.Input.Guidelines, fut)) {
				return fmt.Errorf("case %s leaks future revision %s in model-visible input", c.ID, fut)
			}
		}
		for _, d := range c.GroundTruth.Defects {
			if d.ID == "" || !slices.Contains([]string{"high", "medium", "low"}, d.Severity) {
				return fmt.Errorf("case %s has invalid truth defect %+v", c.ID, d)
			}
			if d.ResolvedRev != "" && d.ResolvedRev == c.Input.HeadSHA {
				return fmt.Errorf("case %s lists defect %s already resolved at head_sha %s", c.ID, d.ID, c.Input.HeadSHA)
			}
		}
	}
	return nil
}

// IsolatedReplayCase strips GroundTruth completely and hashes the model-visible
// input so callers can prove replay isolation deterministically.
type IsolatedReplayCase struct {
	CaseID     string     `json:"case_id"`
	InputHash  string     `json:"input_hash"`
	ModelInput ModelInput `json:"model_input"`
}

func buildIsolatedReplayInputs(ds Dataset) []IsolatedReplayCase {
	out := make([]IsolatedReplayCase, 0, len(ds.Cases))
	for _, c := range ds.Cases {
		raw, _ := json.Marshal(c.Input)
		sum := sha256.Sum256(raw)
		out = append(out, IsolatedReplayCase{
			CaseID:     c.ID,
			InputHash:  fmt.Sprintf("%x", sum[:8]),
			ModelInput: c.Input,
		})
	}
	return out
}

func finalizeCounts(c *MetricCounts) {
	c.FirstRoundRecall = ratio(c.FirstRoundFound, c.KnownDefects)
	c.FindingPrecision = ratio(c.ValidFindings, c.AdjudicatedFindings)
	c.BlockingPrecision = ratio(c.ValidBlocking, c.AdjudicatedBlocking)
	c.PreviouslyMissedRate = ratio(c.PreviouslyMissed, c.KnownDefects)
	c.NewlyIntroducedRate = ratio(c.NewlyIntroduced, c.TotalFindings)
	c.RecurrenceRate = ratio(c.Regressed, c.KnownDefects)
	c.DuplicateFindingRate = ratio(c.DuplicateFindings, c.TotalFindings)
	c.EvidenceCoverage = ratio(c.EvidenceDone, c.EvidenceTotal)
	c.CompleteReviewRate = ratio(c.CompleteCases, c.Cases)
	c.TimeoutRate = ratio(c.GenuineTimeouts, c.Cases)
	totalTok := c.InputTokens + c.OutputTokens
	if totalTok > 0 {
		v := float64(c.ValidFindings) * 100000.0 / float64(totalTok)
		c.ValidDefectsPer100kTok = &v
	}
}

func evaluateDataset(ds Dataset, res ReplayResults) EvalReport {
	rep := EvalReport{
		Dataset:       ds.Name,
		Variant:       res.Variant,
		Model:         res.Model,
		PromptVersion: res.PromptVersion,
		ByPR:          map[string]PRMetrics{},
		ByRepo:        map[string]MetricCounts{},
		ByModel:       map[string]MetricCounts{},
		ByPrompt:      map[string]MetricCounts{},
		BySeverity:    map[string]MetricCounts{},
		Convergence:   ConvergenceSummary{RoundCauseBreakdowns: map[string]int{}},
	}
	caseByID := map[string]Case{}
	for _, c := range ds.Cases {
		caseByID[c.ID] = c
	}

	// Separate baseline (non-bias-perturbed) runs from bias probes.
	byCase := map[string][]CaseResult{}
	for _, r := range res.Cases {
		if r.BiasVariant != "" && r.BiasVariant != "none" {
			continue
		}
		byCase[r.CaseID] = append(byCase[r.CaseID], r)
	}

	// Group cases by PR key for first-round recall and convergence tracking.
	type prBucket struct {
		repo, key string
		number    int
		rounds    []Case
		results   []CaseResult
	}
	prs := map[string]*prBucket{}
	for _, c := range ds.Cases {
		pk := fmt.Sprintf("%s#%d", c.Input.Repo, c.Input.PRNumber)
		b := prs[pk]
		if b == nil {
			b = &prBucket{repo: c.Input.Repo, key: pk, number: c.Input.PRNumber}
			prs[pk] = b
		}
		b.rounds = append(b.rounds, c)
		rs := byCase[c.ID]
		if len(rs) == 0 {
			rep.MissingData.MissingCaseResults++
		}
		b.results = append(b.results, rs...)
	}

	var recallVals, precVals, covVals []float64
	var revCounts []int
	addTo := func(m map[string]MetricCounts, key string, fn func(*MetricCounts)) {
		if key == "" {
			key = "unknown"
		}
		v := m[key]
		fn(&v)
		m[key] = v
	}

	for pk, b := range prs {
		sort.Slice(b.rounds, func(i, j int) bool {
			return b.rounds[i].Round < b.rounds[j].Round
		})
		firstCase := b.rounds[0]
		firstKnown := map[string]TruthDefect{}
		for _, d := range firstCase.GroundTruth.Defects {
			firstKnown[d.ID] = d
		}
		prFound := map[string]bool{}
		prCounts := MetricCounts{}
		distinctHeads := map[string]bool{}
		failureCauses := map[string]int{}
		finalRound := -1
		finalBlocking := 0
		finalComplete := false

		for _, r := range b.results {
			c, ok := caseByID[r.CaseID]
			if !ok {
				continue
			}
			isFirst := r.CaseID == firstCase.ID
			distinctHeads[r.HeadSHA] = true
			if r.FailureCause != "" {
				failureCauses[r.FailureCause]++
				rep.Convergence.RoundCauseBreakdowns[r.FailureCause]++
			}
			modelKey := r.Model
			if modelKey == "" {
				modelKey = res.Model
			}
			promptKey := r.PromptVersion
			if promptKey == "" {
				promptKey = res.PromptVersion
			}
			update := func(mc *MetricCounts) {
				mc.Cases++
				if r.Complete {
					mc.CompleteCases++
				} else {
					mc.IncompleteCases++
				}
				if r.TimeoutCategory == "budget_exhausted" || r.TimeoutCategory == "model_timeout" {
					mc.GenuineTimeouts++
				}
				mc.EvidenceDone += r.EvidenceDone
				mc.EvidenceTotal += r.EvidenceTotal
				mc.InputTokens += r.InputTokens
				mc.OutputTokens += r.OutputTokens
				mc.CachedTokens += r.CachedTokens
				mc.ToolCalls += r.ToolCalls
				mc.ModelMS += r.ModelMS
				mc.ElapsedMS += r.ElapsedMS
				mc.GitHubAPICalls += r.GitHubAPICalls
			}
			update(&rep.Summary.MetricCounts)
			update(&prCounts)
			addTo(rep.ByRepo, c.Input.Repo, update)
			addTo(rep.ByModel, modelKey, update)
			addTo(rep.ByPrompt, promptKey, update)

			if r.UsageReported {
				rep.Summary.UsageReportedCases++
			} else {
				rep.MissingData.MissingUsageTelemetry++
			}

			round := r.Round
			if round == 0 {
				round = c.Round
			}
			roundBlocking := 0
			for _, f := range r.Findings {
				sev := f.Severity
				if sev == "" {
					sev = "unknown"
				}
				label := f.Label
				if label == "" {
					switch {
					case f.DefectID != "":
						label = "valid"
					case slices.Contains(c.GroundTruth.FalsePositives, f.NormalizedID):
						label = "false_positive"
					default:
						label = "unadjudicated"
					}
				}
				isBlocking := sev == "high" || sev == "medium"
				if isBlocking && label != "false_positive" {
					roundBlocking++
				}
				updFind := func(mc *MetricCounts) {
					mc.TotalFindings++
					if f.DuplicateOf != "" {
						mc.DuplicateFindings++
					}
					switch label {
					case "valid":
						mc.AdjudicatedFindings++
						mc.ValidFindings++
						if isBlocking {
							mc.AdjudicatedBlocking++
							mc.ValidBlocking++
						}
					case "false_positive":
						mc.AdjudicatedFindings++
						if isBlocking {
							mc.AdjudicatedBlocking++
						}
					default:
						mc.UnadjudicatedFindings++
					}
					switch f.Lifecycle {
					case "previously_missed":
						mc.PreviouslyMissed++
					case "newly_introduced":
						mc.NewlyIntroduced++
					case "regressed":
						mc.Regressed++
					}
				}
				updFind(&rep.Summary.MetricCounts)
				updFind(&prCounts)
				addTo(rep.ByRepo, c.Input.Repo, updFind)
				addTo(rep.ByModel, modelKey, updFind)
				addTo(rep.ByPrompt, promptKey, updFind)
				addTo(rep.BySeverity, sev, updFind)
				if label == "unadjudicated" {
					rep.MissingData.UnadjudicatedFindings++
				}
				if isFirst && f.DefectID != "" {
					if _, ok := firstKnown[f.DefectID]; ok && !prFound[f.DefectID] {
						prFound[f.DefectID] = true
					}
				}
			}
			if round >= finalRound {
				finalRound = round
				finalBlocking = roundBlocking
				finalComplete = r.Complete
			}
		}

		// Record ground-truth denominator once per PR for first-round recall.
		updTruth := func(mc *MetricCounts) {
			mc.KnownDefects += len(firstKnown)
			mc.FirstRoundFound += len(prFound)
		}
		if len(b.results) > 0 {
			updTruth(&rep.Summary.MetricCounts)
			updTruth(&prCounts)
			addTo(rep.ByRepo, b.repo, updTruth)
			if m := b.results[0].Model; m != "" {
				addTo(rep.ByModel, m, updTruth)
			} else {
				addTo(rep.ByModel, res.Model, updTruth)
			}
			if pv := b.results[0].PromptVersion; pv != "" {
				addTo(rep.ByPrompt, pv, updTruth)
			} else {
				addTo(rep.ByPrompt, res.PromptVersion, updTruth)
			}
			for _, d := range firstKnown {
				found := 0
				if prFound[d.ID] {
					found = 1
				}
				addTo(rep.BySeverity, d.Severity, func(mc *MetricCounts) {
					mc.KnownDefects++
					mc.FirstRoundFound += found
				})
			}
		}
		finalizeCounts(&prCounts)
		// Convergence is a property of the FINAL revision: an earlier
		// complete round cannot rescue a final round that timed out —
		// its zero blocking count is censorship, not verification.
		converged := finalComplete && finalBlocking == 0
		if converged {
			rep.Convergence.ConvergedPRs++
		}
		if len(distinctHeads) > 0 {
			rep.Convergence.PRCount++
			rep.Convergence.TotalDistinctRevision += len(distinctHeads)
			revCounts = append(revCounts, len(distinctHeads))
		}
		rep.ByPR[pk] = PRMetrics{
			Repo:               b.repo,
			PRNumber:           b.number,
			DistinctRevisions:  len(distinctHeads),
			CompleteRevisions:  prCounts.CompleteCases,
			FirstRoundRecall:   prCounts.FirstRoundRecall,
			FindingPrecision:   prCounts.FindingPrecision,
			EvidenceCoverage:   prCounts.EvidenceCoverage,
			BlockingRemaining:  finalBlocking,
			Converged:          converged,
			FailureCauseCounts: failureCauses,
		}
		if prCounts.FirstRoundRecall != nil {
			recallVals = append(recallVals, *prCounts.FirstRoundRecall)
		}
		if prCounts.FindingPrecision != nil {
			precVals = append(precVals, *prCounts.FindingPrecision)
		}
		if prCounts.EvidenceCoverage != nil {
			covVals = append(covVals, *prCounts.EvidenceCoverage)
		}
	}

	finalizeCounts(&rep.Summary.MetricCounts)
	for k, v := range rep.ByRepo {
		finalizeCounts(&v)
		rep.ByRepo[k] = v
	}
	for k, v := range rep.ByModel {
		finalizeCounts(&v)
		rep.ByModel[k] = v
	}
	for k, v := range rep.ByPrompt {
		finalizeCounts(&v)
		rep.ByPrompt[k] = v
	}
	for k, v := range rep.BySeverity {
		finalizeCounts(&v)
		rep.BySeverity[k] = v
	}
	rep.MacroPR = MacroMetrics{
		PRCount:              len(rep.ByPR),
		MeanFirstRoundRecall: meanPtr(recallVals),
		MeanFindingPrecision: meanPtr(precVals),
		MeanEvidenceCoverage: meanPtr(covVals),
	}
	rep.Convergence.MedianRevisions = medianIntPtr(revCounts)
	rep.BiasSensitivity = computeBiasSensitivity(res.Cases)
	return rep
}

func computeBiasSensitivity(results []CaseResult) *BiasSensitivityReport {
	baseSig := map[string]string{}
	for _, r := range results {
		if r.BiasVariant == "" || r.BiasVariant == "none" {
			baseSig[r.CaseID] = findingSignature(r)
		}
	}
	pairs, changed := 0, 0
	for _, r := range results {
		if r.BiasVariant == "" || r.BiasVariant == "none" {
			continue
		}
		b, ok := baseSig[r.CaseID]
		if !ok {
			continue
		}
		pairs++
		if findingSignature(r) != b {
			changed++
		}
	}
	if pairs == 0 {
		return nil
	}
	return &BiasSensitivityReport{PerturbedPairs: pairs, ChangedPairs: changed, Sensitivity: ratio(changed, pairs)}
}

func findingSignature(r CaseResult) string {
	var parts []string
	for _, f := range r.Findings {
		parts = append(parts, fmt.Sprintf("%s:%s:%s:%d", f.Severity, f.Path, f.DefectID, f.Line))
	}
	sort.Strings(parts)
	return fmt.Sprintf("complete=%t|cov=%d/%d|%s", r.Complete, r.EvidenceDone, r.EvidenceTotal, strings.Join(parts, ","))
}

func compareResults(ds Dataset, base, cand ReplayResults) ComparisonReport {
	bRep := evaluateDataset(ds, base)
	cRep := evaluateDataset(ds, cand)
	cmp := compareReports(bRep, cRep)

	// PR-level paired bootstrap 95% confidence interval for recall and precision.
	var recallDiffs, precDiffs []float64
	paired := 0
	keys := make([]string, 0, len(bRep.ByPR))
	for k := range bRep.ByPR {
		if _, ok := cRep.ByPR[k]; ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		bp, cp := bRep.ByPR[k], cRep.ByPR[k]
		paired++
		if bp.FirstRoundRecall != nil && cp.FirstRoundRecall != nil {
			recallDiffs = append(recallDiffs, *cp.FirstRoundRecall-*bp.FirstRoundRecall)
		}
		if bp.FindingPrecision != nil && cp.FindingPrecision != nil {
			precDiffs = append(precDiffs, *cp.FindingPrecision-*bp.FindingPrecision)
		}
	}
	cmp.PairedPRs = paired
	if lo, hi, ok := bootstrapCI(recallDiffs, 1000, 42); ok {
		if d := cmp.Deltas["first_round_known_defect_recall"]; d != nil {
			d.CI95Low, d.CI95High = &lo, &hi
		}
	}
	if lo, hi, ok := bootstrapCI(precDiffs, 1000, 42); ok {
		if d := cmp.Deltas["finding_precision"]; d != nil {
			d.CI95Low, d.CI95High = &lo, &hi
		}
	}
	return cmp
}

func compareReports(b, c EvalReport) ComparisonReport {
	return ComparisonReport{
		BaselineVariant:  b.Variant,
		CandidateVariant: c.Variant,
		Baseline:         b.Summary.MetricCounts,
		Candidate:        c.Summary.MetricCounts,
		Deltas: map[string]*DeltaStat{
			"first_round_known_defect_recall": makeDelta(b.Summary.FirstRoundRecall, c.Summary.FirstRoundRecall),
			"finding_precision":               makeDelta(b.Summary.FindingPrecision, c.Summary.FindingPrecision),
			"blocking_precision":              makeDelta(b.Summary.BlockingPrecision, c.Summary.BlockingPrecision),
			"evidence_coverage":               makeDelta(b.Summary.EvidenceCoverage, c.Summary.EvidenceCoverage),
			"complete_review_rate":            makeDelta(b.Summary.CompleteReviewRate, c.Summary.CompleteReviewRate),
			"timeout_rate":                    makeDelta(b.Summary.TimeoutRate, c.Summary.TimeoutRate),
			"duplicate_finding_rate":          makeDelta(b.Summary.DuplicateFindingRate, c.Summary.DuplicateFindingRate),
		},
	}
}

func makeDelta(base, cand *float64) *DeltaStat {
	d := &DeltaStat{Baseline: base, Candidate: cand}
	if base != nil && cand != nil {
		abs := *cand - *base
		d.Absolute = &abs
		if *base != 0 {
			rel := abs / *base
			d.Relative = &rel
		}
	}
	return d
}

// bootstrapCI uses deterministic PR-level resampling (never finding-level)
// so correlated findings inside one PR cannot overstate statistical confidence.
func bootstrapCI(diffs []float64, iters int, seed int64) (float64, float64, bool) {
	if len(diffs) < 2 || iters <= 0 {
		return 0, 0, false
	}
	rng := rand.New(rand.NewSource(seed))
	means := make([]float64, iters)
	for i := range iters {
		sum := 0.0
		for range len(diffs) {
			sum += diffs[rng.Intn(len(diffs))]
		}
		means[i] = sum / float64(len(diffs))
	}
	sort.Float64s(means)
	lo := means[int(0.025*float64(iters))]
	hi := means[min(iters-1, int(0.975*float64(iters)))]
	return lo, hi, true
}

func backtestAttempts(rows []queue.ReviewAttempt, fallbackRate int) CalibrationBacktestResp {
	if fallbackRate <= 0 {
		fallbackRate = 100
	}
	var out CalibrationBacktestResp
	var aes []float64
	sumAE := 0.0
	timeoutPred, timeoutTotal := 0, 0
	oversizeFalse, oversizeTotal := 0, 0
	underestimated := 0

	for _, a := range rows {
		out.RecoveryAttempts += a.RecoveryAttempts
		out.RecoverySuccesses += a.RecoverySuccesses
		out.RecoveryProgress += a.RecoveryProgress
		out.RecoveryModelCalls += a.RecoveryModelCalls
		out.RecoveryInputTokens += a.RecoveryInputTokens
		out.RecoveryOutputTokens += a.RecoveryOutputTokens
		out.RecoveryCachedTokens += a.RecoveryCachedTokens
		out.RecoveryUsageReports += a.RecoveryUsageReports
		out.RecoveryToolCalls += a.RecoveryToolCalls
		for _, event := range a.RecoveryEvents {
			out.RecoveryMS += event.ElapsedMS
		}
		if a.RecoveryAttempts > 0 {
			out.AttemptsWithRecovery++
			if !a.PublicationReplayed && (a.RecoverySuccesses > 0 || a.RecoveryProgress > 0) && (a.Outcome == "approved" || a.Outcome == "commented" || a.Outcome == "changes_requested") {
				out.RecoveredCompletions++
			}
		}
		if a.Truncated || a.PublicationReplayed || a.Effort <= 0 || a.ModelMS <= 0 {
			continue
		}
		rate := a.Rate
		if rate <= 0 {
			rate = fallbackRate
		}
		predMin := float64((a.Effort + rate - 1) / rate)
		actualMin := float64(a.ModelMS) / 60000.0
		switch a.Outcome {
		case "approved", "commented", "changes_requested":
			out.Samples++
			out.CompletedSamples++
			ae := math.Abs(predMin - actualMin)
			aes = append(aes, ae)
			sumAE += ae
			if a.BudgetMinutes > 0 && predMin > float64(a.BudgetMinutes) {
				oversizeTotal++
				if actualMin <= float64(a.BudgetMinutes) {
					oversizeFalse++
				}
			}
			if predMin < actualMin {
				underestimated++
			}
		case "timeout":
			out.Samples++
			out.TimeoutSamples++
			timeoutTotal++
			if a.BudgetMinutes > 0 && predMin > float64(a.BudgetMinutes) {
				timeoutPred++
			}
		}
	}
	if out.CompletedSamples > 0 {
		mae := sumAE / float64(out.CompletedSamples)
		out.MAE = &mae
		out.MedianAE = medianFloatPtr(aes)
		out.UnderestimatedRate = ratio(underestimated, out.CompletedSamples)
	}
	out.TimeoutPredictionRecall = ratio(timeoutPred, timeoutTotal)
	out.FalseOversizeRate = ratio(oversizeFalse, oversizeTotal)
	out.RecoveryPassSuccessRate = ratio(out.RecoverySuccesses, out.RecoveryAttempts)
	out.RecoveredCompletionRate = ratio(out.RecoveredCompletions, out.AttemptsWithRecovery)
	return out
}

func meanPtr(vals []float64) *float64 {
	if len(vals) == 0 {
		return nil
	}
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	m := sum / float64(len(vals))
	return &m
}

func medianIntPtr(vals []int) *float64 {
	if len(vals) == 0 {
		return nil
	}
	cp := slices.Clone(vals)
	sort.Ints(cp)
	n := len(cp)
	var m float64
	if n%2 == 1 {
		m = float64(cp[n/2])
	} else {
		m = float64(cp[n/2-1]+cp[n/2]) / 2.0
	}
	return &m
}

func medianFloatPtr(vals []float64) *float64 {
	if len(vals) == 0 {
		return nil
	}
	cp := slices.Clone(vals)
	sort.Float64s(cp)
	n := len(cp)
	var m float64
	if n%2 == 1 {
		m = cp[n/2]
	} else {
		m = (cp[n/2-1] + cp[n/2]) / 2.0
	}
	return &m
}

func fmtPct(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", *p*100)
}

func fmtFloat(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%.2f", *p)
}

func writeReport(w io.Writer, rep EvalReport, format string) error {
	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	s := rep.Summary
	_, _ = fmt.Fprintf(w, "Evaluation Report (dataset=%s variant=%s)\n", rep.Dataset, rep.Variant)
	_, _ = fmt.Fprintf(w, "  Cases: %d (complete=%d, incomplete=%d, timeouts=%d)\n", s.Cases, s.CompleteCases, s.IncompleteCases, s.GenuineTimeouts)
	_, _ = fmt.Fprintf(w, "  First-round recall: %s (%d/%d)\n", fmtPct(s.FirstRoundRecall), s.FirstRoundFound, s.KnownDefects)
	_, _ = fmt.Fprintf(w, "  Finding precision:  %s (%d/%d; unadjudicated=%d)\n", fmtPct(s.FindingPrecision), s.ValidFindings, s.AdjudicatedFindings, s.UnadjudicatedFindings)
	_, _ = fmt.Fprintf(w, "  Blocking precision: %s (%d/%d)\n", fmtPct(s.BlockingPrecision), s.ValidBlocking, s.AdjudicatedBlocking)
	_, _ = fmt.Fprintf(w, "  Evidence coverage:  %s (%d/%d)\n", fmtPct(s.EvidenceCoverage), s.EvidenceDone, s.EvidenceTotal)
	_, _ = fmt.Fprintf(w, "  Duplicate rate:     %s (%d/%d)\n", fmtPct(s.DuplicateFindingRate), s.DuplicateFindings, s.TotalFindings)
	_, _ = fmt.Fprintf(w, "  Complete rate:      %s | Timeout rate: %s\n", fmtPct(s.CompleteReviewRate), fmtPct(s.TimeoutRate))
	_, _ = fmt.Fprintf(w, "  Macro PR: recall=%s precision=%s coverage=%s (n=%d)\n", fmtPct(rep.MacroPR.MeanFirstRoundRecall), fmtPct(rep.MacroPR.MeanFindingPrecision), fmtPct(rep.MacroPR.MeanEvidenceCoverage), rep.MacroPR.PRCount)
	_, _ = fmt.Fprintf(w, "  Convergence: median_revisions=%s converged=%d/%d\n", fmtFloat(rep.Convergence.MedianRevisions), rep.Convergence.ConvergedPRs, rep.Convergence.PRCount)
	if rep.BiasSensitivity != nil {
		_, _ = fmt.Fprintf(w, "  Bias sensitivity: %s (%d/%d perturbed pairs changed)\n", fmtPct(rep.BiasSensitivity.Sensitivity), rep.BiasSensitivity.ChangedPairs, rep.BiasSensitivity.PerturbedPairs)
	}
	_, _ = fmt.Fprintf(w, "  Missing data: missing_usage=%d unadjudicated=%d missing_results=%d\n", rep.MissingData.MissingUsageTelemetry, rep.MissingData.UnadjudicatedFindings, rep.MissingData.MissingCaseResults)
	return nil
}

func writeComparison(w io.Writer, cmp ComparisonReport, format string) error {
	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(cmp)
	}
	_, _ = fmt.Fprintf(w, "Comparison: baseline=%s vs candidate=%s (paired_prs=%d)\n", cmp.BaselineVariant, cmp.CandidateVariant, cmp.PairedPRs)
	keys := make([]string, 0, len(cmp.Deltas))
	for k := range cmp.Deltas {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		d := cmp.Deltas[k]
		ci := ""
		if d.CI95Low != nil && d.CI95High != nil {
			ci = fmt.Sprintf(" [95%% CI %+.1f%%..%+.1f%%]", *d.CI95Low*100, *d.CI95High*100)
		}
		_, _ = fmt.Fprintf(w, "  %-32s %s -> %s (delta=%s%s)\n", k, fmtPct(d.Baseline), fmtPct(d.Candidate), fmtPct(d.Absolute), ci)
	}
	return nil
}
