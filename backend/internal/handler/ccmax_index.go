package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
