-- The old table records independent group requests. Keep their history and
-- rollback readers separate from snapshots derived from per-account samples.
CREATE TABLE IF NOT EXISTS channel_monitor_account_group_results (
    group_id BIGINT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    model TEXT NOT NULL,
    checked_at TIMESTAMPTZ NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('green','yellow','red')),
    latency_ms INTEGER NOT NULL DEFAULT 0,
    detail TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (group_id, model, checked_at)
);
CREATE INDEX IF NOT EXISTS idx_channel_monitor_account_group_time
    ON channel_monitor_account_group_results (checked_at);
