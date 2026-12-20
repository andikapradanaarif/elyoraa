package usecase

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func exitErr() error {
	// Simulate a non-zero exit error.
	return &exec.ExitError{ProcessState: nil}
}

func TestClassifyCrushError(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name      string
		err       error
		out       string
		transient bool
	}{
		{"empty output", exitErr(), "", true},
		{"whitespace output", exitErr(), "   \n", true},
		{"connection refused", exitErr(), "dial tcp: connection refused", true},
		{"unknown model", exitErr(), "Error: Unknown model provider/model", true},
		{"empty model list", exitErr(), "no models available", true},
		{"rate limit", exitErr(), "429 too many requests", true},
		{"untrusted workspace", exitErr(), "fatal: untrusted workspace", false},
		{"unauthorized", exitErr(), "401 Unauthorized", false},
		{"bad credentials", exitErr(), "authentication failed: bad credentials", false},
		{"permission denied", exitErr(), "permission denied writing config", false},
		{"actionable output", exitErr(), "panic: nil pointer dereference in reviewer", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr, reason := classifyCrushError(tc.err, ctx, tc.out)
			if tr != tc.transient {
				t.Fatalf("transient = %v, want %v (reason=%q)", tr, tc.transient, reason)
			}
		})
	}
}

func TestClassifyCrushErrorContexts(t *testing.T) {
	// Deadline exceeded → transient.
	dl, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	tr, _ := classifyCrushError(fmt.Errorf("killed"), dl, "")
	if !tr {
		t.Fatal("deadline exceeded should be transient")
	}

	// Canceled → not transient.
	cc, cancel2 := context.WithCancel(context.Background())
	cancel2()
	tr, _ = classifyCrushError(fmt.Errorf("killed"), cc, "")
	if tr {
		t.Fatal("canceled should not be transient")
	}
}

func TestClassifyCrushErrorBinaryMissing(t *testing.T) {
	_, err := exec.LookPath("definitely-not-a-real-binary-xyz")
	if err == nil {
		t.Skip("binary unexpectedly present")
	}
	tr, reason := classifyCrushError(err, context.Background(), "")
	if tr {
		t.Fatalf("missing binary should not be transient, reason=%q", reason)
	}
}

func TestClassifyCrushErrorSignalKilled(t *testing.T) {
	// A process killed by a signal produces *exec.ExitError whose
	// ProcessState never exited cleanly — OOM kills and deploy
	// interruptions must retry, not mark the job permanently failed.
	err := exec.Command("sh", "-c", "kill -9 $$").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ProcessState.Exited() {
		t.Fatalf("setup: expected signal-killed ExitError, got %v", err)
	}
	tr, reason := classifyCrushError(err, context.Background(), "partial output")
	if !tr {
		t.Fatalf("signal-killed run should be transient, reason=%q", reason)
	}
	// An ordinary non-zero exit is not a signal — classification falls
	// through to the output patterns as before.
	err = exec.Command("sh", "-c", "exit 1").Run()
	tr, _ = classifyCrushError(err, context.Background(), "some error")
	if tr {
		t.Fatal("exit-status failure with unrecognized output should not be transient")
	}
}

func TestTailString(t *testing.T) {
	s := "short"
	if got := tailString(s, 8192); got != s {
		t.Fatalf("tailString = %q, want %q", got, s)
	}

	long := strings.Repeat("x", 10000) + "\nlastline"
	got := tailString(long, 100)
	if !strings.Contains(got, "lastline") || !strings.HasPrefix(got, "…[truncated") {
		t.Fatalf("tailString = %q", got)
	}
}

func TestRedactArgs(t *testing.T) {
	got := redactArgs("crush", []string{
		"run",
		"--token", "ghp_secretvalue123",
		"--model", "provider/model",
		"--api-key=sk-abcdefgh1234",
		"--quiet",
	})
	if strings.Contains(got, "ghp_secretvalue123") || strings.Contains(got, "sk-abcdefgh1234") {
		t.Fatalf("secrets leaked in argv: %s", got)
	}
	if !strings.Contains(got, "provider/model") || !strings.Contains(got, "--quiet") {
		t.Fatalf("non-secret args mangled: %s", got)
	}
}

