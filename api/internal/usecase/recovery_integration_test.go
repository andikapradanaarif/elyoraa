package usecase

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/dedup"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

func runGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// TestCoverageRecoveryIteratesToCompletion exercises the real worker path with
// a local Git repository, a GitHub fixture, and a deterministic fake model.
// The fresh pass is honestly partial; two bounded continuation passes first
// make measurable progress and then complete coverage without restarting
// independent discovery.
func TestCoverageRecoveryIteratesToCompletion(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init")
	runGit(t, root, "config", "user.email", "fixture@example.com")
	runGit(t, root, "config", "user.name", "fixture")
	write := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", "package main\n\nfunc a() int { return 1 }\n")
	write("b.go", "package main\n\nfunc b() int { return 1 }\n")
	write(".elyoraa.yml", "auto_approve: true\n")
	runGit(t, root, "add", "a.go", "b.go", ".elyoraa.yml")
	runGit(t, root, "commit", "-m", "base")
	base := strings.TrimSpace(runGitOutput(t, root, "rev-parse", "HEAD"))
	write("a.go", "package main\n\nfunc a() int { return 2 }\n")
	write("b.go", "package main\n\nfunc b() int { return 2 }\n")
	runGit(t, root, "add", "a.go", "b.go")
	runGit(t, root, "commit", "-m", "head")
	head := strings.TrimSpace(runGitOutput(t, root, "rev-parse", "HEAD"))
	runGit(t, root, "update-ref", "refs/pull/7/head", head)
	workspace := t.TempDir()
	runGit(t, root, "clone", "--bare", root, filepath.Join(workspace, "o", "r.git"))

	dir := t.TempDir()
	bin := filepath.Join(dir, "crush")
	script := `#!/bin/sh
set -eu
cat > "$PROMPT_CAPTURE"
mcp() {
  url=$(awk -F'"' '/"url"/{print $4}' crush.json)
  auth=$(awk -F'"' '/"Authorization"/{print $4}' crush.json)
  curl --noproxy '*' -fsS -H "Authorization: $auth" -d "$1" "$url"
}
if grep -q '^## Previous review findings' "$PROMPT_CAPTURE"; then
  grep -q 'historical-deployment-assumption' "$PROMPT_CAPTURE"
  echo called > "$RECHECK_COUNT"
  cat "$RECHECK_RESPONSE"
elif grep -q '## Recovery objective' "$PROMPT_CAPTURE"; then
  if grep -q 'historical-deployment-assumption' "$PROMPT_CAPTURE"; then exit 10; fi
  n=0
  if [ -f "$RECOVERY_COUNT" ]; then n=$(cat "$RECOVERY_COUNT"); fi
  n=$((n + 1))
  echo "$n" > "$RECOVERY_COUNT"
  if [ "$n" -eq 1 ]; then
    if [ -n "${RECOVERY_HOOK_ONE:-}" ]; then . "$RECOVERY_HOOK_ONE"; fi
    cat "$RECOVERY_ONE"
  else
    if [ -n "${RECOVERY_HOOK_TWO:-}" ]; then . "$RECOVERY_HOOK_TWO"; fi
    cat "$RECOVERY_TWO"
  fi
else
  if grep -q 'historical-deployment-assumption' "$PROMPT_CAPTURE"; then exit 11; fi
  if [ -n "${FRESH_HOOK:-}" ]; then . "$FRESH_HOOK"; fi
  cat "$FRESH_RESPONSE"
fi
`
	fixturePath := func(key string) string { return filepath.Join(dir, key) }
	var exports strings.Builder
	for _, key := range []string{
		"PROMPT_CAPTURE", "RECHECK_COUNT", "RECHECK_RESPONSE", "RECOVERY_COUNT",
		"RECOVERY_HOOK_ONE", "RECOVERY_HOOK_TWO", "RECOVERY_ONE", "RECOVERY_TWO",
		"FRESH_HOOK", "FRESH_RESPONSE", "FIXTURE_STALE",
	} {
		fmt.Fprintf(&exports, "export %s=%s\n", key, shellQuote(fixturePath(key)))
	}
	script = strings.Replace(script, "set -eu\n", "set -eu\n"+exports.String(), 1)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	writeResponse := func(name, body string) string {
		t.Helper()
		path := fixturePath(name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	freshResponse := writeResponse("FRESH_RESPONSE", "```json\n"+`{"partial":true,"summary":"initial partial assessment","high_severity_sweep":"checked high impact behavior","passes_completed":["correctness"],"files_reviewed":["a.go"],"comments":[],"follow_ups":[],"prior_findings_status":[]}`+"\n```\n")
	writeResponse("RECOVERY_ONE", "```json\n"+`{"partial":true,"summary":"continuation made partial progress","high_severity_sweep":"checked high impact behavior","passes_completed":["correctness","error_handling"],"files_reviewed":["a.go"],"comments":[],"follow_ups":[],"prior_findings_status":[]}`+"\n```\n")
	recoveryTwo := writeResponse("RECOVERY_TWO", "```json\n"+`{"partial":false,"summary":"complete assessment","high_severity_sweep":"checked high impact behavior","passes_completed":["correctness","error_handling","security","concurrency","compatibility","maintainability"],"files_reviewed":["a.go","b.go"],"comments":[],"follow_ups":[],"prior_findings_status":[]}`+"\n```\n")
	recoveryCount := fixturePath("RECOVERY_COUNT")
	recheckCount := fixturePath("RECHECK_COUNT")
	writeResponse("RECHECK_RESPONSE", "```json\n"+`{
		"prior_findings_status":[{"path":"b.go","line":3,"status":"still_present","evidence":"The default branch policy permits previously deployed revisions."}],
		"additional_comments":[{"prior_index":0,"path":"b.go","line":3,"severity":"medium","body":"Prior deployed data requires a forward migration","root_cause":"Removed migration is needed on an existing deployment","baseline":"Base includes the original migration","verification":"Replay an existing deployment before applying the current migration"}]
	}`+"\n```")
	writeResponse("FRESH_HOOK", "")
	inspectAll := mcpFixtureCall("git", fmt.Sprintf(`{"args":["diff",%q,"--","a.go"]}`, base+"..."+head)) +
		mcpFixtureCall("git", fmt.Sprintf(`{"args":["diff",%q,"--","b.go"]}`, base+"..."+head))
	writeResponse("RECOVERY_HOOK_ONE", inspectAll)
	writeResponse("RECOVERY_HOOK_TWO", inspectAll)

	patchA := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -3,1 +3,1 @@\n-func a() int { return 1 }\n+func a() int { return 2 }\n"
	patchB := strings.ReplaceAll(patchA, "a.go", "b.go")
	filesJSON, err := json.Marshal([]map[string]any{
		{"filename": "a.go", "status": "modified", "additions": 1, "deletions": 1, "patch": patchA},
		{"filename": "b.go", "status": "modified", "additions": 1, "deletions": 1, "patch": patchB},
	})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var postCount int
	var partial, mode string
	staleFile := fixturePath("FIXTURE_STALE")
	var reviewBody struct {
		Event    string `json:"event"`
		Body     string `json:"body"`
		Comments []any  `json:"comments"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(req.URL.Path, "/api/v3")
		switch {
		case p == "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case p == "/repos/o/r/pulls/7" && req.Method == http.MethodGet:
			current := head
			if _, err := os.Stat(staleFile); err == nil {
				current = base
			}
			_, _ = fmt.Fprintf(w, `{"number":7,"state":"open","changed_files":2,"title":"fixture","body":"","base":{"sha":%q,"ref":"main"},"head":{"sha":%q}}`, base, current)
		case p == "/repos/o/r/pulls/7/files" && req.Method == http.MethodGet:
			_, _ = w.Write(filesJSON)
		case p == "/repos/o/r/pulls/7/reviews" && req.Method == http.MethodGet:
			if mode == "lost_response" && postCount > 0 {
				_ = json.NewEncoder(w).Encode([]any{map[string]any{
					"id": 901, "commit_id": head, "user": map[string]string{"login": "elyoraa[bot]"},
					"state": "APPROVED", "body": reviewBody.Body,
				}})
			} else if mode == "recheck" {
				_, _ = fmt.Fprintf(w, `[{"id":899,"commit_id":%q,"user":{"login":"elyoraa[bot]"},"state":"CHANGES_REQUESTED","body":"Prior fixture review"}]`, base)
			} else {
				_, _ = fmt.Fprint(w, `[]`)
			}
		case p == "/repos/o/r/pulls/7/comments" && req.Method == http.MethodGet:
			if mode == "recheck" {
				_, _ = fmt.Fprint(w, `[{"id":898,"pull_request_review_id":899,"path":"b.go","line":3,"position":1,"user":{"login":"elyoraa[bot]"},"body":"historical-deployment-assumption: Already deployed revisions need an intact migration chain."}]`)
			} else {
				_, _ = fmt.Fprint(w, `[]`)
			}
		case p == "/repos/o/r/issues/7/comments" && req.Method == http.MethodPost:
			var got struct{ Body string }
			if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
				t.Errorf("decode partial: %v", err)
			}
			partial = got.Body
			_, _ = fmt.Fprint(w, `{"id":902}`)
		case p == "/repos/o/r/pulls/7/reviews" && req.Method == http.MethodPost:
			postCount++
			if err := json.NewDecoder(req.Body).Decode(&reviewBody); err != nil {
				t.Errorf("decode review: %v", err)
			}
			if mode == "lost_response" {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = fmt.Fprint(w, `{"message":"fixture accepted the review before losing the response"}`)
			} else {
				_, _ = fmt.Fprint(w, `{"id":901}`)
			}
		default:
			t.Errorf("unexpected endpoint %s %s", req.Method, p)
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()

	gh := fixtureClient(t, srv.URL)
	cfg := &config.Config{
		BotHandle: "elyoraa", ReviewTimeout: 2 * time.Minute, CommentTimeout: 2 * time.Second,
		MaxPatchBytes: 10000, MaxChangedFiles: 10, CrushBin: bin, CrushPreflightCheck: false,
		PromptsDir: "../../prompts", ReviewRecoveryAttempts: 2, ReviewRecoveryTimeout: 3 * time.Second, CrushMaxRetries: 2,
	}
	worker := NewReviewUsecase(cfg, cache.New(workspace, "", t.TempDir(), "file://"), gh, dedup.New(), nil, nil)
	worker.SetQueue(queue.New(1, nil, nil, 2))
	j := domain.Review{JobKey: "o/r/7/" + head, Owner: "o", Repo: "r", InstallationID: 1, PRNumber: 7, HeadSHA: head, TriggerComment: "@elyoraa /review", Origin: domain.OriginDispatched}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("worker did not complete recovered review: %v", err)
	}
	countRaw, err := os.ReadFile(recoveryCount)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := strconv.Atoi(strings.TrimSpace(string(countRaw))); got != 2 {
		t.Fatalf("expected exactly two bounded coverage continuations, got %d", got)
	}
	rows, err := worker.q.Journal().Recent(t.Context(), "o/r", 7, 2)
	if err != nil || len(rows) != 1 {
		t.Fatalf("journal rows %+v err=%v", rows, err)
	}
	row := rows[0]
	if row.Outcome != "approved" || row.RecoveryAttempts != 2 || row.RecoverySuccesses != 1 || !row.EvidenceComplete || row.Tries != 3 || len(row.ModelTriesMS) != 3 {
		t.Fatalf("bad recovery journal: %+v", row)
	}
	mu.Lock()
	initialPublication := reviewBody
	mu.Unlock()
	if initialPublication.Event != "APPROVE" || !strings.Contains(initialPublication.Body, "complete assessment") || strings.Contains(initialPublication.Body, "Partial review") {
		t.Fatalf("bad final publication: %+v", initialPublication)
	}

	// A review that is valid and complete on the first pass must not spend any
	// recovery model call at all. Reuse the same local fixture with the complete
	// output as the initial response; the absence of a recovery-count file is
	// the zero-call assertion.
	complete, err := os.ReadFile(recoveryTwo)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshResponse, complete, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(recoveryCount); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Process(t.Context(), j); err != nil {
		t.Fatalf("worker did not complete valid first-pass review: %v", err)
	}
	if _, err := os.Stat(recoveryCount); !os.IsNotExist(err) {
		t.Fatalf("complete first-pass review invoked recovery (stat err=%v)", err)
	}

	passes := []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"}
	makeOutput := func(partial bool, files []string, findings ...domain.Comment) string {
		if findings == nil {
			findings = []domain.Comment{}
		}
		raw, err := json.Marshal(domain.Output{Partial: partial, FilesReviewed: files, PassesCompleted: passes,
			Summary: "assessment", HighSeveritySweep: "high impact checked", Comments: findings})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	files := []string{"a.go", "b.go"}
	blocker := domain.Comment{Path: "a.go", Line: 3, Severity: "high", Body: "Update can lose data",
		RootCause: "Missing transaction around cache write", Baseline: "Base serializes the update", Verification: "Run concurrent updates and check that both persist"}
	confirmed := blocker
	confirmed.CheckpointID = "cp_0001"
	confirmed.Body = "Concurrent update can lose data in the cache"
	invalid := blocker
	invalid.Verification = ""
	badLocation := blocker
	badLocation.Line = 10000
	second := blocker
	second.Body = "Cancellation refunds twice"
	second.RootCause = "Missing cancellation state check"
	continuationBlocker := second
	continuationBlocker.Path = "b.go"
	checkpoint := func(c domain.Comment) string {
		raw, err := json.Marshal(struct {
			Comments []domain.Comment `json:"comments"`
		}{[]domain.Comment{c}})
		if err != nil {
			t.Fatal(err)
		}
		return mcpFixtureCall("checkpoint", string(raw))
	}
	show := mcpFixtureCall("git", fmt.Sprintf(`{"args":["show",%q]}`, head+":a.go"))
	retract := mcpFixtureCall("checkpoint", `{"retract":{"checkpoint_id":"cp_0001","evidence":"func a() int { return 2 }","rationale":"This function returns a constant and performs no writes."}}`)
	diff := mcpFixtureCall("git", fmt.Sprintf(`{"args":["diff",%q,"--","b.go"]}`, base+"..."+head))
	replace := domain.Comment{CheckpointID: "cp_0001", Path: "b.go", Line: 3, Severity: "low", Body: "typo"}
	generic := confirmed
	generic.CheckpointID = ""
	generic.CheckpointIDs = []string{"cp_0001", "cp_0002"}
	full := makeOutput(false, files)
	securityMissing := strings.Replace(full, `"security",`, "", 1)
	securityMissing = strings.Replace(securityMissing, `"partial":false`, `"partial":true`, 1)
	sweepMissing := strings.Replace(full, `"high_severity_sweep":"high impact checked"`, `"high_severity_sweep":""`, 1)
	explicitFile := strings.TrimSuffix(makeOutput(true, []string{"a.go"}), "}") + `,"remaining_files":["b.go"]}`
	explicitUnknown := strings.TrimSuffix(full, "}") + `,"remaining_uncertainties":["deployment applicability unknown"]}`

	for _, tc := range []struct {
		name, fresh, one, two, freshHook, hookOne, hookTwo, event, partialText string
		limit, calls                                                           int
		omit, stale, uncertain, recheck                                        bool
	}{
		{name: "audit_pass_without_evidence", fresh: securityMissing, one: full, calls: 1, partialText: "Partial review"},
		{name: "audit_sweep_without_evidence", fresh: sweepMissing, one: full, calls: 1, partialText: "Partial review"},
		{name: "audit_pass_with_incomplete_scope", fresh: securityMissing, one: full, hookOne: diff, calls: 1, partialText: "did not retrieve all evidence"},
		{name: "audit_pass_with_evidence", fresh: securityMissing, one: full, hookOne: inspectAll, calls: 1, event: "APPROVE"},
		{name: "audit_sweep_with_evidence", fresh: sweepMissing, one: full, hookOne: inspectAll, calls: 1, event: "APPROVE"},
		{name: "audit_named_file_overrides_conflicting_claim", fresh: strings.TrimSuffix(full, "}") + `,"remaining_files":["b.go"]}`,
			one: makeOutput(false, []string{"b.go"}), hookOne: diff, calls: 1, event: "APPROVE"},
		{name: "audit_named_file_without_evidence", fresh: explicitFile, one: makeOutput(false, []string{"b.go"}), calls: 1, partialText: "did not retrieve all evidence"},
		{name: "audit_named_pass_resolves_with_evidence", fresh: strings.TrimSuffix(full, "}") + `,"missing_passes":["security"]}`,
			one: full, hookOne: inspectAll, calls: 1, event: "APPROVE"},
		{name: "audit_named_file_preserves_unknown", fresh: strings.TrimSuffix(explicitFile, "}") + `,"remaining_uncertainties":["deployment applicability unknown"]}`,
			one: makeOutput(false, []string{"b.go"}), hookOne: diff, calls: 1, partialText: "could not identify"},
		{name: "audit_resolves_named_file", fresh: explicitFile, one: makeOutput(false, []string{"b.go"}), hookOne: diff, calls: 1, event: "APPROVE"},
		{name: "audit_unclassified_uncertainty", fresh: explicitUnknown, calls: 0, partialText: "could not identify"},

		{name: "A_checkpoint_retraction_leaves_unread_patch", fresh: full, freshHook: checkpoint(blocker), one: full, hookOne: show + retract, limit: 1, calls: 1, omit: true, partialText: "Missing diff evidence"},
		{name: "B_truncated_blocker", fresh: strings.TrimSuffix(makeOutput(false, files, blocker), "}"), one: full, calls: 1, partialText: blocker.Body},
		{name: "B_recovery_disabled", fresh: strings.TrimSuffix(makeOutput(false, files, blocker), "}"), limit: -1, partialText: blocker.Body},
		{name: "B_empty_provider_output_has_no_verdict"},
		{name: "C_partial_semantic_candidate", fresh: makeOutput(false, files, invalid), one: makeOutput(true, files, blocker), calls: 1, partialText: blocker.Body},
		{name: "C_partial_location_candidate", fresh: makeOutput(false, files, badLocation), one: makeOutput(true, files, blocker), calls: 1, partialText: blocker.Body},
		{name: "C_location_correction_preserves_blocker", fresh: makeOutput(false, files, badLocation), one: makeOutput(false, files, blocker), calls: 1, event: "REQUEST_CHANGES"},
		{name: "D_unrelated_checkpoint_update", fresh: full, freshHook: checkpoint(blocker) + strings.Replace(checkpoint(replace), `"isError":false`, `"isError":true`, 1), limit: -1, partialText: blocker.Body},
		{name: "E_failed_retraction_keeps_blocker", fresh: full, freshHook: checkpoint(blocker), one: "{}", hookOne: show + retract, calls: 1, partialText: blocker.Body},
		{name: "E_timeout_preserves_new_checkpoint", fresh: full, freshHook: checkpoint(blocker), one: "{}", hookOne: checkpoint(second) + "sleep 4\n", calls: 1, partialText: second.Body},
		{name: "F_equivalent_checkpoint_publishes", fresh: full, freshHook: checkpoint(blocker), one: makeOutput(false, files, confirmed), calls: 1, recheck: true, event: "REQUEST_CHANGES"},
		{name: "G_checkpoint_then_evidence", fresh: full, freshHook: checkpoint(blocker), one: makeOutput(false, files, confirmed), two: makeOutput(false, []string{"b.go"}), hookTwo: diff, calls: 2, omit: true, event: "REQUEST_CHANGES"},
		{name: "G_rejected_continuation_preserves_reportable_lead", fresh: full,
			one:     makeOutput(false, []string{"b.go", "outside.go"}, continuationBlocker),
			hookOne: diff, calls: 1, omit: true, partialText: continuationBlocker.Body},
		{name: "H_stale_revision_after_recovery", fresh: full, freshHook: checkpoint(blocker), one: makeOutput(false, files, confirmed), hookOne: `touch "$FIXTURE_STALE"`, calls: 1, stale: true},
		{name: "I_distinct_checkpoints_survive_consolidation", fresh: full, freshHook: checkpoint(blocker) + checkpoint(second), one: makeOutput(false, files, generic), calls: 1, partialText: second.Body},
		{name: "J_acceptance_with_lost_response", fresh: full, event: "APPROVE", uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			reviewBody.Event, reviewBody.Body, partial, mode, postCount = "", "", "", "", 0
			if tc.uncertain {
				mode = "lost_response"
			}
			if tc.recheck {
				mode = "recheck"
			}
			if tc.omit {
				cfg.MaxPatchBytes = len(patchA) + 8
			} else {
				cfg.MaxPatchBytes = 10000
			}
			mu.Unlock()
			cfg.ReviewRecoveryAttempts = 2
			if tc.limit < 0 {
				cfg.ReviewRecoveryAttempts = 0
			} else if tc.limit > 0 {
				cfg.ReviewRecoveryAttempts = tc.limit
			}
			for _, file := range []string{recoveryCount, recheckCount, staleFile} {
				if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			for key, value := range map[string]string{
				"FRESH_RESPONSE": tc.fresh, "RECOVERY_ONE": tc.one, "RECOVERY_TWO": tc.two,
				"FRESH_HOOK": tc.freshHook, "RECOVERY_HOOK_ONE": tc.hookOne, "RECOVERY_HOOK_TWO": tc.hookTwo,
			} {
				writeResponse(key, value)
			}
			job := j
			job.DeliveryID = tc.name
			tries, err := worker.Process(t.Context(), job)
			if tries != 1 || (err == nil) != (tc.event != "") || tc.stale && !errors.Is(err, queue.ErrJobCancelled) {
				t.Fatalf("worker tries=%d err=%v", tries, err)
			}
			count, _ := os.ReadFile(recoveryCount)
			if got, _ := strconv.Atoi(strings.TrimSpace(string(count))); got != tc.calls {
				t.Fatalf("recovery calls=%d, want %d", got, tc.calls)
			}
			if tc.uncertain {
				// Simulate a re-claimed job in a new worker with no discovery
				// ledger or journal. Only GitHub retains the prior submission.
				restarted := NewReviewUsecase(cfg, worker.cache, gh, dedup.New(), nil, nil)
				restarted.SetQueue(queue.New(1, nil, nil, 2))
				if _, err := restarted.Process(t.Context(), job); err != nil {
					t.Fatalf("restarted worker did not recover the publication: %v", err)
				}
				entries, err := restarted.q.Journal().Recent(t.Context(), "o/r", 7, 1)
				if err != nil || len(entries) != 1 || !entries[0].PublicationReplayed || entries[0].Outcome != "approved" {
					t.Fatalf("replay lost the previous remote verdict: %+v, %v", entries, err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if reviewBody.Event != tc.event || (postCount == 1) != (tc.event != "") || postCount > 1 {
				t.Fatalf("formal event=%q posts=%d, want %q", reviewBody.Event, postCount, tc.event)
			}
			if tc.recheck {
				entries, err := worker.q.Journal().Recent(t.Context(), "o/r", 7, 1)
				if err != nil || len(entries) != 1 || entries[0].CheckpointResolved != 1 || entries[0].RecheckState != "completed" {
					t.Fatalf("recheck telemetry did not report one resolved checkpoint: %+v %v", entries, err)
				}
				if _, err := os.Stat(recheckCount); err != nil || len(reviewBody.Comments) != 2 || !strings.Contains(reviewBody.Body, "1 still present") {
					t.Fatalf("isolated recheck did not extend the same formal review: call=%v payload=%+v", err, reviewBody)
				}
			}
			if tc.partialText != "" && !strings.Contains(partial, tc.partialText) {
				t.Fatalf("partial result lost %q: %s", tc.partialText, partial)
			}
		})
	}
}

func mcpFixtureCall(tool, args string) string {
	return fmt.Sprintf("mcp '%s' | grep -q '%s'\n",
		fmt.Sprintf(`{"id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args),
		`"isError":false`)
}
