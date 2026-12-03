-- The existing cursor row also serializes settings changes with all versions of the worker.
ALTER TABLE admin_balance_register_cursor ADD COLUMN IF NOT EXISTS threshold numeric NOT NULL DEFAULT 300
    CHECK (threshold > 0 AND threshold <= 1000000000 AND threshold = trunc(threshold, 2));

ALTER TABLE admin_balance_register ADD COLUMN IF NOT EXISTS qualified_threshold numeric;
UPDATE admin_balance_register SET qualified_threshold=300 WHERE source='auto' AND qualified_threshold IS NULL;
ALTER TABLE admin_balance_register DROP CONSTRAINT IF EXISTS admin_balance_register_check;
ALTER TABLE admin_balance_register ADD CONSTRAINT admin_balance_register_check CHECK (
    (source='auto' AND qualified_day IS NOT NULL AND qualified_threshold IS NOT NULL AND qualified_threshold>0
        AND qualified_spend IS NOT NULL AND qualified_spend>=qualified_threshold)
    OR (source='manual' AND qualified_day IS NULL AND qualified_spend IS NULL AND qualified_threshold IS NULL)
);

-- A draining older instance can still propose candidates at its historical $300 floor.
-- Stamp the actual entry-time threshold and silently skip proposals below today's setting.
CREATE OR REPLACE FUNCTION admin_balance_register_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.source='auto' THEN
        SELECT threshold INTO STRICT NEW.qualified_threshold FROM admin_balance_register_cursor WHERE singleton;
        IF NEW.qualified_spend<NEW.qualified_threshold THEN RETURN NULL; END IF;
    ELSE
        NEW.qualified_threshold := NULL;
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS balance_register_guard ON admin_balance_register;
CREATE TRIGGER balance_register_guard BEFORE INSERT OR UPDATE OF source ON admin_balance_register
    FOR EACH ROW EXECUTE FUNCTION admin_balance_register_guard();

-- Called with the singleton cursor locked. Only users not previously registered (or excluded)
-- are candidates. The sum is per Beijing calendar day, even when the interval spans midnight.
CREATE OR REPLACE FUNCTION admin_balance_register_qualify(since_at timestamptz, until_at timestamptz, minimum numeric)
RETURNS void LANGUAGE sql AS $$
    WITH hits AS (
        SELECT b.user_id,(b.bucket AT TIME ZONE 'Asia/Shanghai')::date AS day,sum(b.spend) AS amount
        FROM admin_balance_spend_5m b
        WHERE b.bucket>=since_at AND b.bucket<until_at
          AND NOT EXISTS (SELECT 1 FROM admin_balance_register r WHERE r.user_id=b.user_id)
        GROUP BY 1,2 HAVING sum(b.spend)>=minimum
    )
    INSERT INTO admin_balance_register(user_id,source,qualified_day,qualified_spend)
    SELECT DISTINCT ON (h.user_id) h.user_id,'auto',h.day,h.amount
    FROM hits h JOIN users u ON u.id=h.user_id
    WHERE u.deleted_at IS NULL AND u.role='user'
    ORDER BY h.user_id,h.day ON CONFLICT(user_id) DO NOTHING;
$$;

-- Both old and new workers update their cursor after replacing the affected 5-minute buckets.
-- Admit here so old workers also respect a newly lowered threshold. The current worker has no
-- separate admission scan. Ordinary wallet, usage and balance writes have no triggers here.
CREATE OR REPLACE FUNCTION admin_balance_register_after_refresh() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    first_bucket timestamptz;
    end_bucket timestamptz;
    window_start timestamptz;
BEGIN
    IF NEW.through_at IS NULL THEN RETURN NULL; END IF;
    IF NEW.through_at IS DISTINCT FROM OLD.through_at THEN
        end_bucket := NEW.through_at;
        first_bucket := greatest(OLD.through_at, end_bucket-interval '1 hour');
        -- Steady-state workers overlap their last completed 5-minute bucket on late commits.
        IF end_bucket-OLD.through_at BETWEEN interval '0 seconds' AND interval '30 minutes' THEN
            first_bucket := first_bucket-interval '5 minutes';
        END IF;
    ELSIF NEW.repaired_at IS NOT NULL AND NEW.repaired_at IS DISTINCT FROM OLD.repaired_at THEN
        window_start := date_trunc('day',NEW.repaired_at,'Asia/Shanghai')-interval '48 hours';
        first_bucket := greatest(window_start,OLD.repair_from);
        IF first_bucket>=NEW.through_at THEN first_bucket:=window_start; END IF;
        end_bucket := least(first_bucket+interval '1 hour',NEW.through_at);
    ELSE
        RETURN NULL;
    END IF;
    IF first_bucket<end_bucket THEN
        -- Re-evaluate only the calendar day(s) touched by this at-most-hourly chunk.
        PERFORM admin_balance_register_qualify(
            date_trunc('day',first_bucket,'Asia/Shanghai'),
            least(NEW.through_at,date_trunc('day',end_bucket-interval '1 microsecond','Asia/Shanghai')+interval '24 hours'),
            NEW.threshold
        );
    END IF;
    RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS balance_register_after_refresh ON admin_balance_register_cursor;
CREATE TRIGGER balance_register_after_refresh AFTER UPDATE OF through_at,repaired_at ON admin_balance_register_cursor
    FOR EACH ROW EXECUTE FUNCTION admin_balance_register_after_refresh();
