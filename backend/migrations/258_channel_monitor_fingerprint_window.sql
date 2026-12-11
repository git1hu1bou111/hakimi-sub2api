ALTER TABLE channel_monitor_group_fingerprints ADD COLUMN IF NOT EXISTS window_start TIMESTAMPTZ;

CREATE UNIQUE INDEX IF NOT EXISTS idx_group_fingerprint_window
    ON channel_monitor_group_fingerprints (group_id, model, window_start);
