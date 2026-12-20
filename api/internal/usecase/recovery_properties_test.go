package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func FuzzRecoveryEvidenceMonotonicity(f *testing.F) {
	f.Add(uint8(0), uint8(0), false)
	f.Add(uint8(7), uint8(3), true)
	f.Fuzz(func(t *testing.T, targets, reads uint8, cancelled bool) {
		p := newReviewProgress(&github.PRInfo{Files: []*github.FileInfo{{Path: "a"}, {Path: "b"}, {Path: "c"}}})
		p.patches = map[string]string{"a": "patch a", "b": "patch b", "c": "patch c"}
		deadline := time.Now().Add(time.Minute)
		p.start(deadline)
		var requested, outstanding []string
		for i, path := range []string{"a", "b", "c"} {
			if targets&(1<<i) != 0 {
				requested = append(requested, path)
			}
			if cancelled || targets&reads&(1<<i) == 0 {
				outstanding = append(outstanding, path)
			}
		}
		stage, generation := p.stageRecovery(recoveryObjective{Kind: "evidence"})
		stage.startTargeted(deadline, requested)
		for i, path := range []string{"a", "b", "c"} {
			if reads&(1<<i) == 0 {
				continue
			}
			_, err := stage.diffPage(path, p.patches[path], 0)
			if (err == nil) != (targets&(1<<i) != 0) {
				t.Fatalf("unexpected receipt status for %s: %v", path, err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if cancelled {
			cancel()
		}
		if got := p.finishRecovery(ctx, stage, generation, true); got == cancelled {
			t.Fatal("recovery committed with wrong cancellation state")
		}
		if got := p.pendingPatchPaths(); !slices.Equal(got, outstanding) {
			t.Fatalf("outstanding evidence = %v, want %v", got, outstanding)
		}
	})
}

func FuzzCheckpointAtomicityAndRepeat(f *testing.F) {
	f.Add("low", "a.go", "unrelated condition")
	f.Add("high", "a.go", "cache update loses the write")
	f.Fuzz(func(t *testing.T, severity, path, body string) {
		if len(path)+len(severity)+len(body) > 500 {
			return
		}
		p := newReviewProgress(&github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}, {Path: "b.go"}}})
		p.start(time.Now().Add(time.Minute))
		saveTestCheckpoint(t, p, `{"comments":[{"path":"a.go","line":1,"severity":"high","body":"cache update loses the write","root_cause":"cache store has no lock"}]}`)
		original := p.checkpointLedger()
		c := original[0].Comment
		c.CheckpointID, c.Severity, c.Path, c.Body = original[0].ID, severity, path, body
		encoded, err := json.Marshal(domain.Output{Comments: []domain.Comment{c}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.save(encoded); err != nil {
			if !reflect.DeepEqual(original, p.checkpointLedger()) {
				t.Fatal("rejected checkpoint mutated the ledger")
			}
			return
		}
		first := p.checkpointLedger()
		if len(first) != 1 || first[0].Comment.Severity != "high" || first[0].Comment.Path != "a.go" ||
			!sameComment(first[0].Original, original[0].Original) {
			t.Fatal("accepted update changed protected identity or severity")
		}
		if _, err := p.save(encoded); err != nil || !reflect.DeepEqual(first, p.checkpointLedger()) {
			t.Fatalf("identical update was not idempotent: %v", err)
		}
	})
}

func FuzzFinalApprovalSafety(f *testing.F) {
	f.Add(uint8(0), true)
	f.Add(uint8(127), true)
	f.Add(uint8(0), false)
	f.Fuzz(func(t *testing.T, faults uint8, autoApprove bool) {
		j, pr, p, out := benchmarkReviewState(1, 0)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if faults&1 != 0 {
			out.Partial = true
		}
		if faults&2 != 0 {
			out.PassesCompleted = nil
		}
		if faults&4 != 0 {
			p.patches = map[string]string{pr.Files[0].Path: "unread"}
			p.start(time.Now().Add(time.Minute))
		}
		if faults&8 != 0 {
			pr.FilesTruncated = true
		}
		if faults&16 != 0 {
			p.checkpoints["cp_0001"] = &checkpointRecord{ID: "cp_0001", State: checkpointSaved, Comment: domain.Comment{
				Path: pr.Files[0].Path, Line: 1, Severity: "high", Body: "Unresolved blocker",
			}}
		}
		if faults&32 != 0 {
			cancel()
		}
		if faults&64 != 0 {
			out.UnresolvedWork = true
		}
		got, err := validateFinalReview(ctx, j, pr, p, out, nil, domain.RepoConfig{AutoApprove: autoApprove}, locationPlan{})
		if faults&127 != 0 {
			if err == nil || got.state == "APPROVE" {
				t.Fatal("incomplete review gained publication authority")
			}
		} else if err != nil || (got.state == "APPROVE") != autoApprove {
			t.Fatalf("unexpected verdict %q: %v", got.state, err)
		}
	})
}

func TestFinalGateDerivesPayloadFromVerifiedLocations(t *testing.T) {
	j, pr, p, out := benchmarkReviewState(1, 1)
	out.Comments[0].Severity = "high"
	plan := resolveReviewLocations(t.Context(), pr, "", out.Comments)
	plan.Inline = nil
	validated, err := validateFinalReview(t.Context(), j, pr, p, out, out.Comments, domain.RepoConfig{AutoApprove: true}, plan)
	if err != nil || validated.state != "REQUEST_CHANGES" || len(validated.locations.Inline) != 1 {
		t.Fatalf("payload lost the verified blocker: %+v %v", validated, err)
	}
	plan.All[0].Resolved.Severity = "low"
	if _, err := validateFinalReview(t.Context(), j, pr, p, out, out.Comments, domain.RepoConfig{AutoApprove: true}, plan); err == nil {
		t.Fatal("location record downgraded the finding")
	}
}

func TestReconcileOutputRejectsAmbiguousInventories(t *testing.T) {
	valid := "```json\n" + `{"prior_findings_status":[],"additional_comments":[]}` + "\n```"
	for _, out := range []string{valid + "\n" + valid, strings.Replace(valid, `"additional_comments":[]`, `"additional_comments":[],"ADDITIONAL_COMMENTS":[]`, 1)} {
		if _, err := parseReconcileOutput(out); err == nil {
			t.Fatal("ambiguous reconciliation output passed validation")
		}
	}
}

func TestCheckpointCreationRemainsBoundedAfterRetraction(t *testing.T) {
	p := newReviewProgress(&github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}})
	p.start(time.Now().Add(time.Minute))
	p.recordWitness("a.go", "func read() int { return 0 }")
	for i := 1; i <= maxCheckpointRecords; i++ {
		comment := domain.Comment{Path: "a.go", Line: i, Severity: "high", Body: "reported issue"}
		raw, err := json.Marshal(domain.Output{Comments: []domain.Comment{comment}})
		if err != nil {
			t.Fatal(err)
		}
		saveTestCheckpoint(t, p, string(raw))
		saveTestCheckpoint(t, p, fmt.Sprintf(`{"retract":{"checkpoint_id":"cp_%04d","evidence":"func read() int { return 0 }","rationale":"The implementation only returns a value and performs no writes."}}`, i))
	}
	if _, err := p.save([]byte(`{"comments":[{"path":"a.go","line":1,"severity":"low","body":"extra issue"}]}`)); err == nil {
		t.Fatal("exceeded total record creation budget")
	}
	if _, err := p.save([]byte(`{"comments":[{"checkpoint_id":"cp_0001","path":"a.go","line":1,"severity":"high","body":"reported issue"}]}`)); err == nil {
		t.Fatal("inactive checkpoint ID authorized a mutation")
	}
}

