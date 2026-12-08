//go:build unit

package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

const sqliteCASReadSQL = `SELECT CAST(last_used_at AS TEXT), CAST(updated_at AS TEXT) FROM api_keys WHERE id = $1 AND deleted_at IS NULL`
const sqliteCASWriteSQL = `UPDATE api_keys SET last_used_at = $1, updated_at = $2 WHERE id = $3 AND deleted_at IS NULL AND last_used_at IS $4 AND updated_at IS $5`

func newSQLiteCASMock(t *testing.T) (*apiKeyRepository, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mock.ExpectationsWereMet()); _ = db.Close() })
	return newAPIKeyRepositoryWithSQL(nil, db), mock
}

func sqliteCASExpectRead(mock sqlmock.Sqlmock, last, updated driver.Value) {
	mock.ExpectQuery(regexp.QuoteMeta(sqliteCASReadSQL)).WithArgs(int64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"last_used_at", "updated_at"}).AddRow(last, updated))
}

func TestAPIKeyLastUsedSQLiteCASRetriesAndRetainsNewer(t *testing.T) {
	repo, mock := newSQLiteCASMock(t)
	at := time.Date(2026, 12, 9, 1, 2, 3, 123456789, time.UTC)
	old := at.Add(-time.Second).String()
	newer := at.Add(time.Second).In(time.FixedZone("CST", 8*3600)).String()
	sqliteCASExpectRead(mock, old, old)
	mock.ExpectExec(regexp.QuoteMeta(sqliteCASWriteSQL)).WithArgs(at, at, int64(42), old, old).
		WillReturnResult(sqlmock.NewResult(0, 0))
	// Another writer won. Re-read and preserve its newer instant and exact bytes.
	sqliteCASExpectRead(mock, newer, newer)
	mock.ExpectExec(regexp.QuoteMeta(sqliteCASWriteSQL)).WithArgs(newer, newer, int64(42), newer, newer).
		WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, repo.updateLastUsedSQLite(context.Background(), 42, at))
}

func TestAPIKeyLastUsedSQLiteCASExhaustsThreeAttempts(t *testing.T) {
	repo, mock := newSQLiteCASMock(t)
	at := time.Date(2026, 12, 9, 1, 2, 3, 0, time.UTC)
	old := at.Add(-time.Second).String()
	for i := 0; i < 3; i++ {
		sqliteCASExpectRead(mock, old, old)
		mock.ExpectExec(regexp.QuoteMeta(sqliteCASWriteSQL)).WithArgs(at, at, int64(42), old, old).
			WillReturnResult(sqlmock.NewResult(0, 0))
	}
	require.ErrorContains(t, repo.updateLastUsedSQLite(context.Background(), 42, at), "concurrent SQLite metadata changes")
}

func TestAPIKeyLastUsedSQLiteCASDeletedBetweenAttempts(t *testing.T) {
	repo, mock := newSQLiteCASMock(t)
	at := time.Date(2026, 12, 9, 1, 2, 3, 0, time.UTC)
	sqliteCASExpectRead(mock, nil, nil)
	mock.ExpectExec(regexp.QuoteMeta(sqliteCASWriteSQL)).WithArgs(at, at, int64(42), nil, nil).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta(sqliteCASReadSQL)).WithArgs(int64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"last_used_at", "updated_at"}))
	require.ErrorIs(t, repo.updateLastUsedSQLite(context.Background(), 42, at), service.ErrAPIKeyNotFound)
}

func TestAPIKeyLastUsedSQLiteCASNullTimestamps(t *testing.T) {
	repo, mock := newSQLiteCASMock(t)
	at := time.Date(2026, 12, 9, 1, 2, 3, 0, time.UTC)
	sqliteCASExpectRead(mock, nil, nil)
	mock.ExpectExec(regexp.QuoteMeta(sqliteCASWriteSQL)).WithArgs(at, at, int64(42), nil, nil).
		WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, repo.updateLastUsedSQLite(context.Background(), 42, at))
}

