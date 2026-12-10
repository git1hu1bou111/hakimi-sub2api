package handler

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestCCMAXLiveHeadPreemptsHistoryAndRetries(t *testing.T) {
	now := time.Now()
	p := ccmaxLivePlan{history: 40000, watermark: now.Add(-10 * time.Minute)}
	page := tracePayload{More: true, Results: make([]traceRecord, 50)}
	for i := range page.Results {
		page.Results[i] = traceRecord{At: now.Add(-time.Duration(i) * time.Second).Format(time.RFC3339Nano)}
	}
	if got := p.task(now); got.kind != "head" {
		t.Fatal(got)
	}
	p.accept(ccmaxTask{kind: "head"}, page, now)
	if p.catchup != 40 || !p.floor.Equal(now.Add(-10*time.Minute-ccmaxReplayWindow)) {
		t.Fatal(p)
	}
	p.accept(ccmaxTask{kind: "pool"}, tracePayload{}, now)
	p.accept(ccmaxTask{kind: "cleanup"}, tracePayload{}, now)
	catchup, history := 0, 0
	for i := 0; i < 4; i++ {
		task := p.task(now.Add(time.Second))
		if task.kind == "catchup" {
			catchup++
		}
		if task.kind == "history" {
			history++
		}
		p.accept(task, page, now.Add(time.Second))
	}
	if catchup != 3 || history != 1 {
		t.Fatal(catchup, history)
	}
	p.deferTask(ccmaxTask{kind: "history"}, now.Add(4*time.Second))
	p.deferTask(ccmaxTask{kind: "catchup"}, now.Add(4*time.Second))
	if got := p.task(now.Add(5 * time.Second)); got.kind != "head" {
		t.Fatal("historical retry blocked head", got)
	}
	if p.history <= 40000 {
		t.Fatal("history did not resume saved offset")
	}
}

func TestCCMAXLiveOverlapCatchesBurstAndUsesRawPageLength(t *testing.T) {
	now := time.Now()
	p := ccmaxLivePlan{watermark: now.Add(-time.Minute)}
	page := tracePayload{More: true, Results: []traceRecord{{ID: "head", At: now.Format(time.RFC3339Nano)}}}
	p.accept(ccmaxTask{kind: "head", rows: 50}, page, now)
	if p.catchup != 40 {
		t.Fatal("sanitization changed upstream offset", p.catchup)
	}
	p.accept(ccmaxTask{kind: "catchup", rows: 50}, page, now)
	if p.catchup != 80 {
		t.Fatal("stopped after first page of a burst", p.catchup)
	}
	page.Results[0].At = now.Add(-2 * time.Minute).Format(time.RFC3339Nano)
	p.accept(ccmaxTask{kind: "catchup", rows: 50}, page, now)
	if p.catchup != 0 {
		t.Fatal("overlap boundary not reached")
	}
	p.history = 1000
	p.accept(ccmaxTask{kind: "history"}, tracePayload{}, now)
	if p.history != 0 || !p.nextHistory.Equal(now.Add(ccmaxHistoryInterval)) {
		t.Fatal(p)
	}
}