func TestRecoveryToolsUseIsolatedPolicy(t *testing.T) {
	t.Setenv("MEM0_API_KEY", "fixture-memory-secret")
	t.Setenv("GITHUB_TOKEN", "fixture-github-secret")
	r, _ := recoveryFixture(t, "{}")
	pr := &github.PRInfo{BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40)}
	p := newReviewProgress(pr)
	for _, kind := range []string{"evidence", "checkpoint", "structured_output", "location", "semantic"} {
		stage, _ := p.stageRecovery(recoveryObjective{Kind: kind})
		dir := t.TempDir()
		repo := &crushRepo{progress: stage, url: "http://127.0.0.1:0/mcp", token: "fixture"}
		if err := writeCrushConfig(dir, repo, false); err != nil {
			t.Fatal(err)
		}
		cfg, err := os.ReadFile(filepath.Join(dir, "crush.json"))
		if err != nil || strings.Contains(string(cfg), "mem0") {
			t.Fatalf("%s enabled external memory: %v", kind, err)
		}
		cmd := r.crushCommand(t.Context(), dir, nil, 1)
		if slices.ContainsFunc(cmd.Env, func(entry string) bool {
			return strings.HasPrefix(entry, "MEM0_API_KEY=") || strings.HasPrefix(entry, "GITHUB_TOKEN=")
		}) || !slices.Contains(cmd.Env, "CRUSH_DATA_DIR="+filepath.Join(dir, "attempt-1")) {
			t.Fatalf("%s leaked credentials or used non-isolated state", kind)
		}
		if kind == "structured_output" && len(repo.crushRepoTools()) != 0 {
			t.Fatal("formatting has repository tools")
		}
		if _, err := repo.call(t.Context(), "git", []byte(`{"args":["log"]}`)); err == nil {
			t.Fatalf("%s permitted history access", kind)
		}
	}
}

