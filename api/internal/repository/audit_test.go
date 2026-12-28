package repository

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestNoOpAuditStoreIsSafe(t *testing.T) {
	store := NewAuditStore(nil)
	ctx := context.Background()

	if id, err := store.CreateRun(ctx, AgentRun{Owner: "o", Repo: "r"}); err != nil || id != 0 {
		t.Fatalf("CreateRun = (%d, %v), want (0, nil)", id, err)
	}
	if err := store.FinishRun(ctx, 1, AgentRunFinish{Status: "completed"}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	if err := store.AppendMessage(ctx, AgentMessage{RunID: 1, Seq: 1}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if runs, err := store.ListRuns(ctx, AgentRunFilter{}); err != nil || runs != nil {
		t.Fatalf("ListRuns = (%v, %v), want (nil, nil)", runs, err)
	}
	if _, err := store.GetRun(ctx, 1); !errors.Is(err, ErrAuditNotFound) {
		t.Fatalf("GetRun error = %v, want ErrAuditNotFound", err)
	}
	if msgs, err := store.ListRunMessages(ctx, 1); err != nil || msgs != nil {
		t.Fatalf("ListRunMessages = (%v, %v), want (nil, nil)", msgs, err)
	}
	if id, err := store.CreatePublication(ctx, Publication{Owner: "o", Repo: "r"}); err != nil || id != 0 {
		t.Fatalf("CreatePublication = (%d, %v), want (0, nil)", id, err)
	}
	if err := store.LinkRunsToPublication(ctx, "job", "delivery", 1); err != nil {
		t.Fatalf("LinkRunsToPublication: %v", err)
	}
	if pubs, err := store.ListPublications(ctx, PublicationFilter{}); err != nil || pubs != nil {
		t.Fatalf("ListPublications = (%v, %v), want (nil, nil)", pubs, err)
	}
	if _, err := store.GetPublication(ctx, 1); !errors.Is(err, ErrAuditNotFound) {
		t.Fatalf("GetPublication error = %v, want ErrAuditNotFound", err)
	}
	if runs, err := store.ListPublicationRuns(ctx, 1); err != nil || runs != nil {
		t.Fatalf("ListPublicationRuns = (%v, %v), want (nil, nil)", runs, err)
	}
	if n, err := store.PruneMessagesOlderThan(ctx, time.Now()); err != nil || n != 0 {
		t.Fatalf("PruneMessagesOlderThan = (%d, %v), want (0, nil)", n, err)
	}
}

func TestAuditNormalizationHelpers(t *testing.T) {
	owner, repo, err := validateProjectIdentity("  OWNER ", " RePo\t")
	if err != nil {
		t.Fatal(err)
	}
	if owner != "owner" || repo != "repo" {
		t.Fatalf("validateProjectIdentity = %q/%q, want owner/repo", owner, repo)
	}
	if _, _, err := validateProjectIdentity(" ", "repo"); !errors.Is(err, ErrInvalidProject) {
		t.Fatalf("empty owner error = %v, want ErrInvalidProject", err)
	}
	if got := normalizeRepoSlug("  OWNER / RePo  "); got != "owner/repo" {
		t.Fatalf("normalizeRepoSlug = %q, want owner/repo", got)
	}
	owner, repo, valid := splitRepoFilter("  OWNER / RePo  ")
	if !valid || owner != "owner" || repo != "repo" {
		t.Fatalf("splitRepoFilter valid = (%q, %q, %v), want owner/repo/true", owner, repo, valid)
	}
	for _, malformed := range []string{"missing-slash", "owner/repo/extra", "/repo", "owner/", " / "} {
		if _, _, valid := splitRepoFilter(malformed); valid {
			t.Fatalf("splitRepoFilter(%q) was accepted", malformed)
		}
	}
	if got := normalizeFilterToken(" Completed "); got != "completed" {
		t.Fatalf("normalizeFilterToken = %q", got)
	}
	if got := boundedLimit(0); got != 50 {
		t.Fatalf("boundedLimit(0) = %d, want 50", got)
	}
	if got := boundedLimit(500); got != 200 {
		t.Fatalf("boundedLimit(500) = %d, want 200", got)
	}
	if got := boundedOffset(-2); got != 0 {
		t.Fatalf("boundedOffset(-2) = %d, want 0", got)
	}
}

func TestAuditJSONMarshalingUsesStableSnakeCaseShape(t *testing.T) {
	lastActivity := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	project := Project{
		ID:                 7,
		Owner:              "owner",
		Repo:               "repo",
		Enabled:            true,
		PRReviewEnabled:    true,
		IssueReviewEnabled: false,
		InstallationID:     42,
		DefaultBranch:      "main",
		CloneStatus:        "ready",
		ModelOverride:      "provider/model",
		Settings:           map[string]any{"mention_router": "agent"},
		AddedBy:            "admin@example.com",
		LastActivityAt:     &lastActivity,
		CreatedAt:          lastActivity,
		UpdatedAt:          lastActivity,
	}
	assertJSONKeys(t, project, []string{
		"id", "owner", "repo", "enabled", "pr_review_enabled", "issue_review_enabled",
		"installation_id", "default_branch", "clone_status", "clone_error", "model_override",
		"settings", "added_by", "last_activity_at", "created_at", "updated_at",
	})

	evidence := true
	projectID := int64(7)
	publication := Publication{
		ID:               9,
		ProjectID:        &projectID,
		Owner:            "owner",
		Repo:             "repo",
		SubjectType:      "pr",
		SubjectNumber:    12,
		JobKey:           "owner/repo/12/head",
		JobType:          "review",
		Verdict:          "changes_requested",
		EvidenceComplete: &evidence,
		Findings:         []PublishedFinding{{Path: "go.mod", Line: 3, Severity: "high", Body: "pin this dependency"}},
		FindingsCount:    1,
		BlockingCount:    1,
		CreatedIssues:    []PublishedIssue{{Number: 44, URL: "https://example.invalid/issues/44", Title: "follow up"}},
		GitHubKind:       "pr_review",
		GitHubID:         99,
		GitHubURL:        "https://example.invalid/review/99",
		PublishedAt:      lastActivity,
	}
	assertJSONKeys(t, publication, []string{
		"id", "project_id", "owner", "repo", "subject_type", "subject_number", "subject_title",
		"head_sha", "base_sha", "job_key", "delivery_id", "job_type", "trigger_kind", "trigger_author",
		"verdict", "evidence_complete", "recheck_state", "body", "findings", "findings_count",
		"blocking_count", "created_issues", "github_kind", "github_id", "github_url", "published_at",
	})

	finished := lastActivity.Add(time.Minute)
	run := AgentRun{
		ID:               11,
		ProjectID:        &projectID,
		Owner:            "owner",
		Repo:             "repo",
		SubjectType:      "pr",
		SubjectNumber:    12,
		JobKey:           "owner/repo/12/head",
		JobType:          "review",
		Phase:            "discovery",
		Attempt:          2,
		Runner:           "crush",
		Status:           "completed",
		Turns:            4,
		ToolCalls:        3,
		InputTokens:      100,
		OutputTokens:     20,
		CachedTokens:     5,
		CacheWriteTokens: 6,
		DurationMS:       1234,
		StartedAt:        lastActivity,
		FinishedAt:       &finished,
	}
	assertJSONKeys(t, run, []string{
		"id", "project_id", "owner", "repo", "subject_type", "subject_number", "subject_title",
		"head_sha", "base_sha", "job_key", "delivery_id", "trigger_kind", "trigger_author", "job_type",
		"phase", "attempt", "runner", "provider", "requested_model", "resolved_model", "status", "error",
		"turns", "tool_calls", "repaired", "input_tokens", "output_tokens", "cached_tokens",
		"cache_write_tokens", "duration_ms", "started_at", "finished_at",
	})

	message := AgentMessage{
		ID:           13,
		RunID:        11,
		Seq:          2,
		Turn:         1,
		Role:         "tool",
		Content:      "result",
		ContentBytes: 6,
		ToolCalls:    json.RawMessage(`[{"name":"read_file"}]`),
		ToolCallID:   "call-1",
		ToolName:     "read_file",
		ToolArgs:     json.RawMessage(`{"path":"go.mod"}`),
		InputTokens:  10,
		OutputTokens: 2,
		CachedTokens: 1,
		LatencyMS:    8,
		StopReason:   "tool_use",
		CreatedAt:    lastActivity,
	}
	assertJSONKeys(t, message, []string{
		"id", "run_id", "seq", "turn", "role", "content", "content_bytes", "truncated", "tool_calls",
		"tool_call_id", "tool_name", "tool_args", "tool_error", "input_tokens", "output_tokens",
		"cached_tokens", "latency_ms", "stop_reason", "created_at",
	})
}

func assertJSONKeys(t *testing.T, value any, keys []string) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatalf("unmarshal %T json: %v", value, err)
	}
	for _, key := range keys {
		if _, ok := obj[key]; !ok {
			t.Errorf("%T json missing key %q: %s", value, key, data)
		}
	}
}
