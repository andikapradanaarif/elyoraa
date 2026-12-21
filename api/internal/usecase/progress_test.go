package usecase

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestProgressRecovery(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}, {Path: "b.go"}}}
	p := newReviewProgress(pr)
	p.start(time.Now().Add(time.Minute))
	for _, bad := range []string{`{}`, `{"files_reviewed":["a.go","unknown"]}`, `{"comments":[{"path":"a.go","line":0,"body":"bad","severity":"high"}]}`} {
		if _, err := p.save([]byte(bad)); err == nil || p.snapshot() != nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	for range 2 {
		if _, err := p.save([]byte(`{"files_reviewed":["a.go"],"comments":[{"path":"a.go","line":3,"body":"lost update","severity":"high"}]}`)); err != nil {
			t.Fatal(err)
		}
	}
	out := p.snapshot()
	body := partialBody(pr, out, "Review interrupted.")
	if len(out.Comments) != 1 || !strings.Contains(body, "lost update") || !strings.Contains(body, "1 of 2") || !strings.Contains(body, "b.go") || !strings.Contains(body, "no verdict") {
		t.Fatal(body)
	}
	p.start(time.Now().Add(-time.Second))
	if _, err := p.save([]byte(`{"files_reviewed":["b.go"]}`)); err == nil {
		t.Fatal("expired checkpoint")
	}
}

func TestCoverageRequired(t *testing.T) {
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}, {Path: "b.go"}}}
	out := &domain.Output{FilesReviewed: []string{"a.go", "b.go"}, PassesCompleted: []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"}}
	if !fullCoverage(pr, out) {
		t.Fatal("complete review rejected")
	}
	pr.FilesTruncated = true
	if fullCoverage(pr, out) {
		t.Fatal("truncated manifest")
	}
	pr.FilesTruncated = false
	out.Partial = true
	if fullCoverage(pr, out) {
		t.Fatal("explicit partial")
	}
	out.Partial = false
	out.FilesReviewed[1] = "a.go"
	if fullCoverage(pr, out) {
		t.Fatal("missing file")
	}
	out.FilesReviewed[1] = "b.go"
	out.PassesCompleted[1] = "correctness"
	if fullCoverage(pr, out) {
		t.Fatal("missing check")
	}
}

func TestFreshReviewRecoveryStopsRetry(t *testing.T) {
	t.Setenv("MEM0_API_KEY", "test")
	dir := t.TempDir()
	bin := filepath.Join(dir, "crush")
	script := `#!/bin/sh
set -eu
grep -q 'Time available' || exit 2
if grep -q mem0 crush.json; then exit 3; fi
grep -q mcp__elyoraa__checkpoint crush.json || exit 4
url=$(awk -F'"' '/"url"/{print $4}' crush.json)
auth=$(awk -F'"' '/"Authorization"/{print $4}' crush.json)
curl --noproxy '*' -fsS -H "Authorization: $auth" -d '{"id":1,"method":"tools/call","params":{"name":"checkpoint","arguments":{"files_reviewed":["a.go"]}}}' "$url" | grep -q Saved || exit 5
echo "503 overloaded" >&2
exit 1
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	r := &ReviewUsecase{cfg: &config.Config{CrushBin: bin, ReviewTimeout: 10 * time.Second, CrushMaxRetries: 2, CrushRetryBackoffs: []time.Duration{time.Millisecond}}}
	p := newReviewProgress(&github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}})
	_, attempts, _, err := r.runCrushWithProgress(context.Background(), &domain.Review{}, dir, "review", validateReviewOutput, p)
	if err == nil || attempts != 1 || p.snapshot() == nil {
		t.Fatalf("attempts %d, err %v, progress %+v", attempts, err, p.snapshot())
	}
	for _, msg := range []string{"429 insufficient_quota", "429 budget exceeded", "context_length_exceeded"} {
		if retry, _ := classifyCrushError(errors.New("exit"), context.Background(), msg); retry {
			t.Fatal(msg)
		}
	}
}

func TestMalformedFreshOutputUsesTargetedRecoveryNotWholeRetry(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "crush")
	script := `#!/bin/sh
set -eu
cat >> __COUNT_FILE__ <<'EOF'
x
EOF
printf 'not-json'
`
	countFile := filepath.Join(dir, "count")
	script = strings.ReplaceAll(script, "__COUNT_FILE__", shellQuote(countFile))
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	pr := &github.PRInfo{Files: []*github.FileInfo{{Path: "a.go"}}}

	// With bounded recovery available, malformed structure is localized damage:
	// the coordinator receives it after one pass instead of paying for repeated
	// independent discovery runs.
	r := &ReviewUsecase{cfg: &config.Config{CrushBin: bin, ReviewTimeout: 10 * time.Second, CrushMaxRetries: 2, CrushRetryBackoffs: []time.Duration{time.Millisecond}, ReviewRecoveryAttempts: 1, ReviewRecoveryTimeout: time.Second}}
	if err := os.Remove(countFile); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	_, attempts, _, err := r.runCrushWithProgress(context.Background(), &domain.Review{}, dir, "review", validateReviewOutput, newReviewProgress(pr))
	if err == nil || attempts != 1 {
		t.Fatalf("malformed output with recovery enabled: attempts=%d err=%v", attempts, err)
	}

	// A failed nonempty response may contain a finding. A whole-run retry
	// would discard that evidence even when optional recovery is disabled.
	r.cfg.ReviewRecoveryAttempts = 0
	if err := os.Remove(countFile); err != nil {
		t.Fatal(err)
	}
	_, attempts, _, err = r.runCrushWithProgress(context.Background(), &domain.Review{}, dir, "review", validateReviewOutput, newReviewProgress(pr))
	if err == nil || attempts != 1 {
		t.Fatalf("malformed output with recovery disabled: attempts=%d err=%v", attempts, err)
	}
}

func TestProgressClock(t *testing.T) {
	p := newReviewProgress(&github.PRInfo{})
	p.start(time.Now().Add(time.Minute))
	for range 4 {
		if p.reminder() != "" {
			t.Fatal("too frequent")
		}
	}
	if !strings.Contains(p.reminder(), "Checkpoint") {
		t.Fatal("missing progress reminder")
	}
	p.start(time.Now().Add(time.Second))
	if !strings.Contains(p.reminder(), "partial") {
		t.Fatal("missing final warning")
	}
}
