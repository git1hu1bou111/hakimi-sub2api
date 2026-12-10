package handler

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"
)

const (
	ccmaxLiveInterval    = 5 * time.Second
	ccmaxLiveStale       = 20 * time.Second
	ccmaxReplayWindow    = 30 * time.Second
	ccmaxPoolInterval    = time.Minute
	ccmaxHistoryInterval = 5 * time.Minute
	ccmaxCallTimeout     = 5 * time.Second
)

type ccmaxTask struct {
	kind   string
	offset int64
	rows   int
}

// One elected worker serializes ALL source traffic. The head poll preempts
// catch-up and history after every page, not after an entire historical sweep.
type ccmaxLivePlan struct {
	nextHead, nextPool, nextHistory, nextCleanup time.Time
	nextCatchup                                  time.Time
	watermark, floor                             time.Time
	catchup, history                             int64
	turn                                         int
}

func (p *ccmaxLivePlan) task(now time.Time) ccmaxTask {
	if !now.Before(p.nextHead) {
		return ccmaxTask{kind: "head"}
	}
	if !now.Before(p.nextPool) {
		return ccmaxTask{kind: "pool"}
	}
	if !now.Before(p.nextCleanup) {
		return ccmaxTask{kind: "cleanup"}
	}
	if p.catchup > 0 && !now.Before(p.nextCatchup) && (p.turn%4 != 3 || now.Before(p.nextHistory)) {
		p.turn++
		return ccmaxTask{kind: "catchup", offset: p.catchup}
	}
	if !now.Before(p.nextHistory) {
		p.turn++
		return ccmaxTask{kind: "history", offset: p.history}
	}
	return ccmaxTask{}
}

func (p *ccmaxLivePlan) deferTask(t ccmaxTask, now time.Time) {
	switch t.kind {
	case "history":
		p.nextHistory = now.Add(30 * time.Second)
	case "catchup":
		p.nextCatchup = now.Add(10 * time.Second)
	case "pool":
		p.nextPool = now.Add(30 * time.Second)
	}
}

func ccmaxNewest(rows []traceRecord) time.Time {
	var newest time.Time
	for _, r := range rows {
		if at := traceTime(r.At); at.After(newest) {
			newest = at
		}
	}
	return newest
}

func taskRowCount(t ccmaxTask, p tracePayload) int {
	if t.rows > 0 {
		return t.rows
	}
	return len(p.Results)
}

func (p *ccmaxLivePlan) accept(t ccmaxTask, page tracePayload, now time.Time) {
	count := taskRowCount(t, page)
	step := int64(max(1, count-ccmaxPageOverlap))
	newest := ccmaxNewest(page.Results)
	switch t.kind {
	case "head":
		p.nextHead = now.Add(ccmaxLiveInterval)
		if p.catchup == 0 && page.More {
			p.floor = p.watermark.Add(-ccmaxReplayWindow)
			if p.watermark.IsZero() {
				p.floor = now.Add(-2 * time.Minute)
			}
			p.catchup = step
		}
		if newest.After(p.watermark) {
			p.watermark = newest
		}
	case "catchup":
		if !page.More || (!newest.IsZero() && !newest.After(p.floor)) {
			p.catchup = 0
		} else {
			p.catchup += step
		}
	case "history":
		if !page.More {
			p.history = 0
			p.nextHistory = now.Add(ccmaxHistoryInterval)
		} else {
			p.history += step
		}
	case "pool":
		p.nextPool = now.Add(ccmaxPoolInterval)
	case "cleanup":
		p.nextCleanup = now.Add(time.Minute)
	}
}

func ccmaxWait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (h *UsageHandler) StartCCMAXTrace() func() {
	if h.traceIndex == nil || h.settingService == nil || os.Getenv("CCMAX_TRACE_ORIGIN") == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for ctx.Err() == nil {
			check, stop := context.WithTimeout(ctx, ccmaxCallTimeout)
			cfg, err := h.settingService.GetCCMAXTraceSettings(check)
			stop()
			if err == nil && cfg.Enabled {
				err = h.traceIndex.runLiveLease(ctx, func(c context.Context) (bool, error) {
					v, e := h.settingService.GetCCMAXTraceSettings(c)
					return v.Enabled, e
				})
			}
			if err != nil && ctx.Err() == nil {
				log.Print("CCMAX live sync paused; retrying without discarding indexed records")
			}
			if ccmaxWait(ctx, ccmaxLiveInterval) != nil {
				return
			}
		}
	}()
	return cancel
}