func TestAPIKeyLastUsedSQLiteCASErrors(t *testing.T) {
	sentinel := errors.New("injected SQLite error")
	at := time.Date(2026, 12, 9, 1, 2, 3, 0, time.UTC)
	for _, name := range []string{"query", "iteration", "missing", "scan", "last_parse", "updated_parse", "exec", "affected"} {
		t.Run(name, func(t *testing.T) {
			repo, mock := newSQLiteCASMock(t)
			switch name {
			case "query":
				mock.ExpectQuery(regexp.QuoteMeta(sqliteCASReadSQL)).WithArgs(int64(42)).WillReturnError(sentinel)
			case "iteration":
				mock.ExpectQuery(regexp.QuoteMeta(sqliteCASReadSQL)).WithArgs(int64(42)).
					WillReturnRows(sqlmock.NewRows([]string{"last_used_at", "updated_at"}).AddRow(nil, nil).RowError(0, sentinel))
			case "missing":
				mock.ExpectQuery(regexp.QuoteMeta(sqliteCASReadSQL)).WithArgs(int64(42)).
					WillReturnRows(sqlmock.NewRows([]string{"last_used_at", "updated_at"}))
			case "scan":
				mock.ExpectQuery(regexp.QuoteMeta(sqliteCASReadSQL)).WithArgs(int64(42)).
					WillReturnRows(sqlmock.NewRows([]string{"one_column"}).AddRow(nil))
			case "last_parse":
				sqliteCASExpectRead(mock, "not-a-timestamp", nil)
			case "updated_parse":
				sqliteCASExpectRead(mock, nil, "not-a-timestamp")
			case "exec", "affected":
				sqliteCASExpectRead(mock, nil, nil)
				expected := mock.ExpectExec(regexp.QuoteMeta(sqliteCASWriteSQL)).WithArgs(at, at, int64(42), nil, nil)
				if name == "exec" {
					expected.WillReturnError(sentinel)
				} else {
					expected.WillReturnResult(sqlmock.NewErrorResult(sentinel))
				}
			}
			err := repo.updateLastUsedSQLite(context.Background(), 42, at)
			switch name {
			case "missing":
				require.ErrorIs(t, err, service.ErrAPIKeyNotFound)
			case "scan":
				require.ErrorContains(t, err, "destination arguments")
			case "last_parse", "updated_parse":
				require.ErrorContains(t, err, "unsupported SQLite timestamp")
			default:
				require.ErrorIs(t, err, sentinel)
			}
		})
	}
}

func TestAPIKeyLastUsedSQLiteCASTransactionRollback(t *testing.T) {
	repo, client := newAPIKeyRepoSQLite(t)
	ctx := context.Background()
	user := mustCreateAPIKeyRepoUser(t, ctx, client, "sqlite-cas-rollback@test.com")
	key := &service.APIKey{UserID: user.ID, Key: "sk-sqlite-cas-rollback", Name: "CAS rollback", Status: service.StatusActive}
	require.NoError(t, repo.Create(ctx, key))
	before, err := repo.GetByID(ctx, key.ID)
	require.NoError(t, err)
	db, ok := repo.sql.(*sql.DB)
	require.True(t, ok)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	txRepo := newAPIKeyRepositoryWithSQL(client, tx)
	at := time.Now().UTC().Add(time.Hour)
	require.NoError(t, txRepo.UpdateLastUsed(ctx, key.ID, at))
	var inside string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT CAST(last_used_at AS TEXT) FROM api_keys WHERE id = $1`, key.ID).Scan(&inside))
	require.NotEmpty(t, inside)
	require.NoError(t, tx.Rollback())
	after, err := repo.GetByID(ctx, key.ID)
	require.NoError(t, err)
	require.Nil(t, after.LastUsedAt, "transaction rollback must remove the metadata write")
	require.True(t, before.UpdatedAt.Equal(after.UpdatedAt), "transaction rollback must restore updated_at")
}

func TestSQLiteLatestAPIKeyTimeExtra(t *testing.T) {
	at := time.Date(2026, 12, 9, 1, 2, 3, 123456789, time.UTC)
	for _, stored := range []string{
		at.Format(time.RFC3339Nano),
		at.Format("2006-01-02 15:04:05.999999999 -0700"),
		at.Format("2006-01-02 15:04:05.999999999"),
	} {
		value, err := sqliteLatestAPIKeyTime(sql.NullString{String: stored, Valid: true}, at)
		require.NoError(t, err)
		require.Equal(t, stored, value, "equal timestamps preserve exact original representation")
		value, err = sqliteLatestAPIKeyTime(sql.NullString{String: stored, Valid: true}, at.Add(time.Nanosecond))
		require.NoError(t, err)
		require.Equal(t, at.Add(time.Nanosecond), value)
	}
	value, err := sqliteLatestAPIKeyTime(sql.NullString{}, at)
	require.NoError(t, err)
	require.Equal(t, at, value)
	_, err = sqliteLatestAPIKeyTime(sql.NullString{String: "broken", Valid: true}, at)
	require.ErrorContains(t, err, "unsupported SQLite timestamp")
}
