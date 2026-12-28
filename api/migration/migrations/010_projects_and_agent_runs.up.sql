CREATE TABLE projects (
    id BIGSERIAL PRIMARY KEY,
    owner TEXT NOT NULL CHECK (owner = lower(owner) AND owner <> ''),
    repo TEXT NOT NULL CHECK (repo = lower(repo) AND repo <> ''),
    enabled BOOLEAN NOT NULL DEFAULT true,
    pr_review_enabled BOOLEAN NOT NULL DEFAULT true,
    issue_review_enabled BOOLEAN NOT NULL DEFAULT true,
    installation_id BIGINT NOT NULL DEFAULT 0,
    default_branch TEXT NOT NULL DEFAULT '',
    clone_status TEXT NOT NULL DEFAULT 'pending' CHECK (clone_status IN ('pending', 'cloning', 'ready', 'failed')),
    clone_error TEXT NOT NULL DEFAULT '',
    model_override TEXT NOT NULL DEFAULT '',
    settings JSONB NOT NULL DEFAULT '{}'::jsonb,
    added_by TEXT NOT NULL DEFAULT '',
    last_activity_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (owner, repo)
);
CREATE INDEX projects_enabled_idx ON projects (enabled, updated_at DESC);

CREATE TABLE publications (
    id BIGSERIAL PRIMARY KEY,
    project_id BIGINT REFERENCES projects(id) ON DELETE SET NULL,
    owner TEXT NOT NULL,
    repo TEXT NOT NULL,
    subject_type TEXT NOT NULL CHECK (subject_type IN ('pr', 'issue')),
    subject_number INT NOT NULL,
    subject_title TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    base_sha TEXT NOT NULL DEFAULT '',
    job_key TEXT NOT NULL,
    delivery_id TEXT NOT NULL DEFAULT '',
    job_type TEXT NOT NULL,
    trigger_kind TEXT NOT NULL DEFAULT '',
    trigger_author TEXT NOT NULL DEFAULT '',
    verdict TEXT NOT NULL DEFAULT '',
    evidence_complete BOOLEAN,
    recheck_state TEXT NOT NULL DEFAULT '',
    body TEXT NOT NULL DEFAULT '',
    findings JSONB,
    findings_count INT NOT NULL DEFAULT 0,
    blocking_count INT NOT NULL DEFAULT 0,
    created_issues JSONB,
    github_kind TEXT NOT NULL CHECK (github_kind IN ('pr_review', 'issue_comment', 'review_comment')),
    github_id BIGINT NOT NULL DEFAULT 0,
    github_url TEXT NOT NULL DEFAULT '',
    published_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX publications_project_published ON publications (project_id, published_at DESC) WHERE project_id IS NOT NULL;
CREATE INDEX publications_repo_published ON publications (owner, repo, published_at DESC);
CREATE INDEX publications_subject_published ON publications (owner, repo, subject_type, subject_number, published_at DESC);
CREATE INDEX publications_job_key ON publications (job_key, published_at DESC);
CREATE INDEX publications_published ON publications (published_at DESC);

CREATE TABLE agent_runs (
    id BIGSERIAL PRIMARY KEY,
    project_id BIGINT REFERENCES projects(id) ON DELETE SET NULL,
    publication_id BIGINT REFERENCES publications(id) ON DELETE SET NULL,
    owner TEXT NOT NULL,
    repo TEXT NOT NULL,
    subject_type TEXT NOT NULL CHECK (subject_type IN ('pr', 'issue')),
    subject_number INT NOT NULL,
    subject_title TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    base_sha TEXT NOT NULL DEFAULT '',
    job_key TEXT NOT NULL,
    delivery_id TEXT NOT NULL DEFAULT '',
    trigger_kind TEXT NOT NULL DEFAULT '',
    trigger_author TEXT NOT NULL DEFAULT '',
    job_type TEXT NOT NULL,
    phase TEXT NOT NULL,
    attempt INT NOT NULL DEFAULT 1,
    runner TEXT NOT NULL,
    provider TEXT NOT NULL DEFAULT '',
    requested_model TEXT NOT NULL DEFAULT '',
    resolved_model TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK (status IN ('running', 'completed', 'failed', 'cancelled', 'timeout')),
    error TEXT NOT NULL DEFAULT '',
    turns INT NOT NULL DEFAULT 0,
    tool_calls INT NOT NULL DEFAULT 0,
    repaired BOOLEAN NOT NULL DEFAULT false,
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    cached_tokens BIGINT NOT NULL DEFAULT 0,
    cache_write_tokens BIGINT NOT NULL DEFAULT 0,
    duration_ms BIGINT NOT NULL DEFAULT 0,
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at TIMESTAMPTZ
);
CREATE INDEX agent_runs_project_started ON agent_runs (project_id, started_at DESC) WHERE project_id IS NOT NULL;
CREATE INDEX agent_runs_publication ON agent_runs (publication_id, started_at ASC) WHERE publication_id IS NOT NULL;
CREATE INDEX agent_runs_repo_started ON agent_runs (owner, repo, started_at DESC);
CREATE INDEX agent_runs_subject_started ON agent_runs (owner, repo, subject_type, subject_number, started_at DESC);
CREATE INDEX agent_runs_job_key ON agent_runs (job_key, started_at DESC);
CREATE INDEX agent_runs_delivery ON agent_runs (delivery_id) WHERE delivery_id <> '';
CREATE INDEX agent_runs_started ON agent_runs (started_at DESC);
CREATE INDEX agent_runs_running ON agent_runs (started_at DESC) WHERE status = 'running';

CREATE TABLE agent_messages (
    id BIGSERIAL PRIMARY KEY,
    run_id BIGINT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
    seq INT NOT NULL,
    turn INT NOT NULL DEFAULT 0,
    role TEXT NOT NULL CHECK (role IN ('system', 'user', 'assistant', 'tool')),
    content TEXT NOT NULL DEFAULT '',
    content_bytes INT NOT NULL DEFAULT 0,
    truncated BOOLEAN NOT NULL DEFAULT false,
    tool_calls JSONB,
    tool_call_id TEXT NOT NULL DEFAULT '',
    tool_name TEXT NOT NULL DEFAULT '',
    tool_args JSONB,
    tool_error BOOLEAN NOT NULL DEFAULT false,
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    cached_tokens BIGINT NOT NULL DEFAULT 0,
    latency_ms BIGINT NOT NULL DEFAULT 0,
    stop_reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (run_id, seq)
);
CREATE INDEX agent_messages_created ON agent_messages (created_at);