func TestSeverityCorrectionKeepsOriginalObservation(t *testing.T) {
	j, pr, p, out := benchmarkReviewState(1, 0)
	path := pr.Files[0].Path
	high := domain.Comment{Path: path, Line: 1, Severity: "high", Body: "A write loses a durable record", RootCause: "durable storage is unsynchronized", Baseline: "base locks writes", Verification: "race two persistent writes"}
	low := domain.Comment{Path: path, Line: 1, Severity: "low", Body: "One debug counter update can be lost", RootCause: "debug counter is unsynchronized", Baseline: "base locks counters", Verification: "race two counter increments"}
	save := func(c domain.Comment) {
		raw, err := json.Marshal(domain.Output{Comments: []domain.Comment{c}})
		if err != nil {
			t.Fatal(err)
		}
		saveTestCheckpoint(t, p, string(raw))
	}
	save(high)
	rationale := `{"retract":{"checkpoint_id":"cp_0001","evidence":"debugCounter++ // metrics only","rationale":"This line updates only a debug counter. Persistent writes are handled by a different synchronized function."}}`
	if _, err := p.save([]byte(rationale)); err == nil {
		t.Fatal("severity adjudication accepted an unserved witness")
	}
	p.recordWitness(path, "debugCounter++ // metrics only")
	saveTestCheckpoint(t, p, rationale)
	save(low)
	out.Comments = []domain.Comment{low}
	recorded := p.checkpointLedger()
	if recorded[0].State != checkpointRetracted || !sameComment(recorded[0].Original, high) || !sameComment(recorded[1].Original, low) {
		t.Fatal("severity correction overwrote original evidence")
	}
	if _, reason := applyCheckpointReconciliation(out, recorded, pr.Files); reason != "" {
		t.Fatal(reason)
	}
	got, err := validateFinalReview(t.Context(), j, pr, p, out, out.Comments, domain.RepoConfig{}, resolveReviewLocations(t.Context(), pr, "", out.Comments))
	if err != nil || got.state != "COMMENT" || got.output.Comments[0].Severity != "low" {
		t.Fatalf("separately witnessed correction was not publishable: %v", err)
	}
}

func TestMissingPatchDoesNotCertifyFindingLocation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}
	for _, c := range []domain.Comment{
		{Path: "a.go", Line: 20, Severity: "high"},
		{Path: "a.go", Line: 1, Severity: "high", CodeAnchor: "different line"},
	} {
		if plan := resolveReviewLocations(t.Context(), pr, root, []domain.Comment{c}); len(plan.Unresolved) != 1 {
			t.Fatalf("missing patch allowed unverified location: %+v", plan)
		}
	}
	if plan := resolveReviewLocations(t.Context(), pr, root, []domain.Comment{{Path: "a.go", Line: 1, Severity: "high", CodeAnchor: "package main"}}); len(plan.Summary) != 1 {
		t.Fatalf("verified pinned source did not allow summary-only location: %+v", plan)
	}
}

