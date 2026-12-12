//go:build unit

package service

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorWriterHoldsLockAcrossTicks(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	w := channelMonitorWriter{db: db}
	ctx := context.Background()
	key := hashAdvisoryLockID(channelMonitorV2AggregatorLockKey)
	result := func(ok bool) *sqlmock.Rows { return sqlmock.NewRows([]string{"held"}).AddRow(ok) }
	// First attempt loses to a legacy in-flight transaction. No lock, no write.
	mock.ExpectQuery("SELECT pg_try_advisory_lock").WithArgs(key).WillReturnRows(result(false))
	require.False(t, w.ensure(ctx))
	require.Zero(t, db.Stats().InUse)
	mock.ExpectQuery("SELECT pg_try_advisory_lock").WithArgs(key).WillReturnRows(result(true))
	require.True(t, w.ensure(ctx))
	for range 3 {
		mock.ExpectQuery(regexp.QuoteMeta(channelMonitorWriterCheck)).WithArgs(key).WillReturnRows(result(true))
		require.True(t, w.ensure(ctx))
		require.Equal(t, 1, db.Stats().InUse)
	}
	mock.ExpectQuery("SELECT pg_advisory_unlock").WithArgs(key).WillReturnRows(result(true))
	w.release()
	w.release()
	require.Zero(t, db.Stats().InUse)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestChannelMonitorWriterDropsBrokenSession(t *testing.T) {
	for _, operation := range []string{"acquire", "check", "release"} {
		t.Run(operation, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			w := channelMonitorWriter{db: db}
			ctx := context.Background()
			failure := errors.New("session lost")
			try := mock.ExpectQuery("SELECT pg_try_advisory_lock")
			if operation == "acquire" {
				try.WillReturnError(failure)
				require.False(t, w.ensure(ctx))
			} else {
				try.WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(true))
				require.True(t, w.ensure(ctx))
				if operation == "check" {
					mock.ExpectQuery("SELECT EXISTS").WillReturnError(failure)
					require.False(t, w.ensure(ctx))
				} else {
					mock.ExpectQuery("SELECT pg_advisory_unlock").WillReturnError(failure)
					w.release()
				}
			}
			require.Nil(t, w.conn)
			require.Zero(t, db.Stats().InUse)
			require.Zero(t, db.Stats().Idle)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
