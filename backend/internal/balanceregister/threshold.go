package balanceregister

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var ErrInvalidThreshold = errors.New("expected a USD threshold from 0.01 to 1000000000 with at most two decimal places")

var thresholdFormat = regexp.MustCompile(`^[0-9]{1,10}(\.[0-9]{1,2})?$`)

func validThreshold(amount string) bool {
	if !thresholdFormat.MatchString(amount) {
		return false
	}
	whole, fraction, _ := strings.Cut(amount, ".")
	cents, err := strconv.ParseInt(whole+(fraction + "00")[:2], 10, 64)
	return err == nil && cents > 0 && cents <= 100000000000
}

func (s *Store) SetThreshold(ctx context.Context, amount string) error {
	return s.setThreshold(ctx, amount, time.Now())
}

func (s *Store) setThreshold(ctx context.Context, amount string, now time.Time) error {
	amount = strings.TrimSpace(amount)
	if !validThreshold(amount) {
		return ErrInvalidThreshold
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var reduced, unchanged bool
	var through sql.NullTime
	// Also waits for any legacy refresh to commit its buckets before re-evaluating.
	if err = tx.QueryRowContext(ctx, `SELECT threshold>$1::numeric,threshold=$1::numeric,through_at
        FROM admin_balance_register_cursor WHERE singleton FOR UPDATE`, amount).Scan(&reduced, &unchanged, &through); err != nil {
		return err
	}
	if unchanged {
		return nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE admin_balance_register_cursor SET threshold=$1 WHERE singleton`, amount); err != nil {
		return err
	}
	if reduced && through.Valid {
		since := midnight(now).AddDate(0, 0, -2)
		// Use the same exclusive published half-hour cutoff as the list, including
		// while an old worker briefly advances the shared cursor every five minutes.
		until := through.Time.Truncate(refreshInterval)
		if until.After(now) {
			until = now.Truncate(refreshInterval)
		}
		if _, err = tx.ExecContext(ctx, `SELECT admin_balance_register_qualify($1,$2,$3::numeric)`, since, until, amount); err != nil {
			return err
		}
	}
	return tx.Commit()
}