func TestCCMAXLiveFreshnessDoesNotDependOnHistoryOrQuietSource(t *testing.T) {
	now := time.Now()
	fresh := sql.NullTime{Time: now.Add(-3 * time.Second), Valid: true}
	if ccmaxFreshness(now, fresh, sql.NullTime{}) != "ready" {
		t.Fatal("fresh poll was stale")
	}
	if ccmaxFreshness(now.Add(time.Minute), fresh, sql.NullTime{}) != "stale" {
		t.Fatal("stale poll was ready")
	}
	if ccmaxFreshness(now, fresh, sql.NullTime{Time: now, Valid: true}) != "stale" {
		t.Fatal("failure ignored")
	}
	if ccmaxFreshness(now, sql.NullTime{}, sql.NullTime{}) != "pending" {
		t.Fatal("missing poll ready")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ccmaxWait(ctx, time.Hour) != context.Canceled {
		t.Fatal("wait ignored shutdown")
	}
}

func ccmaxLiveFixture(t *testing.T) *sql.DB {
	t.Helper()
	raw := os.Getenv("CCMAX_TEST_DSN")
	if raw == "" {
		t.Skip("CCMAX_TEST_DSN not configured")
	}
	db, e := sql.Open("postgres", raw)
	if e != nil {
		t.Fatal(e)
	}
	schema := fmt.Sprintf("ccmax_live_%d", time.Now().UnixNano())
	if _, e = db.Exec("CREATE SCHEMA " + schema); e != nil {
		t.Fatal(e)
	}
	u, e := url.Parse(raw)
	if e != nil {
		t.Fatal(e)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	f, e := sql.Open("postgres", u.String())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { f.Close(); db.Exec("DROP SCHEMA " + schema + " CASCADE"); db.Close() })
	for _, name := range []string{"251_ccmax_trace_index.sql", "252_ccmax_trace_realtime.sql"} {
		b, e := os.ReadFile(filepath.Join("..", "..", "migrations", name))
		if e != nil {
			t.Fatal(e)
		}
		if _, e = f.Exec(string(b)); e != nil {
			t.Fatal(e)
		}
	}
	return f
}

// The historical stream never ends. New heads must nevertheless arrive in the
// real PostgreSQL query path, while a second/legacy worker cannot take the lease.
func TestCCMAXLivePostgresPrioritySessionAndLease(t *testing.T) {
	db := ccmaxLiveFixture(t)
	if _, e := db.Exec(`INSERT INTO ccmax_trace_sync_state(id,history_offset) VALUES(1,4000)`); e != nil {
		t.Fatal(e)
	}
	idx := ccmaxIndex{db: db}
	var mu sync.Mutex
	heads := []time.Time{}
	login, logout := 0, 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/portal/login":
			mu.Lock()
			login++
			mu.Unlock()
			fmt.Fprint(w, `{"customer":{"ok":true}}`)
		case "/api/portal/logout":
			mu.Lock()
			logout++
			mu.Unlock()
			fmt.Fprint(w, `{}`)
		case "/api/portal/pool":
			fmt.Fprint(w, `{"accounts":[{"no":1,"status":"active","enabled":true,"plan":"Pro"}]}`)
		case "/api/portal/recent":
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			now := time.Now()
			n := 0
			mu.Lock()
			if offset == 0 {
				heads = append(heads, now)
				n = len(heads)
			}
			mu.Unlock()
			rows := make([]traceRecord, 50)
			for i := range rows {
				at := now.Add(-time.Duration(1000+offset+i) * time.Second)
				id := fmt.Sprintf("history-%d", offset+i)
				if offset == 0 {
					at = now.Add(-time.Duration(i) * time.Second)
					id = fmt.Sprintf("head-%d-%d", n, i)
				}
				rows[i] = traceRecord{ID: id, Account: 1, At: at.UTC().Format(time.RFC3339Nano), Model: "fixture"}
			}
			json.NewEncoder(w).Encode(tracePayload{More: true, Results: rows})
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	jar, _ := cookiejar.New(nil)
	client := server.Client()
	client.Jar = jar
	source := &traceSource{origin: server.URL, user: "fixture-login", password: "fixture-secret", host: "fixture.invalid", client: client}
	ctx, cancel := context.WithTimeout(context.Background(), 16*time.Second)
	defer cancel()
	conn, e := db.Conn(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	var locked bool
	if e = conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", ccmaxLeaseID).Scan(&locked); e != nil || !locked {
		t.Fatal(e, locked)
	}
	defer conn.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", ccmaxLeaseID)
	other, e := db.Conn(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer other.Close()
	if e = other.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", ccmaxLeaseID).Scan(&locked); e != nil || locked {
		t.Fatal("duplicate leader", e)
	}
	done := make(chan error, 1)
	go func() {
		done <- idx.runLive(ctx, conn, source, func(context.Context) (bool, error) { return true, nil })
	}()
	found := false
	for ctx.Err() == nil {
		var count int
		if e = db.QueryRowContext(ctx, `SELECT count(*) FROM ccmax_trace_records WHERE request_id='head-2-0'`).Scan(&count); e == nil && count == 1 {
			found = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !found {
		cancel()
		<-done
		t.Fatal("new head waited for history completion")
	}
	var offset int64
	var polled, complete sql.NullTime
	if e = db.QueryRow(`SELECT history_offset,latest_polled_at,history_synced_at FROM ccmax_trace_sync_state WHERE id=1`).Scan(&offset, &polled, &complete); e != nil {
		t.Fatal(e)
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(heads) < 2 || heads[1].Sub(heads[0]) > 7*time.Second {
		t.Fatal("head cadence", heads)
	}
	if login != 1 || logout != 1 {
		t.Fatal("session not reused/closed", login, logout)
	}
	if offset <= 0 || !polled.Valid || complete.Valid {
		t.Fatal("history masked live freshness", offset, polled, complete)
	}
}
