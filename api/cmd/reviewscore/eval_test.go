package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

func TestEvaluateAndCompareFixtures(t *testing.T) {
	ds, err := loadDataset("testdata/dataset_v2.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := validateDataset(ds); err != nil {
		t.Fatal(err)
	}
	base, err := loadResults("testdata/baseline_results.json")
	if err != nil {
		t.Fatal(err)
	}
	cand, err := loadResults("testdata/candidate_results.json")
	if err != nil {
		t.Fatal(err)
	}
	bRep := evaluateDataset(ds, base)
	if bRep.Summary.FirstRoundRecall == nil || *bRep.Summary.FirstRoundRecall != 0.5 {
		t.Fatalf("baseline recall: %+v", bRep.Summary)
	}
	// Unlabeled findings must stay separate and never count as false positives.
	if bRep.Summary.UnadjudicatedFindings != 1 || bRep.Summary.AdjudicatedFindings != 3 {
		t.Fatalf("unadjudicated mixed into precision: %+v", bRep.Summary)
	}
	if bRep.Summary.FindingPrecision == nil || (*bRep.Summary.FindingPrecision-2.0/3.0) > 1e-6 {
		t.Fatalf("baseline precision: %+v", bRep.Summary)
	}
	cRep := evaluateDataset(ds, cand)
	if cRep.Summary.FirstRoundRecall == nil || *cRep.Summary.FirstRoundRecall != 1.0 {
		t.Fatalf("candidate recall: %+v", cRep.Summary)
	}
	if cRep.BiasSensitivity == nil || cRep.BiasSensitivity.ChangedPairs != 0 || cRep.BiasSensitivity.PerturbedPairs != 1 {
		t.Fatalf("unexpected bias sensitivity: %+v", cRep.BiasSensitivity)
	}
	cmp := compareResults(ds, base, cand)
	if cmp.PairedPRs != 2 || cmp.Deltas["first_round_known_defect_recall"].Absolute == nil || *cmp.Deltas["first_round_known_defect_recall"].Absolute != 0.5 {
		t.Fatalf("bad comparison: %+v", cmp)
	}
	var buf bytes.Buffer
	if err := writeReport(&buf, cRep, "text"); err != nil || !strings.Contains(buf.String(), "100.0%") {
		t.Fatalf("report render failed: %v %s", err, buf.String())
	}
}

func TestReplayLeakageFirewallAndZeroDenominators(t *testing.T) {
	ds, err := loadDataset("testdata/dataset_v2.json")
	if err != nil {
		t.Fatal(err)
	}
	isolated := buildIsolatedReplayInputs(ds)
	raw, _ := json.Marshal(isolated)
	for _, secret := range []string{"ground_truth", "fp-style-1", "non-atomic claim check", "future_revisions"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("ground truth leaked into replay input: %s", secret)
		}
	}
	// Reject datasets leaking future SHAs into model-visible input.
	bad := ds
	bad.Cases = append([]Case(nil), ds.Cases...)
	bad.Cases[0].Input.Body = "see later fix 3333333333333333333333333333333333333333"
	if err := validateDataset(bad); err == nil {
		t.Fatal("accepted leaked future revision in body")
	}
	// Zero denominators must be nil, never 1.0 (100%).
	empty := evaluateDataset(Dataset{SchemaVersion: datasetSchemaV2}, ReplayResults{})
	if empty.Summary.FirstRoundRecall != nil || empty.Summary.FindingPrecision != nil || empty.Summary.EvidenceCoverage != nil || empty.Summary.TimeoutRate != nil {
		t.Fatalf("zero denominator returned non-nil: %+v", empty.Summary)
	}
}

