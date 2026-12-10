-- Separate live freshness from historical sweep progress. Additive and rollback-compatible.
CREATE TABLE IF NOT EXISTS ccmax_trace_sync_state (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    latest_polled_at TIMESTAMPTZ,
    latest_record_at TIMESTAMPTZ,
    latest_failed_at TIMESTAMPTZ,
    history_offset BIGINT NOT NULL DEFAULT 0 CHECK (history_offset >= 0),
    history_started_at TIMESTAMPTZ,
    history_synced_at TIMESTAMPTZ,
    history_failed_at TIMESTAMPTZ,
    accounts_synced_at TIMESTAMPTZ
);