func FuzzRecoveryFindingPreservation(f *testing.F) {
	f.Add(uint8(0), uint8(1), false)
	f.Add(uint8(1), uint8(2), false)
	f.Add(uint8(2), uint8(0), true)
	f.Fuzz(func(t *testing.T, originalRank, candidateRank uint8, omit bool) {
		ranks := []string{"low", "medium", "high"}
		originalRank %= 3
		candidateRank %= 3
		original := &domain.Output{Summary: "assessment", HighSeveritySweep: "impact checked", Comments: []domain.Comment{
			{Path: "a.go", Line: 1, Severity: ranks[originalRank], Body: "The update loses data", RootCause: "unserialized concurrent updates", Baseline: "base serializes writes", Verification: "check both updates persist"},
		}}
		raw, err := json.Marshal(original)
		if err != nil {
			t.Fatal(err)
		}
		candidate := cloneOutput(original)
		candidate.Comments[0].Severity = ranks[candidateRank]
		if omit {
			candidate.Comments = []domain.Comment{}
		}
		if err := validateRecoveryCandidate(&domain.Output{}, candidate, nil, nil, nil, recoveryObjective{Kind: "structured_output", MalformedExcerpt: string(raw)}); (err == nil) != (!omit && originalRank == candidateRank) {
			t.Fatalf("formatting verdict did not preserve the finding and exact severity: %v", err)
		}
		_, err = mergeRecoveryOutput(original, candidate, nil, &github.PRInfo{}, recoveryObjective{Kind: "location", FindingIndices: []int{0}})
		if (err == nil) != (!omit && originalRank == candidateRank) {
			t.Fatalf("location update did not preserve the finding and exact severity: %v", err)
		}
	})
}

func TestOmittedBasePatchUsesPinnedSource(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	if err := os.WriteFile(filepath.Join(root, "old.go"), []byte("old source line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "old.go")
	runGit(t, root, "commit", "-m", "base")
	base := strings.TrimSpace(runGitOutput(t, root, "rev-parse", "HEAD"))
	runGit(t, root, "mv", "old.go", "new.go")
	runGit(t, root, "commit", "-m", "renamed")
	pr := &github.PRInfo{BaseSHA: base, Files: []*github.FileInfo{{Path: "new.go", PreviousPath: "old.go"}}}
	c := domain.Comment{Path: "old.go", Line: 1, Side: "LEFT", CodeAnchor: "old source line"}
	plan := resolveReviewLocations(t.Context(), pr, root, []domain.Comment{c})
	if len(plan.Summary) != 1 || plan.Summary[0].Path != "new.go" {
		t.Fatalf("pinned base finding was not verified: %+v", plan)
	}
	c.CodeAnchor = "different source line"
	if plan := resolveReviewLocations(t.Context(), pr, root, []domain.Comment{c}); len(plan.Unresolved) != 1 {
		t.Fatal("incorrect base anchor was accepted")
	}
}

func TestFailedRecoveryPromptDoesNotCountAsModelInvocation(t *testing.T) {
	r, worktree := recoveryFixture(t, "{}")
	r.cfg.PromptsDir = t.TempDir()
	pr := &github.PRInfo{}
	p := newReviewProgress(pr)
	obs := &queue.ReviewAttempt{}
	budget := newRecoveryBudget(1, time.Minute)
	if _, err := r.attemptReviewRecovery(t.Context(), &domain.Review{}, worktree, pr, p, &domain.Output{}, recoveryObjective{Kind: "semantic"}, budget, obs); err == nil {
		t.Fatal("missing prompt accepted")
	}
	if budget.attempts != 1 || obs.RecoveryModelCalls != 0 || len(obs.RecoveryEvents) != 1 ||
		obs.RecoveryEvents[0].Detail != "render_prompt" || obs.RecoveryEvents[0].InvocationAttempted {
		t.Fatalf("prompt failure was attributed to inference: %+v", obs)
	}
}
