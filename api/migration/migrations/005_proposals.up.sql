CREATE TABLE split_proposals (pr_key TEXT PRIMARY KEY, payload JSONB NOT NULL);
CREATE INDEX review_attempts_model ON review_attempts ((coalesce(payload->>'model','')),id DESC);
CREATE INDEX review_attempts_repo_model ON review_attempts (repo,(coalesce(payload->>'model','')),id DESC);
CREATE INDEX job_records_pr_updated ON job_records (owner,repo,pr_number,updated_at DESC);
