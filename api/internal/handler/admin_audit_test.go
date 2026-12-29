package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andikapradanaarif/elyoraa/internal/config"
	"github.com/andikapradanaarif/elyoraa/internal/repository"
)

func seedAdminAuditRows(t *testing.T, store repository.AuditStore, owner, repo string) (repository.Publication, repository.AgentRun) {
	t.Helper()
	ctx := context.Background()
	runID, err := store.CreateRun(ctx, repository.AgentRun{
		Owner: owner, Repo: repo, SubjectType: "pr", SubjectNumber: 12, JobKey: owner + "/" + repo + "/12/head",
		DeliveryID: "delivery-admin", JobType: "review", Phase: "discovery", Attempt: 1, Runner: "crush", Status: "running", StartedAt: time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := store.FinishRun(ctx, runID, repository.AgentRunFinish{Status: "completed", InputTokens: 10, OutputTokens: 2, FinishedAt: time.Now()}); err != nil {
		t.Fatalf("finish run: %v", err)
	}
	if err := store.AppendMessage(ctx, repository.AgentMessage{RunID: runID, Seq: 1, Turn: 1, Role: "assistant", Content: "done"}); err != nil {
		t.Fatalf("append message: %v", err)
	}
	pubID, err := store.CreatePublication(ctx, repository.Publication{
		Owner: owner, Repo: repo, SubjectType: "pr", SubjectNumber: 12, JobKey: owner + "/" + repo + "/12/head",
		DeliveryID: "delivery-admin", JobType: "review", Verdict: "REQUEST_CHANGES", Body: "review body",
		GitHubKind: "pr_review", GitHubID: 99, PublishedAt: time.Now(),
	})
	if err != nil {
		t.Fatalf("create publication: %v", err)
	}
	if err := store.LinkRunsToPublication(ctx, owner+"/"+repo+"/12/head", "delivery-admin", pubID); err != nil {
		t.Fatalf("link runs: %v", err)
	}
	pub, err := store.GetPublication(ctx, pubID)
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	return pub, run
}

func auditAdminRequest(method, target string) (*http.Request, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(method, target, strings.NewReader(""))
	ctx := context.WithValue(req.Context(), memberKey, repository.AdminMember{ID: 1, Email: "admin@example.com", Role: "admin"})
	return req.WithContext(ctx), httptest.NewRecorder()
}

func TestAdminAuditEndpoints(t *testing.T) {
	pool := testHandlerProjectPool(t)
	audit := repository.NewAuditStore(pool)
	owner, repo := uniqueHandlerProjectParts("adminaudit")
	pub, run := seedAdminAuditRows(t, audit, owner, repo)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM agent_messages WHERE run_id IN (SELECT id FROM agent_runs WHERE owner = $1 AND repo = $2)`, owner, repo)
		_, _ = pool.Exec(ctx, `DELETE FROM agent_runs WHERE owner = $1 AND repo = $2`, owner, repo)
		_, _ = pool.Exec(ctx, `DELETE FROM publications WHERE owner = $1 AND repo = $2`, owner, repo)
	})
	a := NewAdmin(nil, nil, nil, false, audit)

	target := fmt.Sprintf("/admin/api/publications?repo=%s/%s&verdict=request_changes", owner, repo)
	req, rec := auditAdminRequest("GET", target)
	a.listPublications(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list publications status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pubsOut struct {
		Publications []repository.Publication `json:"publications"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pubsOut); err != nil || len(pubsOut.Publications) != 1 || pubsOut.Publications[0].ID != pub.ID {
		t.Fatalf("publications response=%s err=%v", rec.Body.String(), err)
	}

	req, rec = auditAdminRequest("GET", fmt.Sprintf("/admin/api/publications/%d", pub.ID))
	req.SetPathValue("id", fmt.Sprint(pub.ID))
	a.getPublication(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get publication status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pubDetail struct {
		Publication repository.Publication `json:"publication"`
		Runs        []repository.AgentRun  `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pubDetail); err != nil || pubDetail.Publication.ID != pub.ID || len(pubDetail.Runs) != 1 || pubDetail.Runs[0].ID != run.ID {
		t.Fatalf("publication detail=%s err=%v", rec.Body.String(), err)
	}

	req, rec = auditAdminRequest("GET", fmt.Sprintf("/admin/api/runs?repo=%s/%s&phase=discovery&status=completed", owner, repo))
	a.listRuns(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list runs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var runsOut struct {
		Runs []repository.AgentRun `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &runsOut); err != nil || len(runsOut.Runs) != 1 || runsOut.Runs[0].ID != run.ID {
		t.Fatalf("runs response=%s err=%v", rec.Body.String(), err)
	}

	req, rec = auditAdminRequest("GET", fmt.Sprintf("/admin/api/runs/%d", run.ID))
	req.SetPathValue("id", fmt.Sprint(run.ID))
	a.getRun(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get run status=%d body=%s", rec.Code, rec.Body.String())
	}

	req, rec = auditAdminRequest("GET", fmt.Sprintf("/admin/api/runs/%d/messages", run.ID))
	req.SetPathValue("id", fmt.Sprint(run.ID))
	a.getRunMessages(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("messages status=%d body=%s", rec.Code, rec.Body.String())
	}
	var messagesOut struct {
		Run      repository.AgentRun       `json:"run"`
		Messages []repository.AgentMessage `json:"messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &messagesOut); err != nil || messagesOut.Run.ID != run.ID || len(messagesOut.Messages) != 1 || messagesOut.Messages[0].Content != "done" {
		t.Fatalf("messages response=%s err=%v", rec.Body.String(), err)
	}

	for _, path := range []string{"/admin/api/publications/not-an-int", "/admin/api/runs/not-an-int"} {
		req, rec = auditAdminRequest("GET", path)
		req.SetPathValue("id", "not-an-int")
		if strings.HasPrefix(path, "/admin/api/publications") {
			a.getPublication(rec, req)
		} else {
			a.getRun(rec, req)
		}
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d, want 400", path, rec.Code)
		}
	}
	req, rec = auditAdminRequest("GET", "/admin/api/runs/999999")
	req.SetPathValue("id", "999999")
	a.getRun(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing run status=%d, want 404", rec.Code)
	}

	withoutAudit := NewAdmin(nil, nil, nil, false)
	req, rec = auditAdminRequest("GET", "/admin/api/runs")
	withoutAudit.listRuns(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("auditless list status=%d, want 501", rec.Code)
	}
}

func TestAdminAuditRoutesRequireMember(t *testing.T) {
	a, _, _ := testAdminHandler(t, &config.Config{})
	a.audit = repository.NewAuditStore(nil)
	mux := adminTestMux(a)
	for _, path := range []string{"/admin/api/publications", "/admin/api/runs", "/admin/api/runs/1/messages"} {
		req := httptest.NewRequest("GET", path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s unauthenticated status=%d, want 401", path, rec.Code)
		}
	}
}
