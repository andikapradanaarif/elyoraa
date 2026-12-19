CREATE TABLE mention_hits (
    bucket text NOT NULL,
    hit_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX mention_hits_bucket_time ON mention_hits (bucket, hit_at);
CREATE INDEX mention_hits_time ON mention_hits (hit_at);
