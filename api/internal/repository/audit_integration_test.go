package repository

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func auditTestRun(owner, repo, jobKey, deliveryID, phase string, startedAt time.Time) AgentRun {
	return AgentRun{
		Owner:          owner,
		Repo:           repo,
		SubjectType:    "pr",
		SubjectNumber:  123,
		SubjectTitle:   "add audit schema",
		HeadSHA:        "0123456789abcdef",
		BaseSHA:        "abcdef0123456789",
		JobKey:         jobKey,
		DeliveryID:     deliveryID,
		TriggerKind:    "issue_comment",
		TriggerAuthor:  "octocat",
		JobType:        "review",
		Phase:          phase,
		Attempt:        1,
		Runner:         "crush",
		Provider:       "openai",
		RequestedModel: "openai/request",
		Status:         "running",
		StartedAt:      startedAt,
	}
}

func jsonSemanticsEqual(a, b json.RawMessage) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func TestAuditStorePullRequestLifecycle(t *testing.T) {
	pool := testAdminPool(t)
	store := NewAuditStore(pool)
	ctx := context.Background()
	owner, repo := uniqueProjectParts("audit-pr")
	cleanupProjectAuditRows(t, pool, owner, repo)

	jobKey := owner + "/" + repo + "/123/head"
	deliveryID := "delivery-pr-" + repo
	started := microTime(time.Now().Add(-10 * time.Minute))

	discoveryInput := auditTestRun(strings.ToUpper(owner), strings.ToUpper(repo), jobKey, deliveryID, "discovery", started)
	discoveryID, err := store.CreateRun(ctx, discoveryInput)
	if err != nil {
		t.Fatalf("CreateRun discovery: %v", err)
	}
	reconcileID, err := store.CreateRun(ctx, auditTestRun(owner, repo, jobKey, deliveryID, "reconcile", started.Add(time.Second)))
	if err != nil {
		t.Fatalf("CreateRun reconcile: %v", err)
	}
	otherDeliveryID, err := store.CreateRun(ctx, auditTestRun(owner, repo, jobKey, deliveryID+"-other", "discovery", started.Add(2*time.Second)))
	if err != nil {
		t.Fatalf("CreateRun other delivery: %v", err)
	}

	discovery, err := store.GetRun(ctx, discoveryID)
	if err != nil {
		t.Fatalf("GetRun discovery: %v", err)
	}
	if discovery.Owner != owner || discovery.Repo != repo {
		t.Fatalf("run identity not normalized: %q/%q", discovery.Owner, discovery.Repo)
	}
	if discovery.Status != "running" || discovery.FinishedAt != nil || !discovery.StartedAt.Equal(started) {
		t.Fatalf("unexpected initial run state: %+v", discovery)
	}

	finished := microTime(started.Add(90 * time.Second))
	finish := AgentRunFinish{
		Status:           "completed",
		Turns:            5,
		ToolCalls:        4,
		Repaired:         true,
		InputTokens:      1000,
		OutputTokens:     200,
		CachedTokens:     100,
		CacheWriteTokens: 50,
		DurationMS:       90000,
		ResolvedModel:    "openai/resolved",
		FinishedAt:       finished,
	}
	if err := store.FinishRun(ctx, discoveryID, finish); err != nil {
		t.Fatalf("FinishRun discovery: %v", err)
	}
	failedFinish := finish
	failedFinish.Status = "failed"
	failedFinish.Error = "validation failed"
	failedFinish.ResolvedModel = "openai/reconcile"
	if err := store.FinishRun(ctx, reconcileID, failedFinish); err != nil {
		t.Fatalf("FinishRun reconcile: %v", err)
	}
	discovery, err = store.GetRun(ctx, discoveryID)
	if err != nil {
		t.Fatal(err)
	}
	if discovery.Status != "completed" || discovery.Turns != 5 || discovery.ToolCalls != 4 || !discovery.Repaired ||
		discovery.InputTokens != 1000 || discovery.OutputTokens != 200 || discovery.CachedTokens != 100 ||
		discovery.CacheWriteTokens != 50 || discovery.DurationMS != 90000 || discovery.ResolvedModel != "openai/resolved" {
		t.Fatalf("finish metrics did not round-trip: %+v", discovery)
	}
	if discovery.FinishedAt == nil || !discovery.FinishedAt.Equal(finished) {
		t.Fatalf("finished_at = %v, want %v", discovery.FinishedAt, finished)
	}
	messageBase := microTime(started.Add(30 * time.Second))
	messages := []AgentMessage{
		{
			RunID:        discoveryID,
			Seq:          2,
			Turn:         1,
			Role:         "assistant",
			Content:      "second",
			ContentBytes: 6,
			ToolCalls:    json.RawMessage(`[{"id":"call-1","name":"read_file"}]`),
			InputTokens:  20,
			OutputTokens: 8,
			CachedTokens: 2,
			LatencyMS:    30,
			StopReason:   "tool_use",
			CreatedAt:    messageBase.Add(time.Second),
		},
		{
			RunID:        discoveryID,
			Seq:          1,
			Turn:         1,
			Role:         "user",
			Content:      "first",
			ContentBytes: 5,
			InputTokens:  10,
			CreatedAt:    messageBase,
		},
		{
			RunID:        discoveryID,
			Seq:          3,
			Turn:         1,
			Role:         "tool",
			Content:      "tool result",
			ContentBytes: 11,
			ToolCallID:   "call-1",
			ToolName:     "read_file",
			ToolArgs:     json.RawMessage(`{"path":"internal/repository/audit.go"}`),
			ToolError:    true,
			LatencyMS:    5,
			CreatedAt:    messageBase.Add(2 * time.Second),
		},
	}
	for _, msg := range messages {
		if err := store.AppendMessage(ctx, msg); err != nil {
			t.Fatalf("AppendMessage seq %d: %v", msg.Seq, err)
		}
	}
	duplicate := messages[0]
	duplicate.Content = "duplicate must not win"
	if err := store.AppendMessage(ctx, duplicate); err != nil {
		t.Fatalf("AppendMessage duplicate: %v", err)
	}
	gotMessages, err := store.ListRunMessages(ctx, discoveryID)
	if err != nil {
		t.Fatalf("ListRunMessages: %v", err)
	}
	if len(gotMessages) != 3 {
		t.Fatalf("len(messages) = %d, want 3", len(gotMessages))
	}
	for i, wantSeq := range []int{1, 2, 3} {
		if gotMessages[i].Seq != wantSeq {
			t.Fatalf("message %d seq = %d, want %d", i, gotMessages[i].Seq, wantSeq)
		}
	}
	if gotMessages[1].Content != "second" {
		t.Fatalf("duplicate seq overwrote content: %q", gotMessages[1].Content)
	}
	if !jsonSemanticsEqual(gotMessages[2].ToolArgs, json.RawMessage(`{"path":"internal/repository/audit.go"}`)) {
		t.Fatalf("tool args did not round-trip: %s", gotMessages[2].ToolArgs)
	}

	evidence := true
	publishedAt := microTime(started.Add(2 * time.Minute))
	pubID, err := store.CreatePublication(ctx, Publication{
		Owner:            strings.ToUpper(owner),
		Repo:             strings.ToUpper(repo),
		SubjectType:      "pr",
		SubjectNumber:    123,
		SubjectTitle:     "add audit schema",
		HeadSHA:          "0123456789abcdef",
		BaseSHA:          "abcdef0123456789",
		JobKey:           jobKey,
		DeliveryID:       deliveryID,
		JobType:          "review",
		TriggerKind:      "issue_comment",
		TriggerAuthor:    "octocat",
		Verdict:          "changes_requested",
		EvidenceComplete: &evidence,
		RecheckState:     "completed",
		Body:             "published review body",
		Findings: []PublishedFinding{{
			Path: "internal/repository/audit.go", Line: 42, Severity: "high", Body: "nullable foreign keys need care",
			RootCause: "scan target mismatch", Verification: "integration test", Side: "RIGHT",
		}},
		FindingsCount: 1,
		BlockingCount: 1,
		GitHubKind:    "pr_review",
		GitHubID:      991,
		GitHubURL:     "https://github.com/example/pull/123#review-991",
		PublishedAt:   publishedAt,
	})
	if err != nil {
		t.Fatalf("CreatePublication: %v", err)
	}
	publication, err := store.GetPublication(ctx, pubID)
	if err != nil {
		t.Fatalf("GetPublication: %v", err)
	}
	if publication.Owner != owner || publication.Repo != repo || publication.Verdict != "changes_requested" {
		t.Fatalf("publication identity did not round-trip: %+v", publication)
	}
	if publication.EvidenceComplete == nil || !*publication.EvidenceComplete {
		t.Fatalf("evidence_complete = %v, want true", publication.EvidenceComplete)
	}
	if len(publication.Findings) != 1 || publication.Findings[0].Path != "internal/repository/audit.go" || publication.Findings[0].Severity != "high" {
		t.Fatalf("findings did not round-trip: %+v", publication.Findings)
	}
	if !publication.PublishedAt.Equal(publishedAt) {
		t.Fatalf("published_at = %v, want %v", publication.PublishedAt, publishedAt)
	}

	if err := store.LinkRunsToPublication(ctx, jobKey, deliveryID, pubID); err != nil {
		t.Fatalf("LinkRunsToPublication: %v", err)
	}
	if err := store.LinkRunsToPublication(ctx, jobKey, "", pubID); err != nil {
		t.Fatalf("LinkRunsToPublication empty delivery: %v", err)
	}
	linked, err := store.ListPublicationRuns(ctx, pubID)
	if err != nil {
		t.Fatalf("ListPublicationRuns: %v", err)
	}
	if len(linked) != 2 || linked[0].ID != discoveryID || linked[1].ID != reconcileID {
		t.Fatalf("linked runs = %+v, want discovery then reconcile", linked)
	}
	other, err := store.GetRun(ctx, otherDeliveryID)
	if err != nil {
		t.Fatal(err)
	}
	if other.PublicationID != nil {
		t.Fatalf("run from another delivery was linked to publication %d", *other.PublicationID)
	}

	runs, err := store.ListRuns(ctx, AgentRunFilter{
		Repo:          " " + strings.ToUpper(owner) + " / " + strings.ToUpper(repo) + " ",
		SubjectType:   " PR ",
		SubjectNumber: 123,
		JobKey:        jobKey,
		Status:        " COMPLETED ",
		Phase:         " Discovery ",
	})
	if err != nil {
		t.Fatalf("ListRuns filtered: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != discoveryID {
		t.Fatalf("filtered runs = %+v, want discovery only", runs)
	}
	pubs, err := store.ListPublications(ctx, PublicationFilter{
		Repo:          strings.ToUpper(owner) + "/" + strings.ToUpper(repo),
		SubjectType:   "PR",
		SubjectNumber: 123,
		Verdict:       "CHANGES_REQUESTED",
	})
	if err != nil {
		t.Fatalf("ListPublications filtered: %v", err)
	}
	if len(pubs) != 1 || pubs[0].ID != pubID {
		t.Fatalf("filtered publications = %+v, want publication %d", pubs, pubID)
	}
	if _, err := store.GetRun(ctx, 987654321); !errors.Is(err, ErrAuditNotFound) {
		t.Fatalf("GetRun missing error = %v, want ErrAuditNotFound", err)
	}
	if _, err := store.GetPublication(ctx, 987654321); !errors.Is(err, ErrAuditNotFound) {
		t.Fatalf("GetPublication missing error = %v, want ErrAuditNotFound", err)
	}
}

func TestAuditStoreNormalizesTokensAndHandlesMalformedRepoFilters(t *testing.T) {
	pool := testAdminPool(t)
	store := NewAuditStore(pool)
	ctx := context.Background()
	owner, repo := uniqueProjectParts("audit-normalize")
	cleanupProjectAuditRows(t, pool, owner, repo)

	jobKey := owner + "/" + repo + "/55/head"
	deliveryID := "delivery-normalize-" + repo
	runID, err := store.CreateRun(ctx, AgentRun{
		Owner:         strings.ToUpper(owner),
		Repo:          strings.ToUpper(repo),
		SubjectType:   " PR ",
		SubjectNumber: 55,
		JobKey:        jobKey,
		DeliveryID:    deliveryID,
		JobType:       "review",
		Phase:         " DISCOVERY ",
		Attempt:       -3,
		Runner:        "crush",
		Status:        " RUNNING ",
		StartedAt:     microTime(time.Now().Add(-time.Minute)),
	})
	if err != nil {
		t.Fatalf("CreateRun uppercase tokens: %v", err)
	}
	run, err := store.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun normalized: %v", err)
	}
	if run.SubjectType != "pr" || run.Phase != "discovery" || run.Status != "running" || run.Attempt != 1 {
		t.Fatalf("run tokens were not normalized/defaulted: %+v", run)
	}
	if err := store.AppendMessage(ctx, AgentMessage{RunID: runID, Seq: 1, Turn: 1, Role: " USER ", Content: "hello"}); err != nil {
		t.Fatalf("AppendMessage uppercase role: %v", err)
	}
	messages, err := store.ListRunMessages(ctx, runID)
	if err != nil {
		t.Fatalf("ListRunMessages normalized: %v", err)
	}
	if len(messages) != 1 || messages[0].Role != "user" {
		t.Fatalf("message role was not normalized: %+v", messages)
	}
	if err := store.FinishRun(ctx, runID, AgentRunFinish{Status: " COMPLETED ", FinishedAt: microTime(time.Now())}); err != nil {
		t.Fatalf("FinishRun uppercase status: %v", err)
	}
	run, err = store.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "completed" {
		t.Fatalf("finish status = %q, want completed", run.Status)
	}

	pubID, err := store.CreatePublication(ctx, Publication{
		Owner:         strings.ToUpper(owner),
		Repo:          strings.ToUpper(repo),
		SubjectType:   " PR ",
		SubjectNumber: 55,
		JobKey:        jobKey,
		DeliveryID:    deliveryID,
		JobType:       "review",
		Verdict:       " REQUEST_CHANGES ",
		GitHubKind:    " PR_REVIEW ",
		PublishedAt:   microTime(time.Now()),
	})
	if err != nil {
		t.Fatalf("CreatePublication uppercase tokens: %v", err)
	}
	publication, err := store.GetPublication(ctx, pubID)
	if err != nil {
		t.Fatalf("GetPublication normalized: %v", err)
	}
	if publication.SubjectType != "pr" || publication.Verdict != "request_changes" || publication.GitHubKind != "pr_review" {
		t.Fatalf("publication tokens were not normalized: %+v", publication)
	}

	for _, verdict := range []string{"REQUEST_CHANGES", "request_changes"} {
		pubs, err := store.ListPublications(ctx, PublicationFilter{
			Repo:          " " + strings.ToUpper(owner) + " / " + strings.ToUpper(repo) + " ",
			SubjectType:   "PR",
			SubjectNumber: 55,
			Verdict:       verdict,
		})
		if err != nil {
			t.Fatalf("ListPublications verdict %q: %v", verdict, err)
		}
		if len(pubs) != 1 || pubs[0].ID != pubID {
			t.Fatalf("ListPublications verdict %q = %+v, want publication %d", verdict, pubs, pubID)
		}
	}
	runs, err := store.ListRuns(ctx, AgentRunFilter{
		Repo:          strings.ToUpper(owner) + "/" + strings.ToUpper(repo),
		SubjectType:   "PR",
		SubjectNumber: 55,
		Status:        "COMPLETED",
		Phase:         "DISCOVERY",
	})
	if err != nil {
		t.Fatalf("ListRuns uppercase filters: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != runID {
		t.Fatalf("ListRuns uppercase filters = %+v, want run %d", runs, runID)
	}

	malformedRepos := []string{
		"missing-slash",
		owner + "/" + repo + "/extra",
		"/" + repo,
		owner + "/",
		" / ",
	}
	for _, malformed := range malformedRepos {
		pubs, err := store.ListPublications(ctx, PublicationFilter{Repo: malformed})
		if err != nil {
			t.Fatalf("ListPublications malformed repo %q returned error: %v", malformed, err)
		}
		if pubs == nil || len(pubs) != 0 {
			t.Fatalf("ListPublications malformed repo %q = %+v, want empty non-nil slice", malformed, pubs)
		}
		runs, err := store.ListRuns(ctx, AgentRunFilter{Repo: malformed})
		if err != nil {
			t.Fatalf("ListRuns malformed repo %q returned error: %v", malformed, err)
		}
		if runs == nil || len(runs) != 0 {
			t.Fatalf("ListRuns malformed repo %q = %+v, want empty non-nil slice", malformed, runs)
		}
	}
}

func TestAuditStoreIssueLifecycleAndPruneMessages(t *testing.T) {
	pool := testAdminPool(t)
	store := NewAuditStore(pool)
	ctx := context.Background()
	owner, repo := uniqueProjectParts("audit-issue")
	cleanupProjectAuditRows(t, pool, owner, repo)

	jobKey := "respond/" + owner + "/" + repo + "/77/trigger"
	runID, err := store.CreateRun(ctx, AgentRun{
		Owner:         owner,
		Repo:          repo,
		SubjectType:   "issue",
		SubjectNumber: 77,
		SubjectTitle:  "large refactor",
		JobKey:        jobKey,
		DeliveryID:    "delivery-issue-" + repo,
		JobType:       "issue",
		Phase:         "issue",
		Runner:        "crush",
		Status:        "running",
		StartedAt:     microTime(time.Now().Add(-time.Hour)),
	})
	if err != nil {
		t.Fatalf("CreateRun issue: %v", err)
	}
	cutoff := microTime(time.Now())
	oldMessage := AgentMessage{RunID: runID, Seq: 1, Turn: 1, Role: "user", Content: "old", CreatedAt: cutoff.Add(-time.Hour)}
	newMessage := AgentMessage{RunID: runID, Seq: 2, Turn: 1, Role: "assistant", Content: "new", CreatedAt: cutoff.Add(time.Hour)}
	if err := store.AppendMessage(ctx, oldMessage); err != nil {
		t.Fatalf("AppendMessage old: %v", err)
	}
	if err := store.AppendMessage(ctx, newMessage); err != nil {
		t.Fatalf("AppendMessage new: %v", err)
	}
	if err := store.FinishRun(ctx, runID, AgentRunFinish{Status: "completed", Turns: 2, FinishedAt: cutoff}); err != nil {
		t.Fatalf("FinishRun issue: %v", err)
	}
	issueRun, err := store.GetRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetRun issue: %v", err)
	}
	if issueRun.Attempt != 1 {
		t.Fatalf("zero-value attempt was stored as %d, want default 1", issueRun.Attempt)
	}

	pubID, err := store.CreatePublication(ctx, Publication{
		Owner:         owner,
		Repo:          repo,
		SubjectType:   "issue",
		SubjectNumber: 77,
		SubjectTitle:  "large refactor",
		JobKey:        jobKey,
		DeliveryID:    "delivery-issue-" + repo,
		JobType:       "issue",
		TriggerKind:   "issue",
		TriggerAuthor: "octocat",
		Body:          "analysis and created issues",
		CreatedIssues: []PublishedIssue{
			{Number: 101, URL: "https://github.com/example/issues/101", Title: "part one"},
			{Number: 102, URL: "https://github.com/example/issues/102", Title: "part two"},
		},
		GitHubKind:  "issue_comment",
		GitHubID:    881,
		GitHubURL:   "https://github.com/example/issues/77#issuecomment-881",
		PublishedAt: cutoff,
	})
	if err != nil {
		t.Fatalf("CreatePublication issue: %v", err)
	}
	publication, err := store.GetPublication(ctx, pubID)
	if err != nil {
		t.Fatalf("GetPublication issue: %v", err)
	}
	if publication.EvidenceComplete != nil {
		t.Fatalf("issue evidence_complete = %v, want NULL", *publication.EvidenceComplete)
	}
	if len(publication.CreatedIssues) != 2 || publication.CreatedIssues[1].Number != 102 {
		t.Fatalf("created issues did not round-trip: %+v", publication.CreatedIssues)
	}
	if err := store.LinkRunsToPublication(ctx, jobKey, "delivery-issue-"+repo, pubID); err != nil {
		t.Fatalf("LinkRunsToPublication issue: %v", err)
	}

	deleted, err := store.PruneMessagesOlderThan(ctx, cutoff)
	if err != nil {
		t.Fatalf("PruneMessagesOlderThan: %v", err)
	}
	if deleted < 1 {
		t.Fatalf("PruneMessagesOlderThan deleted %d rows, want at least one", deleted)
	}
	messages, err := store.ListRunMessages(ctx, runID)
	if err != nil {
		t.Fatalf("ListRunMessages after prune: %v", err)
	}
	if len(messages) != 1 || messages[0].Content != "new" {
		t.Fatalf("messages after prune = %+v, want only new", messages)
	}
	if _, err := store.GetRun(ctx, runID); err != nil {
		t.Fatalf("agent run was pruned with messages: %v", err)
	}
	if _, err := store.GetPublication(ctx, pubID); err != nil {
		t.Fatalf("publication was pruned with messages: %v", err)
	}
}
