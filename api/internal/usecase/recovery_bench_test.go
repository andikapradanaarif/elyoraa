package usecase

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func benchmarkMigrationComments() (domain.Comment, domain.Comment) {
	checkpoint := domain.Comment{
		Path: "backend/migration/create_business_paylater_enrollments_table.sql", Line: 2, Severity: "medium",
		RootCause: "An already-shipped migration add_paylater_merchant_agreement_flow_and_enrollment was renamed in place; name-keyed migration tracking leaves applied databases with stale rows and a broken down chain.",
		Body:      "Renaming the already-merged migration add_paylater_merchant_agreement_flow_and_enrollment breaks migration immutability. Applied and fresh databases diverge and Down stops with ErrNoDownMigration.",
	}
	final := checkpoint
	final.RootCause = "A shipped migration was renamed rather than preserved with a forward migration; name-keyed migration tracking leaves applied databases with stale rows and a broken down chain."
	final.Body = "The already-merged migration add_paylater_merchant_agreement_flow_and_enrollment was renamed, breaking migration immutability. Applied and fresh databases diverge and Down stops with ErrNoDownMigration."
	return checkpoint, final
}

func BenchmarkDefectMatchMigrationRewrite(b *testing.B) {
	checkpoint, final := benchmarkMigrationComments()
	a, c := defectIDFromComment("", 0, checkpoint), defectIDFromComment("", 0, final)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if conf := matchDefects(a, c, nil); conf != matchStrong && conf != matchExact {
			b.Fatalf("weak match confidence %s", conf)
		}
	}
}

func BenchmarkCheckpointReconciliation(b *testing.B) {
	checkpoint, finalComment := benchmarkMigrationComments()
	ledger := []checkpointRecord{{ID: "cp_0001", State: checkpointSaved, Comment: checkpoint}}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		final := &domain.Output{Comments: []domain.Comment{finalComment}}
		if _, reason := applyCheckpointReconciliation(final, ledger, nil); reason != "" {
			b.Fatalf("unexpected conflict: %s", reason)
		}
	}
}

func benchmarkReviewState(files, findings int) (*domain.Review, *github.PRInfo, *reviewProgress, *domain.Output) {
	j := &domain.Review{Owner: "o", Repo: "r", PRNumber: 1, BaseSHA: "base", HeadSHA: "head"}
	pr := &github.PRInfo{Owner: j.Owner, Repo: j.Repo, Number: j.PRNumber, BaseSHA: j.BaseSHA, HeadSHA: j.HeadSHA}
	out := &domain.Output{Summary: "assessment", HighSeveritySweep: "checked", Comments: []domain.Comment{},
		PassesCompleted: []string{"correctness", "error_handling", "security", "concurrency", "compatibility", "maintainability"}}
	for i := range files {
		path := fmt.Sprintf("file%d.go", i)
		pr.Files = append(pr.Files, &github.FileInfo{Path: path, Patch: "@@ -1 +1 @@\n-old\n+new\n"})
		out.FilesReviewed = append(out.FilesReviewed, path)
		if i < findings {
			out.Comments = append(out.Comments, domain.Comment{Path: path, Line: 1, Severity: "medium", Body: "the write can be lost",
				RootCause: "write is not serialized", Verification: "check both writes persist", Baseline: "base serialized writes"})
		}
	}
	p := newReviewProgress(pr)
	p.start(time.Now().Add(time.Hour))
	return j, pr, p, out
}

func BenchmarkRecoveryDeterministicCost(b *testing.B) {
	j, pr, p, output := benchmarkReviewState(50, 40)
	ledger := make([]checkpointRecord, 30)
	for i := range ledger {
		c := output.Comments[i]
		ledger[i] = checkpointRecord{ID: fmt.Sprintf("cp_%04d", i+1), State: checkpointSaved, Comment: c, Original: c}
		p.checkpoints[ledger[i].ID] = &ledger[i]
	}
	raw, err := json.Marshal(output)
	if err != nil {
		b.Fatal(err)
	}
	truncated := string(raw[:len(raw)-1])
	b.Run("checkpoint_30", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			final := cloneOutput(output)
			if _, reason := applyCheckpointReconciliation(final, ledger, pr.Files); reason != "" {
				b.Fatal(reason)
			}
		}
	})
	b.Run("candidate_40", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := validateRecoveryCandidate(output, output, nil, nil, pr.Files, recoveryObjective{Kind: "semantic"}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("stage_50_files_30_checkpoints", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.stageRecovery(recoveryObjective{Kind: "checkpoint"})
		}
	})
	b.Run("evidence_50", func(b *testing.B) {
		p := newReviewProgress(pr)
		p.requirePatches(pr, output.FilesReviewed)
		b.ReportAllocs()
		for b.Loop() {
			p.start(time.Now().Add(time.Hour))
			for _, file := range pr.Files {
				if _, err := p.diffPage(file.Path, file.Patch, 0); err != nil {
					b.Fatal(err)
				}
			}
		}
	})
	b.Run("salvage_40", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !salvageReview(truncated).Complete {
				b.Fatal("truncated review prefix not recovered")
			}
		}
	})
	b.Run("final_validation_50_files_clean", func(b *testing.B) {
		_, _, clean, out := benchmarkReviewState(50, 0)
		b.ReportAllocs()
		for b.Loop() {
			if _, err := validateFinalReview(b.Context(), j, pr, clean, out, nil, domain.RepoConfig{}, locationPlan{}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
