CREATE TABLE review_attempts (
    id BIGSERIAL PRIMARY KEY,
    repo TEXT NOT NULL,
    pr_number INT NOT NULL,
    payload JSONB NOT NULL
);
CREATE INDEX review_attempts_repo ON review_attempts(repo, id DESC);
CREATE INDEX review_attempts_pr ON review_attempts(repo, pr_number, id DESC);

CREATE TABLE issue_operations (
    operation_key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
