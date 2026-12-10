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

	"github.com/Wei-Shaw/sub2api/internal/service"
)

const (
	ccmaxRetention          = 36 * time.Hour
	ccmaxPageSize           = 50
	ccmaxPageOverlap        = 10
	ccmaxPageDelay          = 450 * time.Millisecond
	ccmaxSyncTimeout        = 20 * time.Minute
	ccmaxSyncInterval       = 90 * time.Second
	ccmaxLeaseID      int64 = 0x43434d4158545243
)

type ccmaxIndex struct{ db *sql.DB }

func ProvideUsageHandler(usage *service.UsageService, keys *service.APIKeyService, ops *service.OpsService, settings *service.SettingService, channel *service.ChannelService, db *sql.DB) *UsageHandler {
	h := NewUsageHandler(usage, keys, ops, settings, channel)
	h.traceIndex = &ccmaxIndex{db: db}
	return h
}

// All processes may run the ticker, but only the session holding the DB advisory
// lock may read from the source. That holds during rolling overlaps too.
func (h *UsageHandler) StartCCMAXTrace() func() {
	if h.traceIndex == nil || h.settingService == nil || os.Getenv("CCMAX_TRACE_ORIGIN") == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			h.pollCCMAX(ctx)
			timer := time.NewTimer(ccmaxSyncInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return cancel
}

func (h *UsageHandler) pollCCMAX(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, ccmaxSyncTimeout)
	defer cancel()
	cfg, err := h.settingService.GetCCMAXTraceSettings(ctx)
	if err != nil || !cfg.Enabled {
		return
	}
	if err = h.traceIndex.sync(ctx); err != nil && parent.Err() == nil {
		// Never log upstream addresses, tokens, response bodies, IDs or raw errors.
		log.Print("CCMAX trace sync failed; previously indexed records retained")
	}
}

func (idx *ccmaxIndex) sync(ctx context.Context) error {
	conn, e := idx.db.Conn(ctx)
	if e != nil {
		return e
	}
	defer conn.Close()
	discard := func() { _ = conn.Raw(func(any) error { return driver.ErrBadConn }) }
	var locked bool
	if e = conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", ccmaxLeaseID).Scan(&locked); e != nil {
		discard()
		return e
	}
	if !locked {
		return nil
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var released bool
		if err := conn.QueryRowContext(cleanup, "SELECT pg_advisory_unlock($1)", ccmaxLeaseID).Scan(&released); err != nil || !released {
			discard()
		}
	}()

	if _, e = conn.ExecContext(ctx, `INSERT INTO ccmax_trace_snapshot(id,started_at) VALUES (1,now()) ON CONFLICT(id) DO UPDATE SET started_at=EXCLUDED.started_at`); e != nil {
		return e
	}
	e = syncCCMAXSource(ctx, conn)
	if e != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(cleanup, `UPDATE ccmax_trace_snapshot SET failed_at=now() WHERE id=1`)
		return e
	}
	_, e = conn.ExecContext(ctx, `UPDATE ccmax_trace_snapshot SET synced_at=now() WHERE id=1`)
	return e
}

