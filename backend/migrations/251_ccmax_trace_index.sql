-- Local, redacted projection only. No credentials or request bodies are stored.
CREATE TABLE IF NOT EXISTS ccmax_trace_records (
    request_id VARCHAR(160) NOT NULL,
    account_no BIGINT NOT NULL,
    req_at TIMESTAMPTZ NOT NULL,
    model VARCHAR(160) NOT NULL,
    input_tokens BIGINT NOT NULL,
    output_tokens BIGINT NOT NULL,
    cache_read BIGINT NOT NULL,
    cache_write BIGINT NOT NULL,
    PRIMARY KEY (request_id, account_no, req_at)
);

CREATE INDEX IF NOT EXISTS idx_ccmax_trace_records_time
    ON ccmax_trace_records (req_at DESC, request_id, account_no);

CREATE TABLE IF NOT EXISTS ccmax_trace_snapshot (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    accounts JSONB NOT NULL DEFAULT '[]',
    started_at TIMESTAMPTZ,
    synced_at TIMESTAMPTZ,
    failed_at TIMESTAMPTZ
);
