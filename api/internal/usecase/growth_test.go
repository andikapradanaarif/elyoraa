package usecase

import (
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestGrowthAdvisory(t *testing.T) {
	info := &github.PRInfo{BaseRef: "main", HeadSHA: "latest"}
	prev := &github.PreviousReview{FirstHead: "first", Rounds: []github.ReviewRound{{Head: "earlier", ChangesRequested: true}}}
	run := func(rejected bool) string { return scopeSummary(t.Context(), "", prev, info, false, rejected, nil) }
	files := func(code, tests int) []*github.FileInfo {
		return []*github.FileInfo{{Path: "editor.ts", Additions: code}, {Path: "editor.test.ts", Deletions: tests}}
	}
	info.Files = files(100, 100)
	prev.FirstBody = "review" + scopeSummary(t.Context(), "", nil, info, true, true, nil)
	info.Files = files(200, 200)
	if got := run(true); !strings.Contains(got, "opening") || !strings.Contains(got, "200 to 400") || !strings.Contains(got, "100 to 200") {
		t.Fatal(got)
	}
	if run(false) != "" {
		t.Fatal("clean revision received advice")
	}
	prev.Rounds[0].ChangesRequested = false
	if run(true) != "" {
		t.Fatal("approval did not reset sequence")
	}
	prev.Rounds[0].ChangesRequested = true
	info.BaseRef = "release"
	if run(true) != "" {
		t.Fatal("retargeted PR")
	}
	info.BaseRef = "main"
	info.FilesTruncated = true
	if run(true) != "" || scopeSummary(t.Context(), "", nil, info, true, true, nil) != "" {
		t.Fatal("partial sizing")
	}
	info.FilesTruncated = false
	for _, tc := range []struct {
		base, current reviewScope
		warn          bool
	}{
		{reviewScope{total: 200, outsideTests: 100}, reviewScope{total: 2100, outsideTests: 100}, false},
		{reviewScope{total: 200, outsideTests: 100}, reviewScope{total: 399, outsideTests: 200}, false},
		{reviewScope{total: 200, outsideTests: 150}, reviewScope{total: 500, outsideTests: 290}, false},
		{reviewScope{total: 10, outsideTests: 10}, reviewScope{total: 109, outsideTests: 109}, false},
		{reviewScope{total: 0, outsideTests: 0}, reviewScope{total: 200, outsideTests: 200}, false},
		{reviewScope{total: 360, outsideTests: 189}, reviewScope{total: 2958, outsideTests: 1168}, true},
	} {
		prev.FirstBody = tc.base.footer(false, "main")
		info.Files = files(tc.current.outsideTests, tc.current.total-tc.current.outsideTests)
		if got := run(true); (got != "") != tc.warn || (tc.warn && !strings.Contains(got, "first review")) {
			t.Errorf("%+v got %q", tc, got)
		}
	}
	for _, bad := range []string{"", "<!-- elyoraa-size-v1 bad -->", reviewScope{total: 1, outsideTests: 2}.footer(true, "main")} {
		prev.FirstBody = bad
		if run(true) != "" {
			t.Fatal("invalid baseline")
		}
	}
}

func TestLegacyScope(t *testing.T) {
	ignore := func(p string) bool { return p == "skip" }
	raw := "5\t3\ta.go\n4\t1\ta_test.go\n4\t3\tui/__tests__/foo.ts\n4\t5\tapi/test_setup.py\n9\t0\tfoo.spec.tsx\n90\t8\tgenerated/api.go\n1\t2\tskip\n-\t-\timage.png\n"
	if got := parseScope(raw, ignore); got != (reviewScope{total: 38, outsideTests: 8}) {
		t.Fatal(got)
	}
	for _, bad := range []string{"invalid", "1\t2\told => new", "-1\t1\tx", "1\t0\t\"quoted\""} {
		if got := parseScope(raw+bad, ignore); got.total != 0 {
			t.Fatalf("%q %+v", bad, got)
		}
	}
}

// The publication marker is appended after the size footer on every published
// review. Footer parsing must scan marker lines rather than requiring the
// footer to be the body's final line.
func TestSizeFooterParsedBeforePublicationMarker(t *testing.T) {
	info := &github.PRInfo{BaseRef: "main", HeadSHA: "latest"}
	prev := &github.PreviousReview{
		FirstHead: "first",
		Rounds:    []github.ReviewRound{{Head: "earlier", ChangesRequested: true}},
	}
	base := reviewScope{total: 360, outsideTests: 189}
	current := reviewScope{total: 2958, outsideTests: 1168}
	// Footer followed by the trailing publication marker — the shape of every
	// real published review body.
	prev.FirstBody = "review body" + base.footer(false, "main") + "\n\n<!-- elyoraa-pub:deadbeef -->"
	info.Files = []*github.FileInfo{
		{Path: "code.go", Additions: current.outsideTests},
		{Path: "code_test.go", Additions: current.total - current.outsideTests},
	}
	got := scopeSummary(t.Context(), "", prev, info, false, true, nil)
	if got == "" || !strings.Contains(got, "first review") {
		t.Fatalf("size footer shadowed by publication marker: %q", got)
	}
}
