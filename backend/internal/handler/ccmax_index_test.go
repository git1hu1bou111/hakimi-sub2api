package handler

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

func TestCCMAXWalksPast900AndDedupesOverlappingPages(t *testing.T) {
	const count = 1221
	seen := map[string]int{}
	last := 0
	err := walkCCMAXPages(context.Background(), 0, func(_ context.Context, offset int) (tracePayload, error) {
		last = offset
		upto := min(offset+ccmaxPageSize, count)
		rows := []traceRecord{}
		for i := offset; i < upto; i++ {
			rows = append(rows, traceRecord{ID: fmt.Sprintf("req-%d", i)})
		}
		return tracePayload{Results: rows, More: upto < count, Total: 30}, nil // stale total must not stop paging
	}, func(_ context.Context, rows []traceRecord) error {
		for _, r := range rows {
			seen[r.ID]++
		}
		return nil
	})
	if err != nil || last <= 900 || len(seen) != count || seen["req-40"] != 2 {
		t.Fatalf("last=%d unique=%d err=%v", last, len(seen), err)
	}
}

func TestCCMAXStopsOnNoProgressAndCancellation(t *testing.T) {
	store := func(context.Context, []traceRecord) error { return nil }
	err := walkCCMAXPages(context.Background(), 0, func(context.Context, int) (tracePayload, error) {
		return tracePayload{More: true}, nil
	}, store)
	if err == nil {
		t.Fatal("malformed empty continuation accepted")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := 0
	err = walkCCMAXPages(ctx, time.Hour, func(context.Context, int) (tracePayload, error) {
		n++
		cancel()
		return tracePayload{More: true, Results: []traceRecord{{ID: "r"}}}, nil
	}, store)
	if err != context.Canceled || n != 1 {
		t.Fatalf("calls=%d err=%v", n, err)
	}
}

func TestCCMAXSQLBindsScopeAndFilters(t *testing.T) {
	now := time.Now()
	exact := now.Add(-time.Hour).Truncate(time.Second)
	zero := int64(0)
	model := "%_'; --"
	q := traceWhere(now, "lookup", false, 37, traceFilters{exact: exact, input: &zero, model: model})
	if strings.Contains(q.sql(), model) || !strings.Contains(q.sql(), "u.upstream_request_id=r.request_id") || !strings.Contains(q.sql(), "r.input_tokens = ") {
		t.Fatal(q.sql())
	}
	if len(q.args) != 7 || q.args[1] != int64(37) || q.args[3] != model || q.args[4] != exact || q.args[5] != exact.Add(time.Second) || q.args[6] != zero {
		t.Fatal(q.args)
	}
	admin := traceWhere(now, "recent", true, 37, traceFilters{})
	if len(admin.args) != 1 || admin.args[0] != now.Add(-2*time.Hour) || strings.Contains(admin.sql(), "usage_logs") {
		t.Fatal(admin.sql(), admin.args)
	}
}

func TestCCMAXAccountMetadataAndOrdering(t *testing.T) {
	on := true
	source := traceAccount{
		No: 12, Status: "active", Enabled: &on, Plan: "Pro", Platform: "not-a-provider",
		Type:      "unexpected-login-credential",
		CreatedAt: "2026-12-10 17:44:10", Reset7dAt: "2026-12-17 17:44:10",
		ResetFableAt: "not a date",
	}
	a := sanitizeTraceAccount(source)
	if a.Plan != "Claude Pro" || a.Platform != "anthropic" || a.Type != "" ||
		a.CreatedAt != "2026-12-10T09:44:10Z" || a.Reset7dAt != "2026-12-17T09:44:10Z" ||
		a.ResetFableAt != "" || a.Enabled == nil || !*a.Enabled {
		t.Fatal(a)
	}
	b := sanitizeTraceAccount(traceAccount{Status: "arbitrary", Plan: "unapproved", Platform: "unknown", Type: "oauth"})
	if b.Status != "unknown" || b.Plan != "" || b.Platform != "" || b.Type != "oauth" {
		t.Fatal(b)
	}
	rows := []traceAccount{{No: 99, Status: "failed"}, {No: 3, Status: "active"}, {No: 13, Status: "active"}, {No: 29, Status: "off"}}
	sortTraceAccounts(rows)
	if rows[0].No != 13 || rows[1].No != 3 || rows[2].No != 29 || rows[3].No != 99 {
		t.Fatal(rows)
	}
}

func TestCCMAXPostgresLocalHistoryAndOwnership(t *testing.T) {
	raw := os.Getenv("CCMAX_TEST_DSN")
	if raw == "" {
		t.Skip("CCMAX_TEST_DSN not configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, e := sql.Open("postgres", raw)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	schema := fmt.Sprintf("ccmax_fixture_%d", time.Now().UnixNano())
	if _, e = db.ExecContext(ctx, "CREATE SCHEMA "+schema); e != nil {
		t.Fatal(e)
	}
	defer db.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
	u, e := url.Parse(raw)
	if e != nil {
		t.Fatal(e)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	fixture, e := sql.Open("postgres", u.String())
	if e != nil {
		t.Fatal(e)
	}
	defer fixture.Close()
	migration, e := os.ReadFile(filepath.Join("..", "..", "migrations", "251_ccmax_trace_index.sql"))
	if e != nil {
		t.Fatal(e)
	}
	liveMigration, e := os.ReadFile(filepath.Join("..", "..", "migrations", "252_ccmax_trace_realtime.sql"))
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{string(migration), string(liveMigration),
		`CREATE TABLE usage_logs (user_id bigint, upstream_request_id varchar(128), created_at timestamptz)`,
		`INSERT INTO ccmax_trace_snapshot(id,accounts,started_at,synced_at) VALUES (1, '[{"no":12,"status":"active"},{"no":18,"status":"active"}]',now()-interval '1 min',now())`,
		`INSERT INTO usage_logs VALUES (7,'request-older',now()-interval '3 hours'),(7,'request-older',now()-interval '3 hours'),(8,'request-new',now()-interval '1 min')`,
	} {
		if _, e = fixture.ExecContext(ctx, s); e != nil {
			t.Fatal(e)
		}
	}
	conn, e := fixture.Conn(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	old := time.Now().Add(-3 * time.Hour).Truncate(time.Second).UTC()
	newAt := time.Now().Add(-time.Minute).UTC()
	older := traceRecord{ID: "request-older", Model: "opus-fixture", Account: 12, At: old.Format(time.RFC3339Nano), Input: 0, Output: 13, Read: 100, Write: 10}
	newer := traceRecord{ID: "request-new", Model: "sonnet-fixture", Account: 18, At: newAt.Format(time.RFC3339Nano), Input: 8, Output: 27}
	if e = storeCCMAXRecords(ctx, conn, []traceRecord{older, newer, older}); e != nil {
		t.Fatal(e)
	}
	older.Output = 21
	if e = storeCCMAXRecords(ctx, conn, []traceRecord{older}); e != nil {
		t.Fatal(e)
	}
	idx := ccmaxIndex{db: fixture}
	zero, read := int64(0), int64(100)
	filter := traceFilters{exact: old, model: "opus", input: &zero, readMin: &read, readMax: &read}
	rows, e := idx.query(ctx, "lookup", false, 7, filter, 1, 30, "", "")
	if e != nil {
		t.Fatal(e)
	}
	if result := rows.Items.([]traceRecord); rows.Total != 1 || len(result) != 1 || result[0].Output != 21 || rows.Sync.State != "ready" {
		t.Fatal(rows)
	}
	rows, e = idx.query(ctx, "lookup", false, 8, traceFilters{id: "request-older"}, 1, 30, "", "")
	if e != nil || rows.Total != 0 {
		t.Fatal(rows, e)
	}
	rows, e = idx.query(ctx, "recent", true, 7, traceFilters{}, 1, 1, "", "")
	if e != nil || rows.Total != 1 || rows.Items.([]traceRecord)[0].ID != "request-new" {
		t.Fatal(rows, e)
	}
	rows, e = idx.query(ctx, "accounts", false, 7, traceFilters{}, 1, 30, "active", "#12")
	if e != nil || rows.Total != 1 || rows.Items.([]traceAccount)[0].No != 12 {
		t.Fatal(rows, e)
	}
}
