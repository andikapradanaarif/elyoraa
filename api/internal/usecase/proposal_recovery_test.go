package usecase

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/repository/queue"
)

// A failed acceptance must not permanently own the proposal. Once a complete
// issue scan proves the ambiguous write never landed, a retry may adopt the
// pending operation and finish the same proposal exactly once.
func TestAcceptProposalRetriesIncompleteIssueCreation(t *testing.T) {
	advanceLease := freezeIssueLeaseClock(t, time.Unix(1_800_000_000, 0))
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch p := strings.TrimPrefix(req.URL.Path, "/api/v3"); p {
		case "/app/installations/1/access_tokens":
			_, _ = fmt.Fprint(w, `{"token":"fixture","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/repos/o/r/pulls/7":
			_, _ = fmt.Fprint(w, `{"state":"open","base":{"sha":"new-base","ref":"main"},"head":{"sha":"head"}}`)
		case "/repos/o/r/labels":
			_, _ = fmt.Fprint(w, `[{"name":"bot"}]`)
		case "/repos/o/r/issues":
			if req.Method == http.MethodGet {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			var payload struct{ Title string }
			if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || payload.Title != "Store" {
				t.Errorf("unexpected issue create payload %+v", payload)
			}
			if posts.Add(1) == 1 {
				http.Error(w, "lost before commit", http.StatusBadGateway)
				return
			}
			_, _ = fmt.Fprint(w, `{"number":8,"html_url":"https://example.com/8"}`)
		case "/repos/o/r/issues/7/comments":
			_, _ = fmt.Fprint(w, `{"id":123}`)
		default:
			t.Errorf("unexpected %s %s", req.Method, p)
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()

	r := ReviewUsecase{
		cfg: &config.Config{BotHandle: "bot", CommentTimeout: 5 * time.Second},
		gh:  fixtureClient(t, srv.URL),
		q:   queue.New(1, nil, nil, 2),
	}
	ctx := t.Context()
	j := domain.Review{
		Owner: "o", Repo: "r", PRNumber: 7, HeadSHA: "head", BaseSHA: "old-base",
		DeliveryID: "first", InstallationID: 1, TriggerAssociation: "MEMBER",
		Type: "split", SplitCreate: true,
	}
	p, err := parseProposal("```json\n" + `{"proposal_markdown":"Sequence","issues":[{"title":"Store","body":"Original scope"}]}` + "\n```")
	if err != nil {
		t.Fatal(err)
	}
	p.ID, p.Status, p.Head, p.Base = "version", "open", "head", "main"
	if err := r.q.Journal().ReplaceProposal(ctx, proposalKey(&j), queue.Proposal{}, p); err != nil {
		t.Fatal(err)
	}
	if !bindProposal(r.q.Journal(), ctx, &j) {
		t.Fatal("initial proposal did not bind")
	}
	if err := r.acceptProposal(ctx, &j); err == nil {
		t.Fatal("first ambiguous issue write should fail")
	}
	if posts.Load() != 1 {
		t.Fatalf("posts after first acceptance = %d", posts.Load())
	}
	stored, err := r.q.Journal().Proposal(ctx, proposalKey(&j))
	if err != nil || stored.Status != "accepted" || stored.IssuesComplete {
		t.Fatalf("proposal after failed acceptance = %+v, %v", stored, err)
	}

	j.DeliveryID = "second"
	j.ProposalID = ""
	if !bindProposal(r.q.Journal(), ctx, &j) {
		t.Fatal("incomplete accepted proposal did not rebind")
	}
	if err := r.acceptProposal(ctx, &j); err == nil {
		t.Fatal("active lease allowed immediate acceptance retry")
	}
	if posts.Load() != 1 {
		t.Fatalf("active lease allowed a duplicate issue POST: posts=%d", posts.Load())
	}

	advanceLease(2*time.Minute + time.Second)
	j.DeliveryID = "third"
	j.ProposalID = ""
	if !bindProposal(r.q.Journal(), ctx, &j) {
		t.Fatal("incomplete accepted proposal did not rebind after lease expiry")
	}
	if err := r.acceptProposal(ctx, &j); err != nil {
		t.Fatalf("post-expiry acceptance retry: %v", err)
	}
	if posts.Load() != 2 {
		t.Fatalf("confirmed-absent issue was not recreated exactly once after lease expiry: posts=%d", posts.Load())
	}
	stored, err = r.q.Journal().Proposal(ctx, proposalKey(&j))
	if err != nil || !stored.IssuesComplete {
		t.Fatalf("completed proposal = %+v, %v", stored, err)
	}

	j.DeliveryID = "fourth"
	if !errors.Is(r.acceptProposal(ctx, &j), queue.ErrProposalChanged) {
		t.Fatal("completed proposal accepted a new delivery")
	}
	if posts.Load() != 2 {
		t.Fatalf("duplicate acceptance created another issue: posts=%d", posts.Load())
	}
}
