package usecase

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func TestEarlyEffortGate(t *testing.T) {
	spread := &github.PRInfo{}
	repeated := &github.PRInfo{}
	for i := range 40 {
		name := fmt.Sprintf("pkg%d/main.go", i)
		spread.Files = append(spread.Files, &github.FileInfo{Path: name, Additions: 1, Deletions: 1, Patch: fmt.Sprintf("@@ -1 +1 @@\n-x\n+y%d", i)})
		repeated.Files = append(repeated.Files, &github.FileInfo{Path: name, Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-x\n+y"})
	}
	single := func(name string, n int, patch string) *github.PRInfo {
		return &github.PRInfo{Files: []*github.FileInfo{{Path: name, Additions: n, Patch: patch}}}
	}
	for _, tc := range []struct {
		name               string
		pr                 *github.PRInfo
		mode, trigger, typ string
		minutes, fetches   int
	}{
		{"compact", single("main.go", 80, ""), "deterministic", "", "", 1, 0},
		{"spread", spread, "deterministic", "", "split", 16, 1},
		{"spread triage", spread, "agent", "", "gate", 16, 1},
		{"forced", spread, "agent", "@elyoraa /review", "", 1, 0},
		{"repeated", repeated, "deterministic", "", "", 9, 1},
		{"prose", single("guide.md", 1800, "@@ -0,0 +1,1800 @@\n"+strings.Repeat("+text\n", 1800)), "deterministic", "", "", 6, 1},
		{"missing patch", single("guide.md", 1800, ""), "deterministic", "", "split", 18, 1},
		{"code example", single("guide.md", 1800, "+```go"), "deterministic", "", "split", 18, 1},
		{"fragmented", single("a.go", 1480, strings.Repeat("@@ -1 +1 @@\n+line\n", 4)), "agent", "", "gate", 16, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := testWebhookUsecase(&config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, SizeGateMode: tc.mode, MaxChangedFiles: 50})
			calls := 0
			u.getPRStats = func(context.Context, int64, string, string, int, int, int) (*github.PRInfo, error) {
				calls++
				return tc.pr, nil
			}
			st := sizeStats{changedFiles: len(tc.pr.Files)}
			for _, f := range tc.pr.Files {
				st.additions += f.Additions
				st.deletions += f.Deletions
			}
			j := domain.Review{TriggerComment: tc.trigger}
			u.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, st)
			if j.Type != tc.typ || calls != tc.fetches || j.SizeEstMinutes != tc.minutes || j.SizeLines != st.additions+st.deletions {
				t.Fatalf("job %+v, lookups %d", j, calls)
			}
			if tc.trigger == "" {
				worker := refinedEstimate(tc.pr, &j, 20, nil)
				if worker.EstMinutes != tc.minutes {
					t.Fatalf("worker got %+v", worker)
				}
			}
		})
	}
}

func TestEffortCalibration(t *testing.T) {
	records := make([]queue.JobRecord, calibrationMinJobs)
	for i := range records {
		records[i] = queue.JobRecord{Job: domain.Review{SizeRate: 100, SizeLines: 1800, ReviewEffort: 600}, RefinedLines: 1800, AttemptSeconds: 300, Status: queue.JobStatusCompleted, Type: "review"}
	}
	if got := calibratedLinesPerMinute(records, 100, "", ""); got != 120 {
		t.Fatal(got)
	}
	records[0].Job.ReviewEffort = 0
	if got := calibratedLinesPerMinute(records, 100, "", ""); got != 100 {
		t.Fatal(got)
	}
}

func TestLocalGateSkipsModel(t *testing.T) {
	r := &ReviewUsecase{cfg: &config.Config{}}
	for _, tc := range []struct {
		size prSize
		want string
	}{{prSize{EstMinutes: 15}, "review"}, {prSize{EstMinutes: 46}, "split"}, {prSize{Truncated: true}, "split"}} {
		got, err := r.triageGate(context.Background(), &domain.Review{BudgetMinutes: 15}, "", nil, tc.size)
		if err != nil || got != tc.want {
			t.Fatalf("got %s %v", got, err)
		}
	}
}

func TestEarlyGateFailedLookupRecheckedBeforeModel(t *testing.T) {
	u := testWebhookUsecase(&config.Config{PRSizeGate: true, PRReviewBudgetMinutes: 15, PRLinesPerMinute: 100, SizeGateMode: "agent", MaxChangedFiles: 50})
	j := domain.Review{}
	u.applySizeGate(context.Background(), &j, domain.RepoConfig{}, nil, sizeStats{additions: 80, changedFiles: 40})
	if !j.IsGate() {
		t.Fatalf("missing provisional nomination: %+v", j)
	}
	pr := &github.PRInfo{}
	for i := range 40 {
		pr.Files = append(pr.Files, &github.FileInfo{Path: fmt.Sprintf("generated/%d.go", i), Additions: 2})
	}
	size := refinedEstimate(pr, &j, 100, nil)
	r := &ReviewUsecase{cfg: u.cfg}
	if verdict, err := r.triageGate(context.Background(), &j, "", pr, size); err != nil || verdict != "review" {
		t.Fatalf("local verdict: %s, %v", verdict, err)
	}
}
