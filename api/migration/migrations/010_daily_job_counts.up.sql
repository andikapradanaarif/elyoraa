-- Repeat job starts for one repo day overwrite the same job_records row
-- (same job_key), so counting rows undercounts spend. This monotonic
-- counter increments on every start regardless of key reuse.
CREATE TABLE IF NOT EXISTS daily_job_counts (
    repo_day TEXT PRIMARY KEY,
    count INT NOT NULL
);
