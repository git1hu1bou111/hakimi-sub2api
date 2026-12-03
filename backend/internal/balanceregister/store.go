package balanceregister

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrConflict = errors.New("balance register entry has changed")

type Row struct {
	UserID         int64       `json:"user_id"`
	Username       string      `json:"username"`
	Email          string      `json:"email"`
	Balance        float64     `json:"balance"`
	Source         string      `json:"source"`
	RegisteredAt   time.Time   `json:"registered_at"`
	QualifiedDay   *string     `json:"qualified_day"`
	QualifiedSpend *float64    `json:"qualified_spend"`
	DailySpend     []float64   `json:"daily_spend"`
	Spend3d        json.Number `json:"spend_3d"`
	Spend24h       float64     `json:"spend_24h"`
	HoursRemaining *float64    `json:"hours_remaining"`
	LastUsedAt     *time.Time  `json:"last_used_at"`
	CheckedAt      *time.Time  `json:"checked_at"`
	CheckedToday   bool        `json:"checked_today"`
}
type Summary struct {
	All     int `json:"all"`
	Low     int `json:"low"`
	Checked int `json:"checked"`
}
type List struct {
	Items     []Row       `json:"items"`
	Total     int         `json:"total"`
	Page      int         `json:"page"`
	PageSize  int         `json:"page_size"`
	Summary   Summary     `json:"summary"`
	Dates     []string    `json:"dates"`
	AsOf      *time.Time  `json:"as_of"`
	Syncing   bool        `json:"syncing"`
	Threshold json.Number `json:"threshold"`
}

const listSQL = `
WITH clock AS (
 -- A rolling upgrade can leave the old five-minute worker running briefly.
 -- Only publish complete half-hour snapshots, even while that worker advances the shared cursor.
 SELECT date_bin('30 minutes',through_at,timestamptz '2000-01-01 00:00Z') AS cutoff,threshold FROM admin_balance_register_cursor WHERE singleton
), m AS (
 SELECT s.user_id, sum(spend) AS spend3d,
   coalesce(sum(spend) FILTER(WHERE bucket<$2),0) AS day0,
   coalesce(sum(spend) FILTER(WHERE bucket>=$2 AND bucket<$3),0) AS day1,
   coalesce(sum(spend) FILTER(WHERE bucket>=$3),0) AS day2,
   coalesce(sum(spend) FILTER(WHERE bucket>=clock.cutoff-interval '24 hours'),0) AS spend24
 FROM admin_balance_spend_5m s JOIN admin_balance_register enrolled ON enrolled.user_id=s.user_id AND enrolled.removed_at IS NULL CROSS JOIN clock
 WHERE bucket >= $1 AND bucket < $4 AND bucket < clock.cutoff GROUP BY s.user_id
), rows AS MATERIALIZED (
 SELECT u.id AS user_id,u.username,u.email,u.balance,r.source,r.registered_at,
 r.qualified_day::text,r.qualified_spend,r.checked_at,coalesce(r.checked_at >= $3 AND r.checked_at < $4,false) AS checked_today,
 json_build_array(coalesce(m.day0,0),coalesce(m.day1,0),coalesce(m.day2,0)) AS daily_spend,
 coalesce(m.spend3d,0) AS spend_3d,coalesce(m.spend24,0) AS spend_24h, greatest(u.balance,0)*24/nullif(m.spend24,0) AS hours_remaining
 FROM admin_balance_register r JOIN users u ON u.id=r.user_id
 LEFT JOIN m ON m.user_id=r.user_id WHERE r.removed_at IS NULL AND u.deleted_at IS NULL AND u.role='user'
), filtered AS MATERIALIZED (
 SELECT * FROM rows WHERE ($5='all' OR ($5='low' AND hours_remaining<=24) OR ($5='checked' AND checked_today))
 AND ($6='' OR user_id::text=$6 OR strpos(lower(username),lower($6))>0 OR strpos(lower(email),lower($6))>0)
), paged AS (
 SELECT * FROM filtered ORDER BY hours_remaining NULLS LAST,user_id LIMIT $7 OFFSET $8
)
SELECT (SELECT cutoff FROM clock),(SELECT threshold::text FROM clock), (SELECT count(*) FROM rows),(SELECT count(*) FROM rows WHERE hours_remaining<=24),
 (SELECT count(*) FROM rows WHERE checked_today),(SELECT count(*) FROM filtered),
 coalesce((SELECT json_agg(p ORDER BY hours_remaining NULLS LAST,user_id) FROM (
  SELECT paged.*,(SELECT created_at FROM usage_logs l WHERE l.user_id=paged.user_id ORDER BY created_at DESC LIMIT 1) AS last_used_at
  FROM paged) p),'[]'::json)`

func (s *Store) List(ctx context.Context, now time.Time, filter, search string, page, size int) (List, error) {
	today := midnight(now)
	d0 := today.AddDate(0, 0, -2)
	d1 := today.AddDate(0, 0, -1)
	out := List{Page: page, PageSize: size, Dates: []string{d0.Format(time.DateOnly), d1.Format(time.DateOnly), today.Format(time.DateOnly)}}
	var raw []byte
	if err := s.db.QueryRowContext(ctx, listSQL, d0, d1, today, today.AddDate(0, 0, 1), filter, strings.TrimSpace(search), size, (int64(page)-1)*int64(size)).Scan(&out.AsOf, &out.Threshold, &out.Summary.All, &out.Summary.Low, &out.Summary.Checked, &out.Total, &raw); err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out.Items); err != nil {
		return out, fmt.Errorf("decode balance register: %w", err)
	}
	out.Syncing = out.AsOf == nil || out.AsOf.Before(now.Truncate(refreshInterval))
	return out, nil
}

