package usecase

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestFreshReviewRequiresPatchDelivery(t *testing.T) {
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pr := &github.PRInfo{BaseSHA: base, HeadSHA: head, PatchTooBig: true, Files: []*github.FileInfo{
		{Path: "large.go", Patch: strings.Repeat("x", diffPageBytes) + "tail", Additions: 1},
		{Path: "small.go", Patch: "@@ first", Additions: 1},
	}}
	r := ReviewUsecase{cfg: &config.Config{PromptsDir: "../../prompts", MaxPatchBytes: 100}}
	p := newReviewProgress(pr)
	prompt, err := r.renderPrompt(&domain.Review{BaseSHA: base, HeadSHA: head}, pr, p)
	if err != nil || !strings.Contains(prompt, "[1]\n@@ first") || !strings.Contains(prompt, "Missing patches: `large.go`") {
		t.Fatalf("bad patch selection: %v", err)
	}
	repo := crushRepo{progress: p}
	args := []string{"diff", base + "..." + head, "--", "large.go"}
	call := func(args []string, offset int) (string, error) {
		raw, _ := json.Marshal(map[string]any{"args": args, "offset": offset})
		return repo.call(t.Context(), "git", raw)
	}
	start := func() { p.start(time.Now().Add(time.Minute)) }
	start()
	for _, bad := range [][]string{{"log"}, {"blame", "large.go"}, {"show", head}, {"show", "HEAD~1:large.go"}, {"show", head + ":.env"}, {"diff", head + "~1", head}, {"diff", base + "..." + head, "--", ".env"}} {
		if _, err := call(bad, 0); err == nil {
			t.Fatalf("allowed history or sensitive path: %v", bad)
		}
	}
	check := func(want int) {
		t.Helper()
		out := domain.Output{FilesReviewed: []string{"small.go", "large.go"}}
		if p.unseen(&out) != want || len(out.FilesReviewed) != 2-want {
			t.Fatalf("mismatched coverage: %+v", out)
		}
	}
	check(1)
	if _, err := p.save([]byte(`{"files_reviewed":["large.go"]}`)); err == nil {
		t.Fatal("accepted unchecked path")
	}
	if _, err := call(args, diffPageBytes); err == nil {
		t.Fatal("skipped first page")
	}
	page, err := call(args, 0)
	if err != nil || !strings.Contains(page, "offset=65536") {
		t.Fatal("missing continuation", err)
	}
	check(1)
	page, err = call(args, diffPageBytes)
	if err != nil || page != "tail" {
		t.Fatal("missing end of patch", err)
	}
	check(0)
	start()
	check(1)
}

func TestReviewMemoryIsolation(t *testing.T) {
	t.Setenv("MEM0_API_KEY", "unused")
	for _, progress := range []*reviewProgress{nil, newReviewProgress(&github.PRInfo{})} {
		dir := t.TempDir()
		if err := writeCrushConfig(dir, &crushRepo{progress: progress}, false); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "crush.json"))
		if err != nil || strings.Contains(string(b), "mem0") {
			t.Fatalf("memory enabled for review: %v", err)
		}
	}
}

func TestCompactReviewPatch(t *testing.T) {
	// Synthetic patches close to the configured budget. Compare all bytes
	// and manifest indices, including the transition to two-digit indices.
	pr := &github.PRInfo{PatchTooBig: true}
	var want strings.Builder
	for i := range 12 {
		patch := fmt.Sprintf("@@ %d\n%s", i, strings.Repeat("+added\n", 1185))
		pr.Files = append(pr.Files, &github.FileInfo{Path: fmt.Sprintf("very/long/file/path/under/test/component/%02d.go", i), Patch: patch})
		fmt.Fprintf(&want, "[%d]\n%s\n", i, patch)
	}
	got, missing := reviewPatch(pr, want.Len())
	if len(missing) > 0 || got != want.String() {
		t.Fatal("dropped or reordered patch content")
	}
	if smaller, left := reviewPatch(pr, want.Len()-1); len(smaller) >= want.Len() || len(left) != 1 {
		t.Fatal("byte budget not enforced")
	}
}
