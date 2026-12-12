-- Immutable launch membership. Never invent memberships for legacy windows.
CREATE TABLE IF NOT EXISTS channel_monitor_fingerprint_members (
    group_id BIGINT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    model TEXT NOT NULL,
    window_start TIMESTAMPTZ NOT NULL,
    member_ids BIGINT[] NOT NULL,
    PRIMARY KEY (group_id, model, window_start)
);
CREATE INDEX IF NOT EXISTS idx_fingerprint_members_time
    ON channel_monitor_fingerprint_members (window_start);

-- NULL counts identify legacy observations. No rewrite of existing history.
ALTER TABLE channel_monitor_group_fingerprints
    ADD COLUMN IF NOT EXISTS expected INTEGER,
    ADD COLUMN IF NOT EXISTS passed INTEGER,
    ADD COLUMN IF NOT EXISTS failed INTEGER,
    ADD COLUMN IF NOT EXISTS unavailable INTEGER;
