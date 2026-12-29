package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"text/template"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// triageGate runs the cohesion-triage pass and returns the verdict. The pass
// is pinned read-only — no sync, no history — and capped at GATE_TIMEOUT.
// Fallback on any triage failure is budget-aware: a PR within budget falls
// back to review (a small PR is never refused because triage flaked) while an
// over-budget PR falls back to split. Only cancellation of the PARENT job
// context — a newer push or explicit request superseding this job — returns
// an error.
func (r *ReviewUsecase) triageGate(ctx context.Context, j *domain.Review, worktree string, prInfo *github.PRInfo, size prSize) (gateVerdict, error) {
	budget := jobBudget(r.cfg, *j)
	fallback := func() gateVerdict {
		if size.tooBig(budget) {
			return gateVerdict{Verdict: "split"}
		}
		return gateVerdict{Verdict: "review"}
	}

	// Zero-cost decisions the model never needs to make: a trivially small PR
	// cannot meaningfully mix topics, a truly truncated manifest cannot be
	// reviewed honestly, and extreme effort with no mechanical excuse is far
	// past a single pass.
	if trivialPR(size) {
		return gateVerdict{Verdict: "review", Reason: "trivial small single-scope change"}, nil
	}
	if size.Truncated || extremeChurn(size, budget) {
		return gateVerdict{Verdict: "split"}, nil
	}

	prompt, err := r.renderGatePrompt(j, prInfo, size)
	if err != nil {
		slog.Warn("gate: render prompt failed, using fallback", "job", j.JobKey, "error", err)
		r.gateFallback(size.tooBig(budget))
		return fallback(), nil
	}

	tctx, tcancel := context.WithTimeout(ctx, r.cfg.GateTimeout)
	out, _, _, err := r.runReviewCrush(tctx, j, worktree, prompt, "gate", validateGateOutput, prInfo, nil)
	tcancel()
	if err != nil {
		if ctx.Err() != nil {
			// Parent job context cancelled/deadlined — real cancellation,
			// not a triage failure. Don't fall back into work the job
			// context can no longer support.
			return gateVerdict{}, queue.ErrJobCancelled
		}
		slog.Warn("gate: triage failed, using fallback", "job", j.JobKey, "error", err)
		r.gateFallback(size.tooBig(budget))
		return fallback(), nil
	}

	verdict, verr := parseGateVerdict(out)
	if verr != nil {
		slog.Warn("gate: unparseable verdict, using fallback", "job", j.JobKey, "error", verr)
		r.gateFallback(size.tooBig(budget))
		return fallback(), nil
	}
	if r.metrics != nil {
		r.metrics.IncGateVerdict(verdict.Verdict)
	}
	slog.Info("gate verdict", "job", j.JobKey, "verdict", verdict.Verdict, "reason", verdict.Reason, "topics", verdict.Topics)
	return verdict, nil
}

// gateFallback counts fallback outcomes distinctly from agent-chosen ones —
// it measures how often the triage pass actually failed, and in which
// direction the budget-aware default fired.
func (r *ReviewUsecase) gateFallback(overBudget bool) {
	if r.metrics == nil {
		return
	}
	if overBudget {
		r.metrics.IncGateVerdict("fallback_split")
	} else {
		r.metrics.IncGateVerdict("fallback_review")
	}
}

// gateVerdict is the gate agent's structured output. Topics is optional —
// its absence stays backward-compatible with earlier verdicts — but when
// present it must decode as a string slice or the verdict is malformed.
type gateVerdict struct {
	Verdict string   `json:"verdict"` // "review" | "split"
	Reason  string   `json:"reason"`
	Topics  []string `json:"topics,omitempty"`
}

func parseGateVerdict(out string) (gateVerdict, error) {
	matches := findFencedBlocks(out, "json")
	if len(matches) == 0 {
		return gateVerdict{}, errors.New("no verdict block")
	}
	last := matches[len(matches)-1]
	var v gateVerdict
	if err := json.Unmarshal([]byte(last.body), &v); err != nil {
		return gateVerdict{}, fmt.Errorf("unparseable verdict block: %w", err)
	}
	switch v.Verdict {
	case "review", "split":
		return v, nil
	}
	return gateVerdict{}, fmt.Errorf("unknown verdict %q", v.Verdict)
}

// validateGateOutput makes a missing/malformed verdict a retriable failure.
func validateGateOutput(out string) error {
	_, err := parseGateVerdict(out)
	return err
}

func (r *ReviewUsecase) renderGatePrompt(j *domain.Review, prInfo *github.PRInfo, size prSize) (string, error) {
	tmpl, err := template.ParseFiles(filepath.Join(r.cfg.PromptsDir, "gate.md"))
	if err != nil {
		return "", err
	}

	// The compact diff lets small and medium PRs be judged in a single turn
	// with zero tool calls; larger PRs get the manifest plus spot checks.
	patchCap := min(r.cfg.MaxPatchBytes, 48<<10)
	if patchCap <= 0 {
		patchCap = 48 << 10
	}
	patch, _, _ := reviewPatchDetailed(prInfo, patchCap)
	data := map[string]any{
		"Owner":         j.Owner,
		"Repo":          j.Repo,
		"RepoKey":       fmt.Sprintf("%s/%s", j.Owner, j.Repo),
		"PRNumber":      j.PRNumber,
		"Title":         j.Title,
		"Body":          j.Body,
		"Author":        j.Author,
		"HeadSHA":       j.HeadSHA,
		"BaseSHA":       effectiveBaseSHA(prInfo, j),
		"BotHandle":     r.cfg.BotHandle,
		"Size":          size,
		"BudgetMinutes": jobBudget(r.cfg, *j),
		"Files":         prInfo.Files,
		"Truncated":     prInfo.FilesTruncated,
		"PatchText":     patch,
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}
