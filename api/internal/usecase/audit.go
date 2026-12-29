package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Audit persistence is deliberately write-only in the review path. These
// helpers are best-effort: a database outage must never change a verdict,
// block a reply, or turn a successful GitHub publication into a job failure.
func detachedAuditContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func auditJobType(j *domain.Review) string {
	if j.Type == "" {
		return "review"
	}
	return j.Type
}

func auditSubjectType(j *domain.Review) string {
	if j.IsPR() {
		return "pr"
	}
	return "issue"
}

func (r *ReviewUsecase) createAgentRun(ctx context.Context, j *domain.Review, phase string, attempt int, model string, startedAt time.Time) int64 {
	if r.audit == nil {
		return 0
	}
	auditCtx, cancel := detachedAuditContext(ctx)
	defer cancel()
	id, err := r.audit.CreateRun(auditCtx, repository.AgentRun{
		ProjectID:      j.ProjectID,
		Owner:          j.Owner,
		Repo:           j.Repo,
		SubjectType:    auditSubjectType(j),
		SubjectNumber:  j.PRNumber,
		SubjectTitle:   j.Title,
		HeadSHA:        j.HeadSHA,
		BaseSHA:        j.BaseSHA,
		JobKey:         j.JobKey,
		DeliveryID:     j.DeliveryID,
		TriggerKind:    j.TriggerKind,
		TriggerAuthor:  j.TriggerAuthor,
		JobType:        auditJobType(j),
		Phase:          phase,
		Attempt:        attempt,
		Runner:         "crush",
		RequestedModel: model,
		Status:         "running",
		StartedAt:      startedAt,
	})
	if err != nil {
		slog.Warn("audit create agent run failed", "job", j.JobKey, "phase", phase, "attempt", attempt, "error", err)
		return 0
	}
	return id
}

func (r *ReviewUsecase) finishAgentRun(ctx context.Context, runID int64, fin repository.AgentRunFinish) {
	if r.audit == nil || runID == 0 {
		return
	}
	fin.Error = github.RedactSecrets(fin.Error)
	auditCtx, cancel := detachedAuditContext(ctx)
	defer cancel()
	if err := r.audit.FinishRun(auditCtx, runID, fin); err != nil {
		slog.Warn("audit finish agent run failed", "run", runID, "status", fin.Status, "error", err)
	}
}

func redactPublishedFinding(f domain.Comment) repository.PublishedFinding {
	return repository.PublishedFinding{
		RootCause:      github.RedactSecrets(f.RootCause),
		Baseline:       github.RedactSecrets(f.Baseline),
		Verification:   github.RedactSecrets(f.Verification),
		Symbol:         github.RedactSecrets(f.Symbol),
		Category:       github.RedactSecrets(f.Category),
		Trigger:        github.RedactSecrets(f.Trigger),
		Consequence:    github.RedactSecrets(f.Consequence),
		Family:         github.RedactSecrets(f.Family),
		RegressionTest: github.RedactSecrets(f.RegressionTest),
		Side:           f.Side,
		StartLine:      f.StartLine,
		EndLine:        f.EndLine,
		CodeAnchor:     github.RedactSecrets(f.CodeAnchor),
		Path:           github.RedactSecrets(f.Path),
		Line:           f.Line,
		Severity:       f.Severity,
		Body:           github.RedactSecrets(f.Body),
	}
}

func redactPublishedFindings(findings []domain.Comment) []repository.PublishedFinding {
	if len(findings) == 0 {
		return nil
	}
	out := make([]repository.PublishedFinding, len(findings))
	for i, f := range findings {
		out[i] = redactPublishedFinding(f)
	}
	return out
}

func auditGitHubURL(base, owner, repo, subjectType, kind string, number int, id int64) string {
	if id == 0 {
		return ""
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = "https://github.com"
	}
	subjectPath := "issues"
	if subjectType == "pr" {
		subjectPath = "pull"
	}
	switch kind {
	case "pr_review":
		return fmt.Sprintf("%s/%s/%s/pull/%d#pullrequestreview-%d", base, owner, repo, number, id)
	case "review_comment":
		return fmt.Sprintf("%s/%s/%s/pull/%d#discussion_r%d", base, owner, repo, number, id)
	default:
		return fmt.Sprintf("%s/%s/%s/%s/%d#issuecomment-%d", base, owner, repo, subjectPath, number, id)
	}
}

func (r *ReviewUsecase) newPublication(j *domain.Review, jobType, githubKind, body string, githubID int64) repository.Publication {
	subjectType := auditSubjectType(j)
	return repository.Publication{
		ProjectID:     j.ProjectID,
		Owner:         j.Owner,
		Repo:          j.Repo,
		SubjectType:   subjectType,
		SubjectNumber: j.PRNumber,
		SubjectTitle:  j.Title,
		HeadSHA:       j.HeadSHA,
		BaseSHA:       j.BaseSHA,
		JobKey:        j.JobKey,
		DeliveryID:    j.DeliveryID,
		JobType:       jobType,
		TriggerKind:   j.TriggerKind,
		TriggerAuthor: j.TriggerAuthor,
		Body:          github.RedactSecrets(body),
		GitHubKind:    githubKind,
		GitHubID:      githubID,
		GitHubURL:     auditGitHubURL(r.cfg.GitBaseURL, j.Owner, j.Repo, subjectType, githubKind, j.PRNumber, githubID),
		PublishedAt:   time.Now(),
	}
}

// recordPublication writes one immutable publication and best-effort links
// the job's runs to it. It never returns an error to the review pipeline.
func (r *ReviewUsecase) recordPublication(ctx context.Context, j *domain.Review, pub repository.Publication) int64 {
	if r.audit == nil {
		return 0
	}
	pub.Body = github.TruncateGitHubBody(github.RedactSecrets(pub.Body))
	for i := range pub.CreatedIssues {
		pub.CreatedIssues[i].Title = github.RedactSecrets(pub.CreatedIssues[i].Title)
	}
	auditCtx, cancel := detachedAuditContext(ctx)
	pubID, err := r.audit.CreatePublication(auditCtx, pub)
	cancel()
	if err != nil {
		slog.Warn("audit create publication failed", "job", j.JobKey, "type", pub.JobType, "error", err)
		return 0
	}
	if pubID == 0 || j.DeliveryID == "" {
		return pubID
	}
	linkCtx, linkCancel := detachedAuditContext(ctx)
	defer linkCancel()
	if err := r.audit.LinkRunsToPublication(linkCtx, j.JobKey, j.DeliveryID, pubID); err != nil {
		slog.Warn("audit link runs to publication failed", "job", j.JobKey, "publication", pubID, "error", err)
	}
	return pubID
}
