CREATE TABLE IF NOT EXISTS channel_monitor_account_fingerprints (
    account_id BIGINT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    model TEXT NOT NULL,
    checked_at TIMESTAMPTZ NOT NULL,
    started_at TIMESTAMPTZ NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('green','yellow','red')),
    latency_ms INTEGER NOT NULL DEFAULT 0,
    detail TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (account_id, model, checked_at)
);
CREATE INDEX IF NOT EXISTS idx_account_fingerprint_time
    ON channel_monitor_account_fingerprints (checked_at);

CREATE UNIQUE INDEX IF NOT EXISTS idx_account_fingerprint_round
    ON channel_monitor_account_fingerprints (account_id, started_at DESC, model);

CREATE TABLE IF NOT EXISTS channel_monitor_group_fingerprints (
    group_id BIGINT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    model TEXT NOT NULL,
    checked_at TIMESTAMPTZ NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('green','yellow','red')),
    latency_ms INTEGER NOT NULL DEFAULT 0,
    detail TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (group_id, model, checked_at)
);
CREATE INDEX IF NOT EXISTS idx_group_fingerprint_time
    ON channel_monitor_group_fingerprints (checked_at);

ALTER TABLE channel_monitor_v2_config ADD COLUMN IF NOT EXISTS fingerprint_models TEXT[];
