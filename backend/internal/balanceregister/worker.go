// Package balanceregister maintains the administrator's persistent customer balance checklist.
package balanceregister

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

type Store struct{ db *sql.DB }

func New(db *sql.DB) *Store { return &Store{db: db} }

const bucketWidth = 5 * time.Minute

var beijing = time.FixedZone("Asia/Shanghai", 8*60*60)

func midnight(t time.Time) time.Time {
	d := t.In(beijing)
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, beijing)
}

// Run serializes work across all replicas via the singleton cursor in Refresh.
// Each batch and its cursor commit together; stopping a canary never loses work.
func (s *Store) Run(ctx context.Context) {
	for ctx.Err() == nil {
		batchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		backlog, err := s.Refresh(batchCtx, time.Now())
		cancel()
		delay := 30 * time.Second
		if err != nil && ctx.Err() == nil {
			slog.Warn("balance register refresh failed", "err", err)
		} else if backlog {
			delay = time.Second
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// Refresh snapshots completed five-minute intervals; the window end in the API is exclusive.
func (s *Store) Refresh(ctx context.Context, now time.Time) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var through, repair, lastRepair sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT through_at,repair_from,repaired_at FROM admin_balance_register_cursor
		WHERE singleton FOR UPDATE SKIP LOCKED`).Scan(&through, &repair, &lastRepair)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	end := now.Truncate(bucketWidth)
	start := midnight(now).AddDate(0, 0, -2)
	from := through.Time
	if from.Before(start) {
		from = start
	}
	until := from.Add(time.Hour)
	if until.After(end) {
		until = end
	}
	if from.Before(until) {
		// A record can commit after its usage timestamp. Recompute the previous
		// completed bucket on normal ticks as well as repairing older ranges.
		readFrom := from
		if until.Equal(end) && until.Sub(from) <= bucketWidth && from.Add(-bucketWidth).After(start) {
			readFrom = from.Add(-bucketWidth)
		}
		if err = s.rebuild(ctx, tx, readFrom, until); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE admin_balance_register_cursor SET through_at=$1 WHERE singleton`, until); err != nil {
			return false, err
		}
		return until.Before(end), tx.Commit()
	}
	// Revisit recent history to pick up delayed inserts, transactions committed out of ID order
	// and corrected usage. One bounded slice per interval keeps the gateway write path independent.
	if !lastRepair.Valid || now.Sub(lastRepair.Time) >= 15*time.Minute {
		from = repair.Time
		if from.Before(start) || !from.Before(end) {
			from = start
		}
		until = from.Add(time.Hour)
		if until.After(end) {
			until = end
		}
		if from.Before(until) {
			if err = s.rebuild(ctx, tx, from, until); err != nil {
				return false, err
			}
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM admin_balance_spend_5m WHERE bucket<$1`, start); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE admin_balance_register_cursor SET repair_from=$1,repaired_at=$2 WHERE singleton`, until, now); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	return false, nil
}

func (s *Store) rebuild(ctx context.Context, tx *sql.Tx, from, until time.Time) error {
	// This job can catch up asynchronously. Do not compete with customer queries
	// for parallel workers or wait behind table DDL on the hot usage path.
	if _, err := tx.ExecContext(ctx, `SET LOCAL max_parallel_workers_per_gather=0; SET LOCAL jit=off; SET LOCAL lock_timeout='2s'`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM admin_balance_spend_5m WHERE bucket >= $1 AND bucket < $2`, from, until); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO admin_balance_spend_5m(bucket,user_id,spend)
		SELECT date_bin('5 minutes',created_at,timestamptz '2000-01-01 00:00Z'), user_id,sum(actual_cost)
		FROM usage_logs WHERE created_at >= $1 AND created_at < $2 AND billing_type=0 AND actual_cost>0
		GROUP BY 1,2`, from, until); err != nil {
		return err
	}
	// Only the Beijing calendar days touched by this slice can newly cross the threshold.
	// ON CONFLICT DO NOTHING also preserves manual entries and removal tombstones.
	_, err := tx.ExecContext(ctx, `WITH hits AS (
		SELECT user_id, (bucket AT TIME ZONE 'Asia/Shanghai')::date AS day, sum(spend) AS amount
		FROM admin_balance_spend_5m WHERE bucket >= $1 AND bucket < $2
		GROUP BY 1,2 HAVING sum(spend)>=300
	) INSERT INTO admin_balance_register(user_id,source,qualified_day,qualified_spend)
	SELECT DISTINCT ON (h.user_id) h.user_id,'auto',h.day,h.amount
	FROM hits h JOIN users u ON u.id=h.user_id
	WHERE u.deleted_at IS NULL AND u.role='user'
	ORDER BY h.user_id,h.day ON CONFLICT(user_id) DO NOTHING`, midnight(from), midnight(until.Add(-time.Nanosecond)).AddDate(0, 0, 1))
	return err
}
