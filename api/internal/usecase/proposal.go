package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

func proposalKey(j *domain.Review) string {
	return fmt.Sprintf("%s/%s#%d", j.Owner, j.Repo, j.PRNumber)
}

func parseProposal(out string) (queue.Proposal, error) {
	var p queue.Proposal
	blocks := findFencedBlocks(out, "json")
	bad := errors.New("invalid structured split proposal")
	if len(blocks) != 1 || json.Unmarshal([]byte(blocks[0].body), &p) != nil || len(p.Issues) < 1 || len(p.Issues) > maxCreatedIssues {
		return queue.Proposal{}, bad
	}
	p = queue.Proposal{Markdown: github.RedactIssueField(strings.TrimSpace(p.Markdown)), Issues: p.Issues}
	if p.Markdown == "" || len(p.Markdown) > 2500 {
		return queue.Proposal{}, bad
	}
	seen := map[string]bool{}
	for i := range p.Issues {
		v := &p.Issues[i]
		v.Title = github.RedactIssueField(strings.Join(strings.Fields(v.Title), " "))
		v.Body = github.RedactIssueField(strings.TrimSpace(v.Body))
		key := strings.ToLower(v.Title)
		if seen[key] || key == "" || len(v.Title) > 200 || v.Body == "" || len(v.Body) > 4000 || len(v.Labels) > 8 {
			return queue.Proposal{}, bad
		}
		seen[key] = true
		for k, l := range v.Labels {
			l = github.RedactIssueField(strings.TrimSpace(l))
			if len(l) > 50 || l == "" || strings.ContainsAny(l, "\r\n") {
				return queue.Proposal{}, bad
			}
			v.Labels[k] = l
		}
	}
	return p, nil
}

func renderProposal(p queue.Proposal) string {
	var s strings.Builder
	s.WriteString(p.Markdown)
	for i, item := range p.Issues {
		fmt.Fprintf(&s, "\n\n### %d. %s\n\n%s", i+1, item.Title, item.Body)
		if len(item.Labels) > 0 {
			fmt.Fprintf(&s, "\n\nSuggested labels: %s", strings.Join(item.Labels, ", "))
		}
	}
	return s.String()
}

func bindProposal(store *queue.Journal, ctx context.Context, j *domain.Review) bool {
	p, err := store.Proposal(ctx, proposalKey(j))
	bindable := p.Status == "open" || (p.Status == "accepted" && !p.IssuesComplete)
	if err != nil || p.ID == "" || p.Head != j.HeadSHA || !bindable {
		return false
	}
	j.ProposalID = p.ID
	return true
}

func (r *ReviewUsecase) acceptProposal(ctx context.Context, j *domain.Review) error {
	if !mayCreateIssues(j.TriggerAssociation) || j.DeliveryID == "" || j.ProposalID == "" || r.q == nil {
		return queue.ErrProposalChanged
	}
	store := r.q.Journal()
	key := proposalKey(j)
	p, err := store.Proposal(ctx, key)
	if err != nil {
		return err
	}
	if p.ID != j.ProposalID || p.Head != j.HeadSHA || len(p.Issues) == 0 {
		return queue.ErrProposalChanged
	}
	pr, err := r.gh.GetPRMetadata(ctx, j.InstallationID, j.Owner, j.Repo, j.PRNumber)
	if err != nil {
		return err
	}
	if pr.IsDraft || pr.Closed || pr.Merged || pr.HeadSHA != p.Head || pr.BaseRef != p.Base {
		return queue.ErrProposalChanged
	}
	current := p
	if p.Status == "open" {
		next := p
		next.Status = "accepted"
		next.AcceptedBy = j.DeliveryID
		next.IssuesComplete = false
		if err = store.ReplaceProposal(ctx, key, p, next); err != nil {
			if r.metrics != nil && errors.Is(err, queue.ErrProposalChanged) {
				r.metrics.IncSplitEvent("rejected_stale")
			}
			return err
		}
		current = next
		if r.metrics != nil {
			r.metrics.IncSplitEvent("accepted")
		}
	} else if p.Status != "accepted" || (p.IssuesComplete && p.AcceptedBy != j.DeliveryID) {
		if r.metrics != nil {
			r.metrics.IncSplitEvent("rejected_stale")
		}
		return queue.ErrProposalChanged
	}
	var createdIssues []repository.PublishedIssue
	note, createErr := r.createIssues(ctx, j, p.Issues, &createdIssues)
	body := "Accepted the saved split proposal." + note
	commentID, err := r.publishResult(ctx, *j, body)
	if err == nil && commentID != 0 {
		pub := r.newPublication(j, "split", "issue_comment", body, commentID)
		pub.CreatedIssues = createdIssues
		r.recordPublication(ctx, j, pub)
	}
	if err != nil {
		return err
	}
	if createErr == nil && !current.IssuesComplete {
		complete := current
		complete.IssuesComplete = true
		if err = store.ReplaceProposal(ctx, key, current, complete); err != nil {
			return err
		}
	}
	return createErr
}
