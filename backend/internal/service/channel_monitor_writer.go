package service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"
)

// A session-scoped lock on the original worker key coordinates mixed-version
// nodes. The application uses a direct PostgreSQL connection, not a transaction
// pool. Never call pg_try_advisory_lock twice on a session: locks are counted.
type channelMonitorWriter struct {
	db   *sql.DB
	conn *sql.Conn
}

const channelMonitorWriterCheck = `SELECT EXISTS (
    SELECT 1 FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid()
    AND classid=(($1::bigint >> 32) & 4294967295)::oid
    AND objid=($1::bigint & 4294967295)::oid AND objsubid=1 AND granted)`

func (w *channelMonitorWriter) ensure(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if w.db == nil {
		return true
	} // repository-only test doubles
	key := hashAdvisoryLockID(channelMonitorV2AggregatorLockKey)
	var held bool
	if w.conn != nil {
		if err := w.conn.QueryRowContext(ctx, channelMonitorWriterCheck, key).Scan(&held); err == nil && held {
			return true
		}
		// A broken session must be discarded rather than returned to the pool.
		w.discard()
		return false
	}
	conn, err := w.db.Conn(ctx)
	if err != nil {
		return false
	}
	w.conn = conn
	if err = conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&held); err != nil {
		w.discard()
		return false
	}
	if !held {
		_ = conn.Close()
		w.conn = nil
	}
	return held
}

func (w *channelMonitorWriter) discard() {
	_ = w.conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = w.conn.Close()
	w.conn = nil
}

func (w *channelMonitorWriter) release() {
	if w.conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var released bool
	if err := w.conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock($1)", hashAdvisoryLockID(channelMonitorV2AggregatorLockKey)).Scan(&released); err != nil || !released {
		w.discard()
		return
	}
	_ = w.conn.Close()
	w.conn = nil
}
