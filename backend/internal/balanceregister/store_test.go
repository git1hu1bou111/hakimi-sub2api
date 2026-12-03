package balanceregister

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/migrations"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestBeijingWalletDay(t *testing.T) {
	ts := time.Date(2026, 12, 3, 16, 0, 0, 0, time.UTC)
	require.Equal(t, "2026-12-04", midnight(ts).Format(time.DateOnly))
	require.Equal(t, "2026-12-03", midnight(ts.Add(-time.Nanosecond)).Format(time.DateOnly))
}

// Configure BALANCE_REGISTER_TEST_DSN to run against PostgreSQL. All objects
// are private to one session's pg_temp schema, including the actual migration.
func TestBalanceRegisterPostgres(t *testing.T) {
	dsn := os.Getenv("BALANCE_REGISTER_TEST_DSN")
	if dsn == "" {
		t.Skip("PostgreSQL test DSN not configured")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, query, args...)
		require.NoError(t, err)
	}
	exec(`CREATE TEMP TABLE users(id bigint primary key,username text,email text,balance numeric,role text,deleted_at timestamptz);
	  CREATE TEMP TABLE usage_logs(user_id bigint,created_at timestamptz,billing_type smallint,actual_cost numeric);
	  SET search_path = pg_temp;`)
	migration, err := migrations.FS.ReadFile("254_admin_balance_register.sql")
	require.NoError(t, err)
	exec(string(migration))
	exec(`INSERT INTO users SELECT id,'user-'||id,id||'@example.invalid',CASE WHEN id=1 THEN 50 ELSE 100 END,
	  CASE WHEN id=7 THEN 'admin' ELSE 'user' END,CASE WHEN id=8 THEN now() END FROM generate_series(1,8) AS id`)
	s := New(db)
	now := time.Date(2026, 12, 4, 11, 12, 0, 0, beijing)
	today := midnight(now)
	past := today.AddDate(0, 0, -2)
	put := func(id int, at time.Time, kind int, cost string) {
		t.Helper()
		exec("INSERT INTO usage_logs VALUES($1,$2,$3,$4)", id, at, kind, cost)
	}
	put(1, past.Add(time.Hour), 0, "250")
	put(1, past.Add(2*time.Hour), 0, "50")
	put(1, now.Add(-2*time.Hour), 0, "100")
	put(1, now.Add(-24*time.Hour-time.Hour), 0, "10")
	put(2, today, 0, "299.99")
	put(2, today, 1, "500")
	put(3, past.Add(24*time.Hour-time.Second), 0, "150")
	put(3, past.Add(24*time.Hour), 0, "150")
	put(4, past.Add(-time.Second), 0, "400")
	put(5, today, 0, "320")
	put(5, now.Add(-time.Hour), 1, "10")
	// Total exceeds $300 across multiple days while no single day reaches the admission threshold.
	put(6, past.Add(-time.Nanosecond*1000), 0, "700")
	put(6, past, 0, "100.12345678")
	put(6, today.Add(-time.Minute), 0, "199.98765432")
	put(6, today, 0, "0.01234567")
	put(6, today, 1, "35")
	put(7, today, 0, "400")
	put(8, today, 0, "400")
	for i := 0; i < 80; i++ {
		more, e := s.Refresh(ctx, now)
		require.NoError(t, e)
		if !more {
			break
		}
	}
	list := func(at time.Time, f, q string) List {
		t.Helper()
		r, e := s.List(ctx, at, f, q, 1, 20)
		require.NoError(t, e)
		return r
	}
	all := list(now, "all", "")
	require.False(t, all.Syncing)
	require.True(t, all.AsOf.Equal(now.Truncate(30*time.Minute)))
	require.Equal(t, 0, list(now, "all", "6").Total)
	require.Equal(t, []string{"2026-12-02", "2026-12-03", "2026-12-04"}, all.Dates)
	require.Equal(t, 2, all.Total)
	require.Equal(t, 2, all.Summary.Low)
	one := list(now, "all", "USER-1").Items[0]
	require.Equal(t, []float64{300, 10, 100}, one.DailySpend)
	require.Equal(t, "410", one.Spend3d.String())
	require.NoError(t, s.Register(ctx, 6, 99))
	six := list(now, "all", "user-6").Items[0]
	require.Equal(t, "300.12345677", six.Spend3d.String())
	require.Equal(t, 100.0, one.Spend24h)
	require.Equal(t, 12.0, *one.HoursRemaining)
	require.Equal(t, 300.0, *one.QualifiedSpend)
	require.Equal(t, "2026-12-02", *one.QualifiedDay)
	require.NotNil(t, one.LastUsedAt)
	require.Equal(t, "auto", one.Source)
	require.NoError(t, s.Register(ctx, 1, 99))
	require.Equal(t, "auto", list(now, "all", "1").Items[0].Source)
	require.NoError(t, s.Register(ctx, 4, 99))
	require.Equal(t, "manual", list(now, "all", "4").Items[0].Source)
	require.ErrorIs(t, s.Register(ctx, 999, 99), sql.ErrNoRows)
	yesterday := now.AddDate(0, 0, -1)
	require.NoError(t, s.Check(ctx, 1, 98, true, yesterday))
	require.NoError(t, s.Check(ctx, 1, 99, true, now))
	require.NoError(t, s.Check(ctx, 1, 100, true, now.Add(time.Minute)))
	require.NoError(t, s.Check(ctx, 1, 99, false, now))
	previous := list(now, "all", "1").Items[0]
	require.NotNil(t, previous.CheckedAt)
	require.True(t, previous.CheckedAt.Equal(yesterday))
	require.False(t, previous.CheckedToday)
	var previousActor int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT checked_by FROM admin_balance_register WHERE user_id=1").Scan(&previousActor))
	require.Equal(t, int64(98), previousActor)
	require.NoError(t, s.Check(ctx, 1, 99, true, now))
	require.Equal(t, 1, list(now, "checked", "").Total)
	require.Equal(t, 0, list(today.AddDate(0, 0, 1), "checked", "").Total)
	token, e := s.Remove(ctx, 1, 99)
	require.NoError(t, e)
	require.ErrorIs(t, s.Check(ctx, 1, 99, true, now), sql.ErrNoRows)
	_, e = s.Refresh(ctx, now.Add(time.Minute))
	require.NoError(t, e)
	require.Equal(t, 0, list(now, "all", "1").Total)
	cands, e := s.Candidates(ctx, "1@example.invalid")
	require.NoError(t, e)
	require.Equal(t, "removed", cands[0].State)
	require.ErrorIs(t, s.Restore(ctx, 1, 99, token.Add(-time.Second)), ErrConflict)
	require.NoError(t, s.Restore(ctx, 1, 99, token))
	restored := list(now, "checked", "1")
	require.Equal(t, 1, restored.Total)
	require.Equal(t, "auto", restored.Items[0].Source)
	_, e = s.Remove(ctx, 1, 99)
	require.NoError(t, e)
	require.NoError(t, s.Register(ctx, 1, 99))
	one = list(now, "all", "1").Items[0]
	require.Equal(t, "manual", one.Source)
	require.Nil(t, one.CheckedAt)
	require.ErrorIs(t, s.Restore(ctx, 1, 99, token), ErrConflict)
	// A late commit with a timestamp older than the last cursor is picked up by range reconciliation.
	put(3, past.Add(24*time.Hour), 0, "150")
	exec("UPDATE admin_balance_register_cursor SET repair_from=$1,repaired_at=NULL", past.Add(24*time.Hour))
	_, e = s.Refresh(ctx, now)
	require.NoError(t, e)
	require.Equal(t, 1, list(now, "all", "3").Total)
	// New workers expose aligned snapshots, including while draining old five-minute workers.
	slot := now.Truncate(refreshInterval)
	put(6, slot.Add(3*time.Minute), 0, "1.00000001")
	put(6, slot.Add(12*time.Minute), 0, "2.00000002")
	exec("INSERT INTO admin_balance_spend_5m VALUES($1,6,1.00000001)", slot)
	exec("UPDATE admin_balance_register_cursor SET through_at=$1,repaired_at=$2", slot.Add(5*time.Minute), slot)
	more, e := s.Refresh(ctx, slot.Add(29*time.Minute))
	require.NoError(t, e)
	require.False(t, more)
	still := list(slot.Add(29*time.Minute), "all", "user-6")
	require.Equal(t, "300.12345677", still.Items[0].Spend3d.String())
	require.True(t, still.AsOf.Equal(slot))
	require.False(t, still.Syncing)
	nextSlot := slot.Add(refreshInterval)
	require.True(t, list(nextSlot, "all", "user-6").Syncing)
	// Advance forward and perform the overdue repair without waiting until the next slot.
	exec("UPDATE admin_balance_register_cursor SET repair_from=$1", slot)
	for i := 0; i < 5; i++ {
		more, e = s.Refresh(ctx, nextSlot)
		require.NoError(t, e)
		if !more {
			break
		}
	}
	next := list(nextSlot, "all", "user-6")
	require.True(t, next.AsOf.Equal(nextSlot))
	require.False(t, next.Syncing)
	require.Equal(t, "303.12345680", next.Items[0].Spend3d.String())
	var nextRepair, lastRepair time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT repair_from,repaired_at FROM admin_balance_register_cursor").Scan(&nextRepair, &lastRepair))
	require.True(t, past.Equal(nextRepair))
	require.True(t, lastRepair.Equal(nextSlot))
	// A second replica in the same slot neither advances the repair cursor nor repeats spend.
	more, e = s.Refresh(ctx, nextSlot.Add(24*time.Minute))
	require.NoError(t, e)
	require.False(t, more)
	require.Equal(t, "303.12345680", list(nextSlot, "all", "user-6").Items[0].Spend3d.String())
	var unchanged time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT repair_from FROM admin_balance_register_cursor").Scan(&unchanged))
	require.True(t, nextRepair.Equal(unchanged))
	// At Shanghai midnight the oldest calendar date leaves the total immediately.
	require.Equal(t, "203.00000002", list(today.AddDate(0, 0, 1), "all", "user-6").Items[0].Spend3d.String())
	// No activity in a later window removes a persistent registration.
	later := now.AddDate(0, 0, 4)
	for i := 0; i < 80; i++ {
		more, e := s.Refresh(ctx, later)
		require.NoError(t, e)
		if !more {
			break
		}
	}
	old := list(later, "all", "3").Items[0]
	require.Equal(t, []float64{0, 0, 0}, old.DailySpend)
	require.Nil(t, old.HoursRemaining)
}
