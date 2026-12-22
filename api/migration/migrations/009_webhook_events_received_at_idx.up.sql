-- Admin activity queries and the daily retention prune both filter/sort by
-- received_at; without an index they full-scan the payload table.
CREATE INDEX IF NOT EXISTS webhook_events_received_at_idx ON webhook_events (received_at DESC);
