CREATE INDEX IF NOT EXISTS review_attempts_effective_model ON review_attempts ((coalesce(nullif(payload->>'resolved_model',''), payload->>'model', '')), id DESC);
CREATE INDEX IF NOT EXISTS review_attempts_repo_effective_model ON review_attempts (repo, (coalesce(nullif(payload->>'resolved_model',''), payload->>'model', '')), id DESC);