func syncCCMAXSource(ctx context.Context, conn *sql.Conn) error {
	source, e := newTraceSource()
	if e != nil {
		return e
	}
	var login struct {
		Customer json.RawMessage `json:"customer"`
	}
	cred, _ := json.Marshal(map[string]string{"username": source.user, "password": source.password})
	if source.call(ctx, "POST", "login", bytes.NewReader(cred), &login) != nil || len(login.Customer) == 0 {
		return errTraceSource
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = source.call(ctx, "POST", "logout", nil, &struct{}{})
	}()
	var pool tracePayload
	if e = source.call(ctx, "GET", "pool", nil, &pool); e != nil || pool.Error != "" || pool.Accounts == nil {
		return errTraceSource
	}
	for i := range pool.Accounts {
		switch pool.Accounts[i].Status {
		case "active", "off", "paused", "failed":
		default:
			pool.Accounts[i].Status = "unknown"
		}
	}
	accountData, e := json.Marshal(pool.Accounts)
	if e != nil {
		return e
	}
	if _, e = conn.ExecContext(ctx, `UPDATE ccmax_trace_snapshot SET accounts=$1::jsonb WHERE id=1`, string(accountData)); e != nil {
		return e
	}

	now := time.Now()
	err := walkCCMAXPages(ctx, ccmaxPageDelay, func(ctx context.Context, offset int) (tracePayload, error) {
		var page tracePayload
		e := source.call(ctx, "GET", fmt.Sprintf("recent?limit=%d&offset=%d", ccmaxPageSize, offset), nil, &page)
		if page.Error != "" || page.Results == nil {
			e = errTraceSource
		}
		return page, e
	}, func(ctx context.Context, records []traceRecord) error {
		clean := make([]traceRecord, 0, len(records))
		for _, r := range records {
			at := traceTime(r.At)
			r.ID, r.Model = source.clean(r.ID), source.clean(r.Model)
			if r.ID == "" || at.Before(now.Add(-ccmaxRetention)) || at.After(now.Add(5*time.Minute)) {
				continue
			}
			r.At = at.Format(time.RFC3339Nano)
			clean = append(clean, r)
		}
		return storeCCMAXRecords(ctx, conn, clean)
	})
	if err != nil {
		return err
	}

	// Bounded cleanup transactions keep hot gateway activity independent.
	for {
		n, err := conn.ExecContext(ctx, `DELETE FROM ccmax_trace_records WHERE ctid IN
      (SELECT ctid FROM ccmax_trace_records WHERE req_at < $1 ORDER BY req_at LIMIT 5000)`, time.Now().Add(-ccmaxRetention))
		if err != nil {
			return err
		}
		if deleted, err := n.RowsAffected(); err != nil || deleted < 5000 {
			return err
		}
	}
}

// The overlap reduces gaps when concurrent writes move offsets. Pending rows at
// the newest end are refreshed in the next pass. No cap based on an initial
// total is used: has_more and the returned page length are authoritative.
func walkCCMAXPages(ctx context.Context, delay time.Duration, fetch func(context.Context, int) (tracePayload, error), store func(context.Context, []traceRecord) error) error {
	for offset := 0; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, e := fetch(ctx, offset)
		if e != nil {
			return e
		}
		if page.More && len(page.Results) == 0 {
			return errors.New("trace source reported more without progress")
		}
		if e = store(ctx, page.Results); e != nil {
			return e
		}
		if !page.More {
			return nil
		}
		// Always advance even if the upstream changes its maximum page size.
		offset += max(1, len(page.Results)-ccmaxPageOverlap)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func storeCCMAXRecords(ctx context.Context, conn *sql.Conn, rows []traceRecord) error {
	if len(rows) == 0 {
		return nil
	}
	j, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `INSERT INTO ccmax_trace_records(request_id,account_no,req_at,model,input_tokens,output_tokens,cache_read,cache_write)
 SELECT DISTINCT ON (request_id,account_no,req_time) request_id,account_no,req_time,model,input,output,cache_read,cache_create
 FROM jsonb_to_recordset($1::jsonb) AS r(request_id text,account_no bigint,req_time timestamptz,model text,input bigint,output bigint,cache_read bigint,cache_create bigint)
 ORDER BY request_id,account_no,req_time
 ON CONFLICT(request_id,account_no,req_at) DO UPDATE
 SET model=EXCLUDED.model,input_tokens=EXCLUDED.input_tokens,output_tokens=EXCLUDED.output_tokens,
     cache_read=EXCLUDED.cache_read,cache_write=EXCLUDED.cache_write
 WHERE (ccmax_trace_records.model,ccmax_trace_records.input_tokens,ccmax_trace_records.output_tokens,ccmax_trace_records.cache_read,ccmax_trace_records.cache_write)
 IS DISTINCT FROM (EXCLUDED.model,EXCLUDED.input_tokens,EXCLUDED.output_tokens,EXCLUDED.cache_read,EXCLUDED.cache_write)`, string(j))
	return err
}