// Keep the same lease as legacy workers, across head polls AND idle intervals.
// Closing the dedicated connection releases the session lock on any error.
func (idx *ccmaxIndex) runLiveLease(ctx context.Context, enabled func(context.Context) (bool, error)) error {
	acquire, cancel := context.WithTimeout(ctx, ccmaxCallTimeout)
	conn, err := idx.db.Conn(acquire)
	if err != nil {
		cancel()
		return err
	}
	defer conn.Close()
	defer conn.Raw(func(any) error { return driver.ErrBadConn })
	var locked bool
	err = conn.QueryRowContext(acquire, "SELECT pg_try_advisory_lock($1)", ccmaxLeaseID).Scan(&locked)
	if err == nil && locked {
		_, err = conn.ExecContext(acquire, "SET application_name='ccmax-trace-realtime'")
	}
	cancel()
	if err != nil || !locked {
		return err
	}
	source, err := newTraceSource()
	if err != nil {
		return err
	}
	return idx.runLive(ctx, conn, source, enabled)
}

type ccmaxLiveSource struct {
	source   *traceSource
	lastCall time.Time
	loggedIn bool
}

func (s *ccmaxLiveSource) call(ctx context.Context, method, path string, body []byte, out any) error {
	if err := ccmaxWait(ctx, time.Until(s.lastCall.Add(ccmaxPageDelay))); err != nil {
		return err
	}
	s.lastCall = time.Now()
	call, cancel := context.WithTimeout(ctx, ccmaxCallTimeout)
	defer cancel()
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	// A typed nil io.Reader is not a nil interface; keep GET bodies truly absent.
	if reader == nil {
		return s.source.call(call, method, path, nil, out)
	}
	return s.source.call(call, method, path, reader, out)
}

func (s *ccmaxLiveSource) login(ctx context.Context) error {
	if s.loggedIn {
		return nil
	}
	cred, _ := json.Marshal(map[string]string{"username": s.source.user, "password": s.source.password})
	var login struct {
		Customer json.RawMessage `json:"customer"`
	}
	if err := s.call(ctx, "POST", "login", cred, &login); err != nil || len(login.Customer) == 0 || string(login.Customer) == "null" {
		return errTraceSource
	}
	s.loggedIn = true
	return nil
}

func ccmaxCleanRows(s *traceSource, rows []traceRecord, now time.Time) []traceRecord {
	clean := make([]traceRecord, 0, len(rows))
	for _, r := range rows {
		at := traceTime(r.At)
		r.ID, r.Model = s.clean(r.ID), s.clean(r.Model)
		if r.ID == "" || at.Before(now.Add(-ccmaxRetention)) || at.After(now.Add(5*time.Minute)) {
			continue
		}
		r.At = at.UTC().Format(time.RFC3339Nano)
		clean = append(clean, r)
	}
	return clean
}