type Candidate struct {
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
	Email    string `json:"email"`
	State    string `json:"state"`
}

func (s *Store) Candidates(ctx context.Context, search string) ([]Candidate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT u.id,u.username,u.email,
	 CASE WHEN r.removed_at IS NOT NULL THEN 'removed' WHEN r.user_id IS NULL THEN 'available' ELSE 'registered' END
	 FROM users u LEFT JOIN admin_balance_register r ON u.id=r.user_id
	 WHERE u.deleted_at IS NULL AND u.role='user' AND
	 (($1='' AND (r.user_id IS NULL OR r.removed_at IS NOT NULL)) OR
	 ($1<>'' AND (u.id::text=$1 OR strpos(lower(u.username),lower($1))>0 OR strpos(lower(u.email),lower($1))>0)))
	 ORDER BY (u.id::text=$1 OR lower(u.email)=lower($1) OR lower(u.username)=lower($1)) DESC,u.id DESC LIMIT 20`, strings.TrimSpace(search))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Candidate{}
	for rows.Next() {
		var r Candidate
		if err = rows.Scan(&r.UserID, &r.Username, &r.Email, &r.State); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) Register(ctx context.Context, id, actor int64) error {
	// The conflict clause leaves an existing active entry's source and checks intact.
	// If an auto-discovery raced this request, both orders produce exactly one entry.
	var found bool
	err := s.db.QueryRowContext(ctx, `WITH target AS MATERIALIZED
	(SELECT id FROM users WHERE id=$1 AND role='user' AND deleted_at IS NULL),
	added AS (INSERT INTO admin_balance_register(user_id,source,registered_by)
	 SELECT id,'manual',$2 FROM target ON CONFLICT(user_id) DO UPDATE SET
	 source='manual', registered_at=clock_timestamp(),registered_by=EXCLUDED.registered_by,
	 qualified_day=NULL,qualified_spend=NULL,checked_at=NULL,checked_by=NULL,previous_checked_at=NULL,previous_checked_by=NULL,removed_at=NULL,removed_by=NULL
	 WHERE admin_balance_register.removed_at IS NOT NULL)
	SELECT EXISTS(SELECT 1 FROM target)`, id, actor).Scan(&found)
	if err == nil && !found {
		return sql.ErrNoRows
	}
	return err
}
func (s *Store) Remove(ctx context.Context, id, actor int64) (time.Time, error) {
	var stamp time.Time
	err := s.db.QueryRowContext(ctx, `UPDATE admin_balance_register SET removed_at=coalesce(removed_at,clock_timestamp()),
	removed_by=CASE WHEN removed_at IS NULL THEN $2 ELSE removed_by END WHERE user_id=$1 RETURNING removed_at`, id, actor).Scan(&stamp)
	return stamp, err
}
func (s *Store) Restore(ctx context.Context, id, actor int64, removedAt time.Time) error {
	r, err := s.db.ExecContext(ctx, `UPDATE admin_balance_register SET removed_at=NULL,removed_by=NULL
	WHERE user_id=$1 AND removed_by=$2 AND removed_at=$3`, id, actor, removedAt)
	return changed(r, err, ErrConflict)
}
func (s *Store) Check(ctx context.Context, id, actor int64, checked bool, now time.Time) error {
	// Keep the previous inspection across today's one-level undo. Duplicate requests for
	// the same action leave both timestamps and their original administrators intact.
	today := midnight(now)
	r, err := s.db.ExecContext(ctx, `UPDATE admin_balance_register SET
	 previous_checked_at=CASE WHEN $3 AND (checked_at IS NULL OR checked_at<$4) THEN checked_at
	                          WHEN NOT $3 AND checked_at >= $4 THEN NULL ELSE previous_checked_at END,
	 previous_checked_by=CASE WHEN $3 AND (checked_at IS NULL OR checked_at<$4) THEN checked_by
	                          WHEN NOT $3 AND checked_at >= $4 THEN NULL ELSE previous_checked_by END,
	 checked_at=CASE WHEN $3 AND (checked_at IS NULL OR checked_at<$4) THEN $5
	                 WHEN NOT $3 AND checked_at >= $4 THEN previous_checked_at ELSE checked_at END,
	 checked_by=CASE WHEN $3 AND (checked_at IS NULL OR checked_at<$4) THEN $2
	                 WHEN NOT $3 AND checked_at >= $4 THEN previous_checked_by ELSE checked_by END
	 WHERE user_id=$1 AND removed_at IS NULL`, id, actor, checked, today, now)
	return changed(r, err, sql.ErrNoRows)
}
func changed(r sql.Result, err, missing error) error {
	if err != nil {
		return err
	}
	count, err := r.RowsAffected()
	if err == nil && count == 0 {
		return missing
	}
	return err
}
