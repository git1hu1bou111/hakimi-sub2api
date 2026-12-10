package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

type ccmaxSyncStatus struct {
	SyncedAt         *time.Time `json:"synced_at"`
	State            string     `json:"state"`
	Realtime         bool       `json:"realtime"`
	LatestPolledAt   *time.Time `json:"latest_polled_at,omitempty"`
	LatestRecordAt   *time.Time `json:"latest_record_at,omitempty"`
	AccountsSyncedAt *time.Time `json:"accounts_synced_at,omitempty"`
	HistorySyncedAt  *time.Time `json:"history_synced_at,omitempty"`
	HistoryState     string     `json:"history_state,omitempty"`
	HistoryOffset    int64      `json:"history_offset,omitempty"`
}

func traceSnapshot(ctx context.Context, tx *sql.Tx, now time.Time) ([]traceAccount, ccmaxSyncStatus, error) {
	var accounts []byte
	var started, synced, failed sql.NullTime
	var liveID sql.NullInt64
	var polled, newest, liveFailed, historyStarted, historySynced, historyFailed sql.NullTime
	var accountsSynced sql.NullTime
	var historyOffset sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT s.accounts, s.started_at, s.synced_at, s.failed_at, l.id,
 l.latest_polled_at,l.latest_record_at,l.latest_failed_at,l.history_started_at,l.history_synced_at,l.history_failed_at,l.history_offset,l.accounts_synced_at
 FROM ccmax_trace_snapshot s LEFT JOIN ccmax_trace_sync_state l ON l.id=s.id WHERE s.id=1`).
		Scan(&accounts, &started, &synced, &failed, &liveID, &polled, &newest, &liveFailed, &historyStarted, &historySynced, &historyFailed, &historyOffset, &accountsSynced)
	status := ccmaxSyncStatus{State: "pending"}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status, nil
	}
	if err != nil {
		return nil, status, err
	}
	if synced.Valid {
		status.SyncedAt = &synced.Time
		status.State = "ready"
	}
	if failed.Valid && failed.Time.After(synced.Time) {
		status.State = "stale"
	}
	if started.Valid && started.Time.After(synced.Time) && started.Time.After(failed.Time) {
		if now.Sub(started.Time) <= ccmaxSyncTimeout+ccmaxSyncInterval {
			status.State = "syncing"
		} else {
			status.State = "stale"
		}
	}
	if status.State == "ready" && now.Sub(synced.Time) > ccmaxSyncTimeout+2*ccmaxSyncInterval {
		status.State = "stale"
	}
	if liveID.Valid {
		if accountsSynced.Valid {
			status.AccountsSyncedAt = &accountsSynced.Time
		}
		status.Realtime = true
		status.State = ccmaxFreshness(now, polled, liveFailed)
		if polled.Valid {
			status.LatestPolledAt = &polled.Time
		}
		if newest.Valid {
			status.LatestRecordAt = &newest.Time
		}
		if historySynced.Valid {
			status.HistorySyncedAt = &historySynced.Time
		}
		status.HistoryOffset = historyOffset.Int64
		status.HistoryState = "pending"
		if historySynced.Valid {
			status.HistoryState = "ready"
		}
		if historyStarted.Valid && historyStarted.Time.After(historySynced.Time) {
			status.HistoryState = "syncing"
		}
		if historyFailed.Valid && historyFailed.Time.After(historySynced.Time) && historyFailed.Time.After(historyStarted.Time) {
			status.HistoryState = "stale"
		}
	}
	var rows []traceAccount
	err = json.Unmarshal(accounts, &rows)
	return rows, status, err
}

// A quiet upstream is not a failed sync: freshness tracks successful polling,
// not the age of the newest request. Historical backfill never makes live data stale.
func ccmaxFreshness(now time.Time, polled, failed sql.NullTime) string {
	if !polled.Valid {
		if failed.Valid {
			return "stale"
		}
		return "pending"
	}
	if now.Sub(polled.Time) > ccmaxLiveStale || failed.Valid && failed.Time.After(polled.Time) {
		return "stale"
	}
	return "ready"
}

type traceSQL struct {
	parts []string
	args  []any
}

func (q *traceSQL) bind(v any) string {
	q.args = append(q.args, v)
	return "$" + strconv.Itoa(len(q.args))
}
func (q *traceSQL) where(expression string, v any) { q.parts = append(q.parts, expression+q.bind(v)) }
func (q *traceSQL) sql() string                    { return strings.Join(q.parts, " AND ") }

func traceWhere(now time.Time, mode string, admin bool, user int64, f traceFilters) traceSQL {
	q := traceSQL{}
	window := ccmaxRetention
	if mode == "recent" {
		window = 2 * time.Hour
	}
	q.where("r.req_at >= ", now.Add(-window))
	if !admin {
		// Only an upstream ID recorded by the gateway can prove local ownership.
		// EXISTS avoids multiplying results when multiple local records refer to it.
		owner, cutoff := q.bind(user), q.bind(now.Add(-ccmaxRetention-time.Hour))
		q.parts = append(q.parts, `EXISTS (SELECT 1 FROM usage_logs u WHERE
 u.upstream_request_id=r.request_id AND u.upstream_request_id IS NOT NULL AND u.user_id=`+owner+` AND u.created_at>=`+cutoff+`)`)
	}
	if f.id != "" {
		q.where("r.request_id = ", f.id)
	}
	if f.model != "" {
		q.parts = append(q.parts, "strpos(lower(r.model), "+q.bind(f.model)+") > 0")
	}
	if !f.exact.IsZero() {
		t := f.exact.Truncate(time.Second)
		q.where("r.req_at >= ", t)
		q.where("r.req_at < ", t.Add(time.Second))
	}
	if !f.start.IsZero() {
		q.where("r.req_at >= ", f.start.Truncate(time.Second))
	}
	if !f.end.IsZero() {
		q.where("r.req_at < ", f.end.Truncate(time.Second).Add(time.Second))
	}
	for _, v := range []struct {
		expr  string
		value *int64
	}{
		{"r.input_tokens = ", f.input}, {"r.output_tokens = ", f.output},
		{"r.cache_read >= ", f.readMin}, {"r.cache_read <= ", f.readMax},
		{"r.cache_write >= ", f.writeMin}, {"r.cache_write <= ", f.writeMax},
	} {
		if v.value != nil {
			q.where(v.expr, *v.value)
		}
	}
	return q
}

type ccmaxPage struct {
	Items any             `json:"items"`
	Total int             `json:"total"`
	Sync  ccmaxSyncStatus `json:"sync"`
}

func (idx *ccmaxIndex) query(ctx context.Context, mode string, admin bool, user int64, filters traceFilters, page, size int, status, account string) (ccmaxPage, error) {
	var result ccmaxPage
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, e := idx.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if e != nil {
		return result, e
	}
	defer tx.Rollback()
	now := time.Now()
	pool, sync, e := traceSnapshot(ctx, tx, now)
	if e != nil {
		return result, e
	}
	result.Sync = sync
	if mode == "accounts" {
		owned := map[int64]bool{}
		if !admin && len(pool) > 0 {
			// Ignore records unrelated to the requested account IDs when using the text filter.
			q := traceWhere(now, mode, false, user, traceFilters{})
			rows, e := tx.QueryContext(ctx, `SELECT DISTINCT r.account_no FROM ccmax_trace_records r WHERE `+q.sql(), q.args...)
			if e != nil {
				return result, e
			}
			defer rows.Close()
			for rows.Next() {
				var id int64
				if e = rows.Scan(&id); e != nil {
					return result, e
				}
				owned[id] = true
			}
			if e = rows.Err(); e != nil {
				return result, e
			}
		}
		filtered := []traceAccount{}
		for _, a := range pool {
			a = sanitizeTraceAccount(a)
			if (!admin && !owned[a.No]) || (status != "" && status != a.Status) {
				continue
			}
			if account != "" && !strings.Contains(strconv.FormatInt(a.No, 10), strings.TrimPrefix(account, "#")) {
				continue
			}
			filtered = append(filtered, a)
		}
		sortTraceAccounts(filtered)
		result.Items, result.Total = tracePage(filtered, page, size), len(filtered)
		return result, tx.Commit()
	}
	q := traceWhere(now, mode, admin, user, filters)
	where := q.sql()
	if e = tx.QueryRowContext(ctx, `SELECT count(*) FROM ccmax_trace_records r WHERE `+where, q.args...).Scan(&result.Total); e != nil {
		return result, e
	}
	items := []traceRecord{}
	offset := (page - 1) * size
	if offset < result.Total {
		limit, skip := q.bind(size), q.bind(offset)
		rows, e := tx.QueryContext(ctx, fmt.Sprintf(`SELECT r.request_id,r.account_no,r.model,r.req_at,r.input_tokens,
  r.output_tokens,r.cache_read,r.cache_write FROM ccmax_trace_records r WHERE %s
  ORDER BY r.req_at DESC,r.request_id,r.account_no LIMIT %s OFFSET %s`, where, limit, skip), q.args...)
		if e != nil {
			return result, e
		}
		defer rows.Close()
		for rows.Next() {
			var r traceRecord
			var at time.Time
			if e = rows.Scan(&r.ID, &r.Account, &r.Model, &at, &r.Input, &r.Output, &r.Read, &r.Write); e != nil {
				return result, e
			}
			r.At = at.UTC().Format(time.RFC3339Nano)
			items = append(items, r)
		}
		if e = rows.Err(); e != nil {
			return result, e
		}
	}
	result.Items = items
	return result, tx.Commit()
}

func sortTraceAccounts(accounts []traceAccount) {
	rank := map[string]int{"active": 0, "paused": 1, "off": 2, "failed": 3, "unknown": 4}
	slices.SortStableFunc(accounts, func(a, b traceAccount) int {
		if delta := rank[a.Status] - rank[b.Status]; delta != 0 {
			return delta
		}
		if a.No > b.No {
			return -1
		}
		if a.No < b.No {
			return 1
		}
		return 0
	})
}
