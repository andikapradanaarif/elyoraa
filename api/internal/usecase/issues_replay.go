package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func fingerprint(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
}

// Freeze the first authorized batch for a delivery before any external write.
// Replaying a job can regenerate different model text or reorder the issues.
func (r *ReviewUsecase) createIssues(ctx context.Context, j *domain.Review, props []domain.ProposedIssue) (string, error) {
	if !mayCreateIssues(j.TriggerAssociation) {
		return "\n\n_Issue creation skipped — only repository collaborators can create issues._", nil
	}
	if j.IsIssue() && !j.PriorBotReply {
		return "\n\n_Issue creation skipped. Please review the proposed breakdown and confirm in a follow-up mention._", nil
	}
	if r.q == nil || j.DeliveryID == "" {
		return "\n\nIssue creation paused because the operation could not be recorded.", errors.New("missing issue operation storage or delivery")
	}
	source := fmt.Sprintf("%s/%s#%d", strings.ToLower(j.Owner), strings.ToLower(j.Repo), j.PRNumber)
	plan := make([]domain.ProposedIssue, 0)
	seen := map[string]bool{}
	for _, p := range props {
		p.Title = github.RedactIssueField(strings.TrimSpace(p.Title))
		p.Body = github.RedactIssueField(p.Body)
		p.Labels = append([]string(nil), p.Labels...)
		for i, label := range p.Labels {
			p.Labels[i] = github.RedactIssueField(label)
		}
		normalized := strings.ToLower(strings.Join(strings.Fields(p.Title), " "))
		if normalized == "" || seen[normalized] {
			continue
		}
		seen[normalized] = true
		plan = append(plan, p)
		if len(plan) == maxCreatedIssues {
			break
		}
	}
	if len(plan) == 0 {
		return "\n\nNo valid issue titles were supplied.", errors.New("empty issue batch")
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	journal := r.q.Journal()
	frozen, _, err := journal.Reserve(ctx, "batch:"+fingerprint(source, j.DeliveryID), string(data))
	if err != nil || json.Unmarshal([]byte(frozen), &plan) != nil {
		return "\n\nIssue creation paused because the operation could not be recorded.", errors.New("issue plan unavailable")
	}
	var suggested []string
	for _, p := range plan {
		suggested = append(suggested, p.Labels...)
	}
	var resolved map[string]string
	var links strings.Builder
	create := func(p domain.ProposedIssue, id, marker string) (string, error) {
		if resolved == nil {
			resolved = r.gh.ResolveLabels(ctx, j.InstallationID, j.Owner, j.Repo, []string{r.cfg.BotHandle}, suggested)
		}
		var labels []string
		for _, l := range append([]string{r.cfg.BotHandle}, p.Labels...) {
			if label, ok := resolved[strings.ToLower(strings.TrimSpace(l))]; ok {
				labels = append(labels, label)
			}
		}
		issue, err := r.gh.CreateIssue(ctx, j.InstallationID, j.Owner, j.Repo, p.Title, p.Body+"\n\n"+marker, labels)
		if err == nil {
			return issue.URL, nil
		}
		if github.IsConfirmedIssueNotCreated(err) {
			// A definitive validation/permission rejection cannot have
			// created the issue. Free the title so a corrected retry is not
			// deadlocked forever; timeouts, 408s and 5xx stay pending for
			// marker reconciliation because the write may have committed.
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			if releaseErr := journal.Release(release, id); releaseErr != nil {
				slog.Warn("release rejected issue operation", "operation", id, "job", j.JobKey, "error", releaseErr)
			}
			cancel()
		}
		return "", err
	}
	for _, p := range plan {
		normalized := strings.ToLower(strings.Join(strings.Fields(p.Title), " "))
		id := fingerprint(source, normalized)
		marker := "<!-- elyoraa-issue:" + id + " -->"
		if ctx.Err() != nil {
			if links.Len() > 0 {
				return "\n\n**Issue results**" + links.String(), ctx.Err()
			}
			return "", ctx.Err()
		}
		url, won, err := journal.Reserve(ctx, id, "")
		if err == nil && won {
			url, err = create(p, id, marker)
		} else if err == nil && url == "" {
			var found string
			found, err = r.gh.FindMarkedIssue(ctx, j.InstallationID, j.Owner, j.Repo, r.cfg.BotHandle, marker)
			if err == nil {
				if found != "" {
					url = found
				} else {
					// FindMarkedIssue scanned every page without error: absence is
					// confirmed, not merely unknown. Adopt the pending reservation
					// and re-create instead of deadlocking this title forever.
					url, err = create(p, id, marker)
				}
			}
		} else if err == nil {
			fmt.Fprintf(&links, "\n- %s — %s", url, p.Title)
			continue
		}
		if err == nil && url != "" {
			// If the response arrived as the job was cancelled, still save its URL.
			save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			err = journal.Confirm(save, id, url)
			cancel()
		}
		if err != nil || url == "" {
			slog.Warn("unconfirmed issue operation", "operation", id, "job", j.JobKey, "error", err)
			fmt.Fprintf(&links, "\n- Could not confirm **%s**. Check GitHub before retrying. Further issue creation paused.", p.Title)
			return "\n\n**Issue results**" + links.String(), errors.New("unconfirmed issue operation " + id)
		}
		fmt.Fprintf(&links, "\n- %s — %s", url, p.Title)
	}
	return "\n\n**Issue results**" + links.String(), nil
}
