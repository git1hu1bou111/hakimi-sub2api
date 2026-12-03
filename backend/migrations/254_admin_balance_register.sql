-- No gateway triggers. The balance-register worker backfills indexed usage ranges after startup.
CREATE TABLE IF NOT EXISTS admin_balance_register (
    user_id bigint PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    source text NOT NULL CHECK (source IN ('auto','manual')),
    registered_at timestamptz NOT NULL DEFAULT now(),
    registered_by bigint,
    qualified_day date,
    qualified_spend numeric,
    checked_at timestamptz,
    checked_by bigint,
    previous_checked_at timestamptz,
    previous_checked_by bigint,
    removed_at timestamptz,
    removed_by bigint,
    CHECK ((source='auto' AND qualified_day IS NOT NULL AND qualified_spend IS NOT NULL AND qualified_spend >= 300)
        OR (source='manual' AND qualified_day IS NULL AND qualified_spend IS NULL))
);
CREATE TABLE IF NOT EXISTS admin_balance_spend_5m (
    bucket timestamptz NOT NULL,
    user_id bigint NOT NULL,
    spend numeric NOT NULL,
    PRIMARY KEY(bucket,user_id)
);
CREATE INDEX IF NOT EXISTS admin_balance_spend_5m_by_user ON admin_balance_spend_5m (user_id,bucket) INCLUDE (spend);
CREATE TABLE IF NOT EXISTS admin_balance_register_cursor (
    singleton boolean PRIMARY KEY CHECK(singleton),
    through_at timestamptz,
    repair_from timestamptz,
    repaired_at timestamptz
);
INSERT INTO admin_balance_register_cursor(singleton) VALUES(true) ON CONFLICT DO NOTHING;
