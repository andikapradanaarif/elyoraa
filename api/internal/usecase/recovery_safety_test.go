package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestRecoveryPreservesOutstandingEvidence(t *testing.T) {
	p := &reviewProgress{patches: map[string]string{"unread.go": "patch"}}
	p.start(time.Now().Add(time.Minute))
	p.startTargeted(time.Now().Add(time.Minute), nil)
	p.clearRecoveryTargets()
	out := &domain.Output{FilesReviewed: []string{"unread.go"}}
	if p.unseen(out) != 1 || len(out.FilesReviewed) != 0 {
		t.Fatalf("outstanding patch or invalid claim lost: %+v", out)
	}
}

func TestStructuredRepairCannotDropHighFinding(t *testing.T) {
	raw := `{"files_reviewed":["x.go"],"passes_completed":["correctness","error_handling","security","concurrency","compatibility","maintainability"],"comments":[{"path":"x.go","line":1,"severity":"high","body":"Lost write","root_cause":"Missing lock","baseline":"Locked","verification":"parallel test"}]`
	out := &domain.Output{Summary: "ok", HighSeveritySweep: "ok", FilesReviewed: []string{"x.go"}, PassesCompleted: []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"}, Comments: []domain.Comment{}}
	if err := validateRecoveryCandidate(&domain.Output{}, out, nil, nil, nil, recoveryObjective{Kind: "structured_output", MalformedExcerpt: raw}); err == nil {
		t.Fatal("repair allowed dropping high finding")
	}
}

func TestSemanticRecoveryRejectsPartialResult(t *testing.T) {
	out := &domain.Output{Summary: "ok", HighSeveritySweep: "ok", Comments: []domain.Comment{}, Partial: true}
	if err := validateRecoveryCandidate(&domain.Output{Summary: "ok"}, out, nil, nil, nil, recoveryObjective{Kind: "semantic"}); err == nil {
		t.Fatal("partial semantic recovery accepted")
	}
}

func TestCheckpointRejectsUnrelatedDowngrade(t *testing.T) {
	p := newReviewProgress(&github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}, {Path: "b.go"}}})
	p.start(time.Now().Add(time.Minute))
	if _, err := p.save([]byte(`{"comments":[{"path":"a.go","line":1,"severity":"high","body":"data loss"}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.save([]byte(`{"comments":[{"checkpoint_id":"cp_0001","path":"b.go","line":2,"severity":"low","body":"typo"}]}`)); err == nil {
		t.Fatal("accepted unrelated severity downgrade")
	}
}

func TestTargetedEvidenceReceiptTransitions(t *testing.T) {
	patch := strings.Repeat("x", diffPageBytes+20)
	p := newReviewProgress(&github.PRInfo{Files: []*github.FileInfo{{Path: "a"}, {Path: "b"}, {Path: "c"}}, HeadSHA: "one"})
	p.patches = map[string]string{"a": patch, "b": "patch b", "c": "patch c"}
	deadline := time.Now().Add(time.Minute)
	p.start(deadline)
	if _, err := p.diffPage("a", patch, 0); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"checkpoint", "semantic", "location"} {
		stage, version := p.stageRecovery(recoveryObjective{Kind: kind})
		stage.startTargeted(deadline, nil)
		if !p.finishRecovery(t.Context(), stage, version, true) || len(p.pendingPatchPaths()) != 3 {
			t.Fatalf("%s lost evidence obligations", kind)
		}
	}
	stage, version := p.stageRecovery(recoveryObjective{Kind: "evidence"})
	stage.startTargeted(deadline, []string{"a"})
	if _, err := stage.diffPage("a", patch, diffPageBytes); err == nil {
		t.Fatal("a new session used an earlier session's offset")
	}
	if _, err := stage.diffPage("b", "patch b", 0); err == nil {
		t.Fatal("out-of-scope receipt advanced")
	}
	if _, err := stage.diffPage("a", strings.Replace(patch, "x", "y", 1), 0); err == nil {
		t.Fatal("same path accepted different content")
	}
	if _, err := stage.diffPage("a", patch, 0); err != nil {
		t.Fatal(err)
	}
	var commit func()
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), deliveryKey{}, &commit))
	if _, err := stage.diffPageContext(ctx, "a", patch, diffPageBytes); err != nil {
		t.Fatal(err)
	}
	if !stage.sessionNeedsPatch("a") {
		t.Fatal("receipt completed before successful delivery")
	}
	cancel()
	commit()
	if !stage.sessionNeedsPatch("a") {
		t.Fatal("cancelled delivery completed a receipt")
	}
	if _, err := stage.diffPage("a", patch, diffPageBytes); err != nil {
		t.Fatal(err)
	}
	if !p.finishRecovery(t.Context(), stage, version, false) || len(p.pendingPatchPaths()) != 3 {
		t.Fatal("failed recovery committed its receipts")
	}
	stage, version = p.stageRecovery(recoveryObjective{Kind: "evidence"})
	stage.startTargeted(deadline, []string{"a"})
	for _, offset := range []int64{0, 10, diffPageBytes} {
		if _, err := stage.diffPage("a", patch, offset); err != nil {
			t.Fatal(err)
		}
	}
	if !p.finishRecovery(t.Context(), stage, version, true) || !slices.Equal(p.pendingPatchPaths(), []string{"b", "c"}) {
		t.Fatalf("targeted completion changed other obligations: %v", p.pendingPatchPaths())
	}
	stage, version = p.stageRecovery(recoveryObjective{Kind: "evidence"})
	stage.startTargeted(deadline, []string{"a"})
	if !stage.sessionNeedsPatch("a") || len(stage.pendingPatchPaths()) != 2 {
		t.Fatal("required fresh context incorrectly changed review-wide debt")
	}
	p.head = "two"
	if p.finishRecovery(t.Context(), stage, version, true) {
		t.Fatal("stale session modified a different revision")
	}
	stage.clearRecoveryTargets()
	if _, err := stage.diffPage("a", patch, 0); err == nil {
		t.Fatal("closed session accepted evidence")
	}
}

func TestCheckpointAtomicUpdateAndFailedTransaction(t *testing.T) {
	p := newReviewProgress(&github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}, {Path: "b.go"}}})
	deadline := time.Now().Add(time.Minute)
	p.start(deadline)
	saveTestCheckpoint(t, p, `{"comments":[{"path":"a.go","line":1,"severity":"high","root_cause":"race on shared cache","body":"Concurrent writes can panic"},{"path":"b.go","line":2,"severity":"medium","root_cause":"retries duplicate refunds","body":"Refund is duplicated"}]}`)
	before := p.checkpointLedger()
	bad := []string{
		`{"files_reviewed":["a.go"],"comments":[{"checkpoint_id":"cp_0001","path":"a.go","line":3,"severity":"high","root_cause":"race on shared cache","body":"Concurrent writes can panic"},{"checkpoint_id":"cp_0002","path":"b.go","line":2,"severity":"low","root_cause":"retries duplicate refunds","body":"Refund is duplicated"}]}`,
		`{"comments":[{"checkpoint_id":"cp_0001","path":"a.go","line":1,"severity":"high","root_cause":"unrelated body on same line","body":"Age boundary is incorrect"}]}`,
		`{"comments":[{"checkpoint_id":"cp_0001","path":"a.go","line":1,"severity":"high","root_cause":"race on shared cache","body":"An age threshold tolerates expired invitations"}]}`,
		`{"comments":[{"checkpoint_id":"cp_0001","path":"a.go","line":1,"severity":"high","body":" "}]}`,
		`{"comments":[{"checkpoint_id":"cp_0001","path":"a.go","line":1,"severity":"high","root_cause":"race on shared cache","body":"Concurrent writes can panic"},{"checkpoint_id":"cp_0001","path":"a.go","line":1,"severity":"high","root_cause":"race on shared cache","body":"Concurrent writes can panic"}]}`,
	}
	for _, raw := range bad {
		if _, err := p.save([]byte(raw)); err == nil || !reflect.DeepEqual(before, p.checkpointLedger()) || len(p.snapshot().FilesReviewed) != 0 {
			t.Fatalf("bad checkpoint operation mutated state: %s", raw)
		}
	}
	stage, version := p.stageRecovery(recoveryObjective{Kind: "checkpoint", CheckpointIDs: []string{"cp_0001"}})
	stage.startTargeted(deadline, nil)
	stage.recordWitness("a.go", "if ready { return cached }")
	saveTestCheckpoint(t, stage, `{"retract":{"checkpoint_id":"cp_0001","evidence":"if ready { return cached }","rationale":"The current guard returns before the disputed cache write."}}`)
	saveTestCheckpoint(t, stage, `{"comments":[{"path":"a.go","line":5,"severity":"high","body":"New blocking lead"}]}`)
	if !p.finishRecovery(t.Context(), stage, version, false) {
		t.Fatal("failed transaction could not preserve new leads")
	}
	after := p.checkpointLedger()
	if len(after) != 3 || !reflect.DeepEqual(before, after[:2]) || after[2].State != checkpointUnresolved {
		t.Fatalf("failed transaction committed a retraction or lost a blocker: %+v", after)
	}
	if p.finishRecovery(t.Context(), stage, version, true) {
		t.Fatal("stale recovery committed twice")
	}
}

func TestExplicitCheckpointConflictingConditions(t *testing.T) {
	base := domain.Comment{Path: "migration.sql", Line: 4, Severity: "high", Symbol: "Apply",
		RootCause: "renamed deployed migration leaves applied schema stale", Trigger: "already applied", Consequence: "orphaned rollback name",
		Body: "Renaming the deployed migration leaves applied schema stale"}
	for _, change := range []func(*domain.Comment){
		func(c *domain.Comment) { c.Trigger = "never applied" },
		func(c *domain.Comment) { c.Consequence = "fresh schema boot fails" },
		func(c *domain.Comment) { c.Symbol = "Rollback" },
		func(c *domain.Comment) { c.RootCause = "rename does not leave applied schema stale" },
	} {
		other := base
		change(&other)
		other.CheckpointID = "cp_0001"
		out := &domain.Output{Comments: []domain.Comment{other}}
		_, reason := applyCheckpointReconciliation(out, []checkpointRecord{{ID: "cp_0001", Comment: base, State: checkpointSaved}}, nil)
		if reason == "" || !containsComment(out.Comments, base) {
			t.Fatalf("contradictory explicit reference eclipsed original: %+v", other)
		}
	}
}

func TestFinalReviewGateRejectsIncompleteState(t *testing.T) {
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 1, BaseSHA: "base", HeadSHA: "head"}
	policy := domain.RepoConfig{AutoApprove: true}
	for _, tc := range []struct {
		name   string
		change func(*github.PRInfo, *reviewProgress, *domain.Output)
		cancel bool
	}{
		{name: "partial", change: func(_ *github.PRInfo, _ *reviewProgress, o *domain.Output) { o.Partial = true }},
		{name: "manifest", change: func(pr *github.PRInfo, _ *reviewProgress, _ *domain.Output) { pr.FilesTruncated = true }},
		{name: "target", change: func(pr *github.PRInfo, _ *reviewProgress, _ *domain.Output) { pr.HeadSHA = "stale" }},
		{name: "file claim", change: func(_ *github.PRInfo, _ *reviewProgress, o *domain.Output) { o.FilesReviewed = nil }},
		{name: "risk pass", change: func(_ *github.PRInfo, _ *reviewProgress, o *domain.Output) { o.PassesCompleted = o.PassesCompleted[:5] }},
		{name: "summary", change: func(_ *github.PRInfo, _ *reviewProgress, o *domain.Output) { o.Summary = "" }},
		{name: "sweep", change: func(_ *github.PRInfo, _ *reviewProgress, o *domain.Output) { o.HighSeveritySweep = "" }},
		{name: "severity", change: func(_ *github.PRInfo, _ *reviewProgress, o *domain.Output) {
			o.Comments = append(o.Comments, domain.Comment{Path: "a.go", Line: 1, Severity: "unknown", Body: "finding", Verification: "check", Baseline: "base", RootCause: "cause"})
		}},
		{name: "receipt", change: func(_ *github.PRInfo, p *reviewProgress, _ *domain.Output) { p.offsets["a.go"] = 0 }},
		{name: "checkpoint", change: func(_ *github.PRInfo, p *reviewProgress, _ *domain.Output) {
			p.checkpoints["cp_0001"] = &checkpointRecord{ID: "cp_0001", State: checkpointConfirmed, Comment: domain.Comment{Path: "a.go", Line: 1, Severity: "high", Body: "unconfirmed"}}
		}},
		{name: "cancelled", cancel: true},
		{name: "complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := &github.PRInfo{Owner: j.Owner, Repo: j.Repo, Number: j.PRNumber, BaseSHA: j.BaseSHA, HeadSHA: j.HeadSHA, Files: []*github.FileInfo{{Path: "a.go"}}}
			p := newReviewProgress(pr)
			p.start(time.Now().Add(time.Minute))
			out := &domain.Output{Summary: "ok", HighSeveritySweep: "checked", FilesReviewed: []string{"a.go"},
				PassesCompleted: []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"}, Comments: []domain.Comment{}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.change != nil {
				tc.change(pr, p, out)
			}
			if tc.cancel {
				cancel()
			}
			got, err := validateFinalReview(ctx, j, pr, p, out, nil, policy, locationPlan{})
			if tc.name == "complete" {
				if err != nil || got.state != "APPROVE" {
					t.Fatalf("valid clean review was not publishable: %v", err)
				}
				got, err := validateFinalReview(ctx, j, pr, p, out, nil, domain.RepoConfig{}, locationPlan{})
				if err != nil || got.state != "COMMENT" {
					t.Fatalf("valid review with auto-approval disabled: %v, %s", err, got.state)
				}
			} else if err == nil || got.state == "APPROVE" {
				t.Fatal("incomplete review obtained publication authority")
			}
		})
	}
}

func FuzzMalformedRepairPreservesFindings(f *testing.F) {
	f.Add("Lost update", "high", false)
	f.Add("Missed log", "low", true)
	f.Add("Lost wakeup", "medium", false)
	f.Fuzz(func(t *testing.T, body, severity string, truncated bool) {
		if len(body) == 0 || len(body) > 512 || !utf8.ValidString(body) || checkpointSeverityRank(severity) == 0 {
			return
		}
		original := &domain.Output{Summary: "assessment", HighSeveritySweep: "checked", Comments: []domain.Comment{
			{Path: "a.go", Line: 1, Body: body, Severity: severity, Baseline: "base", RootCause: "cause", Verification: "test"},
		}}
		raw, err := json.Marshal(original)
		if err != nil {
			t.Fatal(err)
		}
		if truncated {
			raw = raw[:bytes.Index(raw, []byte(`],"follow_ups"`))]
		}
		clean := cloneOutput(original)
		clean.Comments = []domain.Comment{}
		if validateStructuredRepairEvidence(&domain.Output{}, clean, nil, string(raw)) == nil {
			t.Fatal("formatting repair erased a finding")
		}
	})
}

func TestStructuredSalvageRequiresUnambiguousFields(t *testing.T) {
	const evidence = `"partial":false,"summary":"assessment","high_severity_sweep":"checked","files_reviewed":["a.go"],"passes_completed":["correctness"]`
	const high = `{"path":"a.go","line":1,"severity":"high","body":"Lost update","root_cause":"missing lock","baseline":"base serialized","verification":"repeat write"}`
	const low = `{"path":"a.go","line":2,"severity":"low","body":"Wrong count","root_cause":"double increment","baseline":"one increment","verification":"check count"}`
	valid := "{" + evidence + `,"comments":[` + high + "," + low + `]`
	extracted := salvageReview(valid + "}")
	candidate := cloneOutput(&extracted.Output)
	if err := validateStructuredRepairEvidence(&domain.Output{}, candidate, nil, valid); err != nil {
		t.Fatalf("faithful two-finding salvage failed: %v", err)
	}
	for _, raw := range []string{
		"{" + evidence + `,"comments":[` + high + "," + low[:50],
		valid + `,"comments":[]}`,
		valid + `,"FILES_REVIEWED":["b.go"]}`,
		valid + `,"commentſ":[]}`,
		valid + `,"remaining_uncertainties":["could not inspect a.go"]}`,
		strings.Replace(valid, `"files_reviewed":["a.go"]`, `"remaining_files":["a.go"]`, 1),
		strings.Replace(valid, `"passes_completed":["correctness"]`, `"example":"correctness"`, 1),
		strings.Replace(valid, `"partial":false`, `"partial":true`, 1),
		"Example: " + valid + "}",
		"```json\n" + valid + "}\n```\n```json\n{}\n```",
	} {
		if err := validateStructuredRepairEvidence(&domain.Output{}, candidate, nil, raw); err == nil {
			t.Fatalf("ambiguous or incomplete raw evidence validated: %q", raw)
		}
	}
	for i := range len(candidate.Comments) {
		missing := cloneOutput(candidate)
		missing.Comments = slices.Delete(missing.Comments, i, i+1)
		if err := validateStructuredRepairEvidence(&domain.Output{}, missing, nil, valid); err == nil {
			t.Fatal("one of two source findings disappeared")
		}
	}
}

func TestRecoveryPromptScopedInputs(t *testing.T) {
	r, _ := recoveryFixture(t, "{}")
	j := &domain.Review{Owner: "owner", Repo: "repo", Body: "current acceptance criteria"}
	base := &domain.Output{Summary: "previous assessment", Comments: []domain.Comment{
		{Path: "a.go", Body: "targeted finding content"}, {Path: "b.go", Body: "unrelated discovery"},
	}, PriorFindings: []domain.PriorFindingStatus{{Evidence: "historical marker"}}}
	ledger := []checkpointRecord{
		{ID: "cp_0001", Comment: base.Comments[0], State: checkpointSaved},
		{ID: "cp_0002", Comment: base.Comments[1], State: checkpointSaved},
	}
	for _, obj := range []recoveryObjective{
		{Kind: "evidence", MissingFiles: []string{"missing.go"}, Guidelines: "repository invariant"},
		{Kind: "checkpoint", CheckpointIDs: []string{"cp_0001"}},
		{Kind: "location", FindingIndices: []int{0}},
	} {
		prompt, err := r.renderRecoveryPrompt(j, base, ledger, obj)
		if err != nil {
			t.Fatal(err)
		}
		changed := cloneOutput(base)
		changed.PriorFindings[0].Evidence = "a different historical marker"
		second, err := r.renderRecoveryPrompt(j, changed, ledger, obj)
		if err != nil || second != prompt {
			t.Fatal("historical findings changed recovery input")
		}
		if strings.Contains(prompt, "unrelated discovery") || strings.Contains(prompt, "cp_0002") || strings.Contains(prompt, "previous assessment") {
			t.Fatalf("unrelated findings leaked into %s", obj.Kind)
		}
		if strings.Contains(prompt, "targeted finding content") == obj.continuation() {
			t.Fatalf("finding scope incorrect in %s", obj.Kind)
		}
	}
}

func TestExplicitIncompleteFieldsCannotApprove(t *testing.T) {
	for _, extra := range []string{`"remaining_files":["a.go"]`, `"coverage_complete":false`, `"inspection_incomplete":true`} {
		out, err := parseReviewOutput(`{"partial":false,"comments":[],` + extra + `}`)
		if err != nil || !out.Partial || !outstandingReviewWork(out) {
			t.Fatalf("ignored explicit incomplete work: %s, %v", extra, err)
		}
	}
	if _, err := parseReviewOutput(`{"comments":[{"severity":"high"}],"commentſ":[]}`); err == nil {
		t.Fatal("Unicode alias bypassed duplicate finding inventory validation")
	}
}

func TestOutstandingReceiptCannotDisappearWithCursor(t *testing.T) {
	p := &reviewProgress{patches: map[string]string{"a.go": "patch"}}
	p.start(time.Now().Add(time.Minute))
	delete(p.offsets, "a.go")
	out := &domain.Output{FilesReviewed: []string{"a.go"}}
	if p.unseen(out) != 1 || len(out.FilesReviewed) != 0 {
		t.Fatal("dropping the cursor invalidated the evidence requirement")
	}
}

func TestCheckpointMutationHistoryIsBounded(t *testing.T) {
	p := newReviewProgress(&github.PRInfo{Files: []*github.FileInfo{{Path: "a.go", PreviousPath: "old.go"}}})
	p.start(time.Now().Add(time.Minute))
	saveTestCheckpoint(t, p, `{"comments":[{"path":"old.go","line":1,"severity":"high","root_cause":"write can race","body":"Data race leaves cache corrupt"}]}`)
	for i := 2; i < maxCheckpointEvents-1; i++ {
		saveTestCheckpoint(t, p, fmt.Sprintf(`{"comments":[{"checkpoint_id":"cp_0001","path":"a.go","line":%d,"severity":"high","root_cause":"write can race","body":"Data race leaves cache corrupt","verification":"A concurrent write can corrupt the cache"}]}`, i))
	}
	if _, err := p.save([]byte(`{"comments":[{"checkpoint_id":"cp_0001","path":"a.go","line":40,"severity":"high","root_cause":"write can race","body":"Data race leaves cache corrupt"}]}`)); err == nil {
		t.Fatal("accepted unbounded checkpoint history")
	}
	ledger := p.checkpointLedger()
	if ledger[0].Original.Path != "old.go" || ledger[0].Comment.Path != "a.go" || len(ledger[0].History) != maxCheckpointEvents-2 {
		t.Fatalf("mutation lost the original identity or exceeded its capacity: %+v", ledger[0])
	}
}

func TestContinuationCannotEraseDeclaredUncertainty(t *testing.T) {
	base, err := parseReviewOutput(`{"partial":true,"remaining_uncertainties":["deployment contract unknown"],"comments":[]}`)
	if err != nil {
		t.Fatal(err)
	}
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	delta := &domain.Output{Summary: "complete", HighSeveritySweep: "checked", FilesReviewed: []string{"a.go"},
		PassesCompleted: []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"}, Comments: []domain.Comment{}}
	next, err := mergeRecoveryOutput(base, delta, nil, pr, recoveryObjective{Kind: "coverage", MissingFiles: delta.FilesReviewed, MissingPasses: delta.PassesCompleted})
	if err != nil || !next.UnresolvedWork || fullCoverage(pr, next) {
		t.Fatalf("an unrelated continuation cleared uncertainty: %+v, %v", next, err)
	}
}

func TestRecoveryTerminalNoteDistinguishesSkipReasons(t *testing.T) {
	for _, tc := range []struct{ result, code, want string }{
		{"skipped", "recovery_disabled", "disabled"},
		{"skipped", "budget_exhausted", "budget was exhausted"},
		{"skipped", "unspecified_incomplete_work", "could not identify"},
		{"skipped", "stale_target", "revision changed"},
		{"skipped", "target_unverified", "could not be verified"},
		{"skipped", "insufficient_time", "Too little time"},
		{"skipped", "objective_too_broad", "scope exceeded"},
		{"failed", "no_targeted_progress", "no measurable progress"},
		{"failed", "inspection_evidence_missing", "did not retrieve all evidence"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			obs := &queue.ReviewAttempt{RecoveryEvents: []queue.RecoveryEvent{{Kind: "coverage", Result: tc.result, Detail: tc.code}}}
			if got := recoveryTerminalNote(obs, "coverage"); !strings.Contains(got, tc.want) {
				t.Fatalf("message %q does not explain %s", got, tc.code)
			}
		})
	}
}

func TestRecoveredAuditRequiresReceiptFromCurrentSession(t *testing.T) {
	p := &reviewProgress{patches: map[string]string{"a.go": "patch"}}
	deadline := time.Now().Add(time.Minute)
	p.start(deadline)
	if _, err := p.diffPage("a.go", "patch", 0); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []recoveryObjective{
		{Kind: "coverage", InspectionPaths: []string{"a.go"}, MissingPasses: []string{"security"}},
		{Kind: "coverage", InspectionPaths: []string{"a.go"}, SweepNeeded: true},
	} {
		stage, _ := p.stageRecovery(obj)
		stage.startTargeted(deadline, obj.InspectionPaths)
		claims := &domain.Output{PassesCompleted: obj.MissingPasses, HighSeveritySweep: "impact checked"}
		if err := stage.validateInspectionEvidence(&domain.Output{}, claims, obj); err == nil {
			t.Fatal("previous model's complete receipt authorized a new audit")
		}
		if _, err := stage.diffPage("a.go", "patch", 0); err != nil {
			t.Fatal(err)
		}
		stage.sealToolSession()
		if err := stage.validateInspectionEvidence(&domain.Output{}, claims, obj); err != nil {
			t.Fatalf("completed current receipt was rejected: %v", err)
		}
	}
}