func (idx *ccmaxIndex) runLive(ctx context.Context, conn *sql.Conn, source *traceSource, enabled func(context.Context) (bool, error)) error {
	setup, cancel := context.WithTimeout(ctx, ccmaxCallTimeout)
	_, err := conn.ExecContext(setup, `INSERT INTO ccmax_trace_snapshot(id) VALUES(1) ON CONFLICT DO NOTHING;
 INSERT INTO ccmax_trace_sync_state(id) VALUES(1) ON CONFLICT DO NOTHING`)
	plan := ccmaxLivePlan{}
	var watermark sql.NullTime
	if err == nil {
		err = conn.QueryRowContext(setup, `SELECT history_offset,
 COALESCE(latest_record_at,(SELECT max(req_at) FROM ccmax_trace_records)) FROM ccmax_trace_sync_state WHERE id=1`).Scan(&plan.history, &watermark)
	}
	cancel()
	if err != nil {
		return err
	}
	plan.watermark = watermark.Time
	client := ccmaxLiveSource{source: source}
	defer func() {
		if client.loggedIn {
			c, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			_ = client.call(c, "POST", "logout", nil, &struct{}{})
		}
	}()
	nextSettings := time.Time{}
	backoff := ccmaxLiveInterval
	for ctx.Err() == nil {
		now := time.Now()
		if !now.Before(nextSettings) {
			c, stop := context.WithTimeout(ctx, ccmaxCallTimeout)
			on, e := enabled(c)
			stop()
			if e != nil || !on {
				return e
			}
			nextSettings = now.Add(ccmaxLiveInterval)
		}
		task := plan.task(now)
		if task.kind == "" {
			if e := ccmaxWait(ctx, 100*time.Millisecond); e != nil {
				return e
			}
			continue
		}
		if task.kind == "cleanup" {
			c, stop := context.WithTimeout(ctx, ccmaxCallTimeout)
			_, e := conn.ExecContext(c, `DELETE FROM ccmax_trace_records WHERE ctid IN
 (SELECT ctid FROM ccmax_trace_records WHERE req_at<$1 ORDER BY req_at LIMIT 5000)`, now.Add(-ccmaxRetention))
			stop()
			if e != nil {
				return e
			}
			plan.accept(task, tracePayload{}, time.Now())
			continue
		}
		var page tracePayload
		e := client.login(ctx)
		if e == nil {
			path := "pool"
			if task.kind != "pool" {
				path = fmt.Sprintf("recent?limit=%d&offset=%d", ccmaxPageSize, task.offset)
			}
			e = client.call(ctx, "GET", path, nil, &page)
			if e == nil && (page.Error != "" || (task.kind == "pool" && page.Accounts == nil) || (task.kind != "pool" && (page.Results == nil || page.More && len(page.Results) == 0))) {
				e = errTraceSource
			}
		}
		if e != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			client.loggedIn = false
			c, stop := context.WithTimeout(ctx, ccmaxCallTimeout)
			field := "latest_failed_at"
			if task.kind != "head" {
				field = "history_failed_at"
			}
			var dbErr error
			if task.kind != "pool" {
				_, dbErr = conn.ExecContext(c, "UPDATE ccmax_trace_sync_state SET "+field+"=now() WHERE id=1")
			}
			stop()
			if dbErr != nil {
				return dbErr
			}
			// No raw source errors, response bodies, URL, account or credentials in logs.
			log.Print("CCMAX source temporarily unavailable; live sync backing off")
			if task.kind == "head" {
				if e = ccmaxWait(ctx, backoff); e != nil {
					return e
				}
				backoff = min(backoff*2, time.Minute)
			} else {
				// A slow historical page must never suspend the head poll.
				plan.deferTask(task, time.Now())
			}
			continue
		}
		backoff = ccmaxLiveInterval
		c, stop := context.WithTimeout(ctx, ccmaxCallTimeout)
		if task.kind == "pool" {
			for i := range page.Accounts {
				page.Accounts[i] = sanitizeTraceAccount(page.Accounts[i])
			}
			b, marshalErr := json.Marshal(page.Accounts)
			e = marshalErr
			if e == nil {
				_, e = conn.ExecContext(c, `UPDATE ccmax_trace_snapshot SET accounts=$1::jsonb WHERE id=1`, string(b))
			}
			if e == nil {
				_, e = conn.ExecContext(c, `UPDATE ccmax_trace_sync_state SET accounts_synced_at=now() WHERE id=1`)
			}
		} else {
			task.rows = len(page.Results)
			page.Results = ccmaxCleanRows(source, page.Results, time.Now())
			// Malformed pages must not drive cursor advancement or claim freshness.
			if page.More && len(page.Results) == 0 {
				e = errors.New("empty sanitized continuation")
			} else {
				e = storeCCMAXRecords(c, conn, page.Results)
			}
			if e == nil && task.kind == "head" {
				var newest any
				if v := ccmaxNewest(page.Results); !v.IsZero() {
					newest = v
				}
				_, e = conn.ExecContext(c, `UPDATE ccmax_trace_sync_state SET latest_polled_at=now(),
 latest_record_at=GREATEST(latest_record_at,$1::timestamptz) WHERE id=1`, newest)
			}
		}
		if e != nil {
			stop()
			return e
		}
		plan.accept(task, page, time.Now())
		if task.kind == "history" {
			_, e = conn.ExecContext(c, `UPDATE ccmax_trace_sync_state SET history_offset=$1,
 history_started_at=CASE WHEN $2=0 THEN now() ELSE history_started_at END,
 history_synced_at=CASE WHEN $3 THEN now() ELSE history_synced_at END,history_failed_at=NULL WHERE id=1`, plan.history, task.offset, !page.More)
			if e == nil && !page.More {
				_, e = conn.ExecContext(c, `UPDATE ccmax_trace_snapshot SET synced_at=now() WHERE id=1`)
			}
		}
		stop()
		if e != nil {
			return e
		}
	}
	return ctx.Err()
}
