package handler

import (
	"context"
	"testing"
	"time"
)

func TestCCMAXAccountSamplingTimeIsSeparateFromRecordPoll(t *testing.T) {
	db := ccmaxLiveFixture(t)
	sampled := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	if _, e := db.Exec(`INSERT INTO ccmax_trace_snapshot(id,accounts) VALUES(1,'[{"no":842,"status":"active","platform":"anthropic","plan":"Claude Ultra 20x"}]')`); e != nil {
		t.Fatal(e)
	}
	if _, e := db.Exec(`INSERT INTO ccmax_trace_sync_state(id,accounts_synced_at,latest_polled_at) VALUES(1,$1,now())`, sampled); e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback()
	rows, status, e := traceSnapshot(ctx, tx, time.Now())
	if e != nil || len(rows) != 1 || status.AccountsSyncedAt == nil || !status.AccountsSyncedAt.Equal(sampled) {
		t.Fatal(rows, status, e)
	}
	if status.LatestPolledAt == nil || !status.LatestPolledAt.After(*status.AccountsSyncedAt) {
		t.Fatal("account sampling must not use the request polling timestamp")
	}
}
