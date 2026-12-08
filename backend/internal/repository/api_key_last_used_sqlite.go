package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// SQLite stores the driver's Go time strings, whose offsets make lexical order
// different from instant order. Compare at nanosecond precision in Go and CAS
// the original strings. PostgreSQL uses its native atomic timestamp CASE update.
func (r *apiKeyRepository) updateLastUsedSQLite(ctx context.Context, id int64, usedAt time.Time) error {
	for attempt := 0; attempt < 3; attempt++ {
		var last, updated sql.NullString
		rows, err := r.sql.QueryContext(ctx, `SELECT CAST(last_used_at AS TEXT), CAST(updated_at AS TEXT) FROM api_keys WHERE id = $1 AND deleted_at IS NULL`, id)
		if err != nil {
			return err
		}
		if !rows.Next() {
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
			return service.ErrAPIKeyNotFound
		}
		err = rows.Scan(&last, &updated)
		rows.Close()
		if err != nil {
			return err
		}
		lastValue, err := sqliteLatestAPIKeyTime(last, usedAt)
		if err != nil {
			return err
		}
		updatedValue, err := sqliteLatestAPIKeyTime(updated, usedAt)
		if err != nil {
			return err
		}
		result, err := r.sql.ExecContext(ctx, `UPDATE api_keys SET last_used_at = $1, updated_at = $2 WHERE id = $3 AND deleted_at IS NULL AND last_used_at IS $4 AND updated_at IS $5`, lastValue, updatedValue, id, last, updated)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if affected > 0 {
			return nil
		}
	}
	return fmt.Errorf("update api key last used: concurrent SQLite metadata changes")
}

func sqliteLatestAPIKeyTime(stored sql.NullString, candidate time.Time) (any, error) {
	if !stored.Valid {
		return candidate, nil
	}
	text := strings.SplitN(stored.String, " m=", 2)[0]
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999 -0700",
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999",
	} {
		if instant, err := time.Parse(layout, text); err == nil {
			if candidate.After(instant) {
				return candidate, nil
			}
			return stored.String, nil // Preserve exact existing bytes, including timezone.
		}
	}
	return nil, fmt.Errorf("update api key last used: unsupported SQLite timestamp")
}