func TestSleepCtx(t *testing.T) {
	if !sleepCtx(context.Background(), time.Millisecond) {
		t.Fatal("sleepCtx should return true when timer fires")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepCtx(ctx, time.Hour) {
		t.Fatal("sleepCtx should return false when ctx is done")
	}
}

func TestClassifyCrushErrorWrapped(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", errors.New("some exit error"))
	tr, _ := classifyCrushError(err, context.Background(), "")
	if !tr {
		t.Fatal("empty output should be transient regardless of error type")
	}
}

func TestParseIssueActions(t *testing.T) {
	// Reply with a trailing action block.
	out := "Here is the breakdown you approved.\n\n```json\n{\"create_issues\": [{\"title\": \"Split queue\", \"body\": \"Do it\", \"labels\": [\"refactor\"]}]}\n```\n"
	acts, cleaned := parseIssueActions(out)
	if len(acts.CreateIssues) != 1 || acts.CreateIssues[0].Title != "Split queue" {
		t.Fatalf("unexpected actions: %+v", acts)
	}
	if strings.Contains(cleaned, "```json") || !strings.Contains(cleaned, "breakdown you approved") {
		t.Fatalf("bad cleaned output: %q", cleaned)
	}

	// Reply without an action block stays untouched.
	out = "Just analysis, no actions."
	acts, cleaned = parseIssueActions(out)
	if len(acts.CreateIssues) != 0 || cleaned != out {
		t.Fatalf("expected passthrough, got %+v %q", acts, cleaned)
	}

	// A non-action json block (no create_issues) is left visible.
	out = "Example:\n\n```json\n{\"foo\": 1}\n```\n"
	acts, cleaned = parseIssueActions(out)
	if len(acts.CreateIssues) != 0 || cleaned != out {
		t.Fatalf("non-action block should pass through, got %+v %q", acts, cleaned)
	}
}

func TestRenderIssuePrompt(t *testing.T) {
	r := &ReviewUsecase{cfg: &config.Config{PromptsDir: "../../prompts", BotHandle: "elyoraa"}}
	j := &domain.Review{
		Owner:          "o",
		Repo:           "r",
		PRNumber:       7,
		Title:          "Big refactor request",
		Author:         "alice",
		Body:           "Please rework the whole queue system",
		TriggerComment: "@elyoraa what do you think?",
		RepoAvailable:  true,
	}
	thread := []ConversationEntry{
		{Author: "alice", Body: "@elyoraa what do you think?", CreatedAt: time.Now(), Kind: "comment"},
		{Author: "elyoraa[bot]", Body: "This is too big; proposed breakdown…", CreatedAt: time.Now(), IsBot: true, Kind: "comment"},
		{Author: "alice", Body: "go ahead", CreatedAt: time.Now(), Kind: "comment"},
	}

	out, err := r.renderIssuePrompt(j, thread)
	if err != nil {
		t.Fatalf("renderIssuePrompt: %v", err)
	}
	for _, want := range []string{"Big refactor request", "go ahead", "elyoraa[bot]", "breakdown", "Discussion Thread"} {
		if !strings.Contains(out, want) {
			t.Fatalf("prompt missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "<no value>") {
		t.Fatalf("prompt has unresolved template keys:\n%s", out)
	}
}

func TestRenderReconcilePrompt(t *testing.T) {
	r := &ReviewUsecase{cfg: &config.Config{PromptsDir: "../../prompts"}}
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 3, Title: "t", Author: "alice", HeadSHA: "abc"}
	prev := &github.PreviousReview{
		State: "CHANGES_REQUESTED",
		Body:  "Found 2 issues",
		Findings: []github.PriorFinding{
			{Path: "a.go", Line: 10, Body: "nil dereference", Outdated: true,
				Replies: []github.PriorReply{{Author: "alice", Body: "fixed in next push"}}},
		},
	}
	review := &domain.Output{Comments: []domain.Comment{{Path: "b.go", Line: 5, Severity: "medium", Body: "swallowed error"}}}

	out, err := r.renderReconcilePrompt(j, prev, review, "")
	if err != nil {
		t.Fatalf("renderReconcilePrompt: %v", err)
	}
	for _, want := range []string{"nil dereference", "outdated", "fixed in next push", "swallowed error", "prior_findings_status", "additional_comments"} {
		if !strings.Contains(out, want) {
			t.Fatalf("reconcile prompt missing %q", want)
		}
	}
	if strings.Contains(out, "<no value>") {
		t.Fatalf("prompt has unresolved template keys")
	}
}

func TestValidateReviewOutput(t *testing.T) {
	// Prose output — the silent-approve bug — must be rejected.
	if err := validateReviewOutput("looks fine, nothing to report"); err == nil {
		t.Fatal("prose output should fail validation")
	}

	// Broken JSON must be rejected.
	if err := validateReviewOutput("```json\n{not json}\n```"); err == nil {
		t.Fatal("invalid json should fail validation")
	}

	// Exactly one bare JSON object is unambiguous and can be extracted
	// deterministically; prose around bare JSON remains malformed.
	bare := `{"summary":"ok","passes_completed":["correctness"],"files_reviewed":["a.go"],"comments":[]}`
	if err := validateReviewOutput(bare); err != nil {
		t.Fatalf("exact bare JSON object rejected: %v", err)
	}
	if err := validateReviewOutput("prose before\n" + bare); err == nil {
		t.Fatal("ambiguous prose plus bare JSON accepted")
	}

	// An approval with no audit trail is suspicious — reject.
	if err := validateReviewOutput("```json\n{\"summary\": \"ok\", \"comments\": []}\n```"); err == nil {
		t.Fatal("approval without audit fields should fail validation")
	}

	// A real approval with passes/files filled is fine.
	good := "```json\n{\"summary\": \"clean\", \"comments\": [], \"passes_completed\": [\"correctness\"], \"files_reviewed\": [\"a.go\"]}\n```"
	if err := validateReviewOutput(good); err != nil {
		t.Fatalf("valid approval rejected: %v", err)
	}

	// A review with comments doesn't need audit fields.
	withComments := "```json\n{\"summary\": \"issues\", \"comments\": [{\"path\": \"a.go\", \"line\": 1, \"severity\": \"high\", \"body\": \"x\"}]}\n```"
	if err := validateReviewOutput(withComments); err != nil {
		t.Fatalf("valid findings rejected: %v", err)
	}
}

func TestParseReconcileOutput(t *testing.T) {
	out := "Analysis done.\n\n```json\n{\"prior_findings_status\": [{\"path\": \"a.go\", \"line\": 10, \"status\": \"still_present\"}], \"additional_comments\": [{\"path\": \"a.go\", \"line\": 12, \"severity\": \"high\", \"body\": \"still broken\"}]}\n```\n"
	rec, err := parseReconcileOutput(out)
	if err != nil {
		t.Fatalf("parseReconcileOutput: %v", err)
	}
	if len(rec.PriorFindings) != 1 || rec.PriorFindings[0].Status != "still_present" {
		t.Fatalf("bad prior findings: %+v", rec.PriorFindings)
	}
	if len(rec.AdditionalComments) != 1 || rec.AdditionalComments[0].Line != 12 {
		t.Fatalf("bad additional comments: %+v", rec.AdditionalComments)
	}
}

func TestCrushFailureStatusTimeout(t *testing.T) {
	r := &ReviewUsecase{cfg: &config.Config{
		ReviewTimeout:         30 * time.Minute,
		CrushAttemptTimeout:   10 * time.Minute,
		CrushMaxRetries:       3,
		BotHandle:             "reviewbot",
		PRReviewBudgetMinutes: 15,
	}}
	j := &domain.Review{}

	jobTimeoutErr := &crushRunError{cause: context.DeadlineExceeded, reason: "job timeout"}
	status := r.crushFailureStatus(j, "Review", jobTimeoutErr, 2)
	for _, want := range []string{"Review timed out", "30m processing budget", "attempt 2 of 4", "Nothing was posted", "stopped instead of consuming more tokens", "@reviewbot /split"} {
		if !strings.Contains(status, want) {
			t.Fatalf("job-timeout status missing %q: %s", want, status)
		}
	}

	attemptTimeoutErr := &crushRunError{cause: context.DeadlineExceeded, reason: "attempt timeout"}
	status = r.crushFailureStatus(j, "Review", attemptTimeoutErr, 4)
	for _, want := range []string{"10m per-attempt timeout", "attempt 4 of 4", "Nothing was posted", "@reviewbot /split"} {
		if !strings.Contains(status, want) {
			t.Fatalf("attempt-timeout status missing %q: %s", want, status)
		}
	}
}

func TestCrushFailureStatusClassifiedErrors(t *testing.T) {
	r := &ReviewUsecase{cfg: &config.Config{ReviewTimeout: 30 * time.Minute, CrushMaxRetries: 3}}

	malformed := r.crushFailureStatus(&domain.Review{}, "Review", &crushRunError{cause: errors.New("no json block"), reason: "malformed output"}, 4)
	if !strings.Contains(malformed, "malformed output") || !strings.Contains(malformed, "rather than risking an incorrect result") {
		t.Fatalf("bad malformed-output status: %s", malformed)
	}

	transient := r.crushFailureStatus(&domain.Review{}, "Review", &crushRunError{cause: errors.New("exit status 1"), reason: "transient: rate limit"}, 4)
	if !strings.Contains(transient, "transient error (rate limit)") || !strings.Contains(transient, "attempt 4 of 4") {
		t.Fatalf("bad transient status: %s", transient)
	}
}

func TestRetryStatusText(t *testing.T) {
	r := &ReviewUsecase{cfg: &config.Config{ReviewTimeout: 30 * time.Minute, PRReviewBudgetMinutes: 15}}
	status := r.retryStatusText(&domain.Review{}, 1, 4, "transient: rate limit", 30*time.Second)
	for _, want := range []string{"Review in progress", "Latest status: attempt 1 of 4 failed", "rate limit", "Retrying in 30s", "30m overall job budget"} {
		if !strings.Contains(status, want) {
			t.Fatalf("retry status missing %q: %s", want, status)
		}
	}
}

func TestFormatBudget(t *testing.T) {
	cases := map[time.Duration]string{
		30 * time.Minute:        "30m",
		2 * time.Hour:           "2h",
		30 * time.Second:        "30s",
		1500 * time.Millisecond: "1500ms",
	}
	for d, want := range cases {
		if got := formatBudget(d); got != want {
			t.Fatalf("formatBudget(%s) = %q, want %q", d, got, want)
		}
	}
}
