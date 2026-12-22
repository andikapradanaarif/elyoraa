package usecase

// Focused tests for the clean 2-phase pipeline contract: malformed output is
// fail-closed with at most one repair retry, and the publication body refit
// never lets prose displace verified findings.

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

func writeFakeCrush(t *testing.T, script string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "crush")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func testCrushUsecase(bin, dir string) *ReviewUsecase {
	return &ReviewUsecase{cfg: &config.Config{
		CrushBin: bin, CrushConfigDir: dir, CrushDataDir: dir,
		CrushMaxRetries: 3, CrushPreflightCheck: true,
		CrushRetryBackoffs: []time.Duration{time.Millisecond},
		ReviewTimeout:      10 * time.Second,
	}}
}

func TestMalformedOutputRetriedAtMostOnce(t *testing.T) {
	worktree := t.TempDir()

	// Recovers when the second attempt produces valid JSON. The marker file
	// lives in the shared worktree parent so the script can be written before
	// the config dir exists.
	marker := filepath.Join(worktree, "attempted")
	script := `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
if [ ! -f "` + marker + `" ]; then
  touch "` + marker + `"
  echo 'sure, looks good to me'
  exit 0
fi
echo '{"summary":"clean","comments":[]}'
`
	bin, dir := writeFakeCrush(t, script)
	r := testCrushUsecase(bin, dir)
	out, attempts, _, err := r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", validateReviewOutput, nil, nil, true)
	if err != nil || attempts != 2 || !strings.Contains(out, "clean") {
		t.Fatalf("out=%q attempts=%d err=%v", out, attempts, err)
	}

	// Persistently malformed output fails after exactly one repair retry —
	// never the full transient chain, and never an approval.
	script = `#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo crush-test; exit 0; fi
cat >/dev/null
echo 'the code seems fine, nothing to report'
`
	bin, dir = writeFakeCrush(t, script)
	r = testCrushUsecase(bin, dir)
	out, attempts, _, err = r.runCrushCore(context.Background(), &domain.Review{}, worktree, "test prompt", validateReviewOutput, nil, nil, true)
	if err == nil || attempts != 2 {
		t.Fatalf("malformed output not bounded: out=%q attempts=%d err=%v", out, attempts, err)
	}
	var runErr *crushRunError
	if !errors.As(err, &runErr) || runErr.reason != "malformed output" {
		t.Fatalf("unexpected error classification: %v", err)
	}
}

func TestFitReviewBodyFallbackPreservesFindings(t *testing.T) {
	// Regression for the body-budget edge case: when inline findings fall
	// back into the summary, the body is refit — prose is trimmed, never the
	// appended verified findings or the structural tail.
	prose := strings.Repeat("Long analysis prose. ", 4000) // ~80 KiB of prose
	inline := []domain.Comment{{
		Path: "pay.go", Line: 42, Severity: "high",
		RootCause: "balance overwritten instead of adjusted",
		Body:      "Concurrent transfers lose money.",
	}}
	tail := "\n\n<!-- elyoraa-verdict -->"
	fitted := fitReviewBody(prose, "", tail+formatSummaryFindings(inline))
	if !strings.Contains(fitted, "balance overwritten instead of adjusted") || !strings.Contains(fitted, "Concurrent transfers lose money.") {
		t.Fatalf("refit body clipped verified findings (len=%d)", len(fitted))
	}
	if !strings.Contains(fitted, "elyoraa-verdict") {
		t.Fatal("refit body dropped the verdict marker")
	}
	if !strings.Contains(fitted, "truncated to fit") && len(prose)+len(tail) > github.MaxOutboundBodyBytes {
		t.Fatal("oversize prose was not trimmed")
	}
	if len(fitted) > github.MaxOutboundBodyBytes {
		t.Fatalf("fitted body still exceeds cap: %d", len(fitted))
	}
	// Small prose survives untouched.
	small := fitReviewBody("short summary", "prefix\n", tail)
	if small != "prefix\nshort summary"+tail {
		t.Fatalf("small body rewritten: %q", small)
	}
}