func TestBacktestAttempts(t *testing.T) {
	rows := []queue.ReviewAttempt{
		{Outcome: "approved", Effort: 1000, Rate: 100, BudgetMinutes: 15, ModelMS: 600000, RecoveryAttempts: 2, RecoverySuccesses: 1, RecoveryModelCalls: 2, RecoveryInputTokens: 100, RecoveryOutputTokens: 40, RecoveryCachedTokens: 10, RecoveryUsageReports: 2, RecoveryToolCalls: 6, RecoveryEvents: []queue.RecoveryEvent{{ElapsedMS: 30000}, {ElapsedMS: 20000}}}, // pred 10, actual 10
		{Outcome: "approved", Effort: 1600, Rate: 100, BudgetMinutes: 15, ModelMS: 720000}, // pred 16 (>15), actual 12 (false oversize)
		{Outcome: "timeout", Effort: 2000, Rate: 100, BudgetMinutes: 15, ModelMS: 900000},  // pred 20 (>15), timeout hit
		{Outcome: "cancelled", Effort: 9000, Rate: 100, BudgetMinutes: 15, ModelMS: 5000},  // excluded
	}
	bt := backtestAttempts(rows, 100)
	if bt.Samples != 3 || bt.CompletedSamples != 2 || bt.TimeoutSamples != 1 {
		t.Fatalf("unexpected counts: %+v", bt)
	}
	if bt.MAE == nil || *bt.MAE != 2.0 || bt.FalseOversizeRate == nil || *bt.FalseOversizeRate != 1.0 || bt.TimeoutPredictionRecall == nil || *bt.TimeoutPredictionRecall != 1.0 {
		t.Fatalf("unexpected backtest: %+v", bt)
	}
	if bt.RecoveryAttempts != 2 || bt.RecoverySuccesses != 1 || bt.RecoveryMS != 50000 || bt.RecoveryModelCalls != 2 || bt.RecoveryInputTokens != 100 || bt.RecoveryOutputTokens != 40 || bt.RecoveryCachedTokens != 10 || bt.RecoveryUsageReports != 2 || bt.RecoveryToolCalls != 6 || bt.AttemptsWithRecovery != 1 || bt.RecoveredCompletions != 1 || bt.RecoveryPassSuccessRate == nil || *bt.RecoveryPassSuccessRate != 0.5 || bt.RecoveredCompletionRate == nil || *bt.RecoveredCompletionRate != 1.0 {
		t.Fatalf("unexpected recovery backtest telemetry: %+v", bt)
	}
}

// A timeout on the final revision is censorship, not a clean bill: even
// with zero blocking findings recorded, the PR must not score as converged.
func TestConvergenceRequiresFinalRevisionComplete(t *testing.T) {
	ds := Dataset{
		SchemaVersion: datasetSchemaV2,
		Cases: []Case{
			{
				ID:    "c-r1",
				Round: 1,
				Input: ModelInput{Repo: "o/r", PRNumber: 1, HeadSHA: "h1", BaseSHA: "b1"},
			},
			{
				ID:    "c-r2",
				Round: 2,
				Input: ModelInput{Repo: "o/r", PRNumber: 1, HeadSHA: "h2", BaseSHA: "b1"},
			},
		},
	}
	results := ReplayResults{
		SchemaVersion: datasetSchemaV2,
		Cases: []CaseResult{
			// Round 1 completes cleanly — no blocking findings.
			{CaseID: "c-r1", Repo: "o/r", PRNumber: 1, Round: 1, HeadSHA: "h1", Complete: true},
			// Round 2 (the final revision) times out incomplete.
			{CaseID: "c-r2", Repo: "o/r", PRNumber: 1, Round: 2, HeadSHA: "h2", Complete: false, TimeoutCategory: "budget_exhausted"},
		},
	}
	rep := evaluateDataset(ds, results)
	for pk, pr := range rep.ByPR {
		if pr.Converged {
			t.Fatalf("final-revision timeout scored as converged: %s %+v", pk, pr)
		}
	}
	if rep.Convergence.ConvergedPRs != 0 {
		t.Fatalf("converged count %d, want 0", rep.Convergence.ConvergedPRs)
	}

	// Control: final round complete with no blockers DOES converge.
	results.Cases[1].Complete = true
	results.Cases[1].TimeoutCategory = ""
	rep = evaluateDataset(ds, results)
	if rep.Convergence.ConvergedPRs != 1 {
		t.Fatalf("clean final revision not converged: %+v", rep.Convergence)
	}
}
