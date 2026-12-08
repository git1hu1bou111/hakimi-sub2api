//go:build unit

package repository

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyLastUsedMonotonicSQL(t *testing.T) {
	for _, tc := range []struct {
		name               string
		affected           int64
		dbErr, errorResult error
		want               error
	}{
		{name: "updated", affected: 1},
		{name: "deleted_or_missing", want: service.ErrAPIKeyNotFound},
		{name: "database_error", dbErr: context.DeadlineExceeded, want: context.DeadlineExceeded},
		{name: "affected_error", errorResult: context.Canceled, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			repo := newAPIKeyRepositoryWithSQL(nil, db)
			at := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
			stmt := `UPDATE api_keys SET last_used_at = CASE WHEN last_used_at IS NULL OR last_used_at < $1 THEN $1 ELSE last_used_at END, updated_at = CASE WHEN updated_at IS NULL OR updated_at < $1 THEN $1 ELSE updated_at END WHERE id = $2 AND deleted_at IS NULL`
			expect := mock.ExpectExec(regexp.QuoteMeta(stmt)).WithArgs(at, int64(42))
			if tc.dbErr != nil {
				expect.WillReturnError(tc.dbErr)
			} else if tc.errorResult != nil {
				expect.WillReturnResult(sqlmock.NewErrorResult(tc.errorResult))
			} else {
				expect.WillReturnResult(sqlmock.NewResult(0, tc.affected))
			}
			err = repo.UpdateLastUsed(context.Background(), 42, at)
			require.True(t, errors.Is(err, tc.want), "got %v want %v", err, tc.want)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestAPIKeyLastUsedSQLiteTimestampOffsetsAndNanoseconds(t *testing.T) {
	instant := time.Date(2026, 12, 9, 1, 2, 3, 123456789, time.UTC)
	for _, zone := range []*time.Location{time.UTC, time.FixedZone("CST", 8*3600), time.FixedZone("EST", -5*3600)} {
		for _, tail := range []string{"", " m=+12.345"} {
			stored := sql.NullString{String: instant.In(zone).String() + tail, Valid: true}
			older, err := sqliteLatestAPIKeyTime(stored, instant.Add(-time.Nanosecond))
			require.NoError(t, err)
			require.Equal(t, stored.String, older)
			newer, err := sqliteLatestAPIKeyTime(stored, instant.Add(time.Nanosecond))
			require.NoError(t, err)
			require.Equal(t, instant.Add(time.Nanosecond), newer)
		}
	}
}

func TestAPIKeyLastUsedMonotonicSQLite(t *testing.T) {
	repo, client := newAPIKeyRepoSQLite(t)
	ctx := context.Background()
	user := mustCreateAPIKeyRepoUser(t, ctx, client, "monotonic-lastused@test.com")
	key := &service.APIKey{UserID: user.ID, Key: "sk-monotonic-lastused", Name: "monotonic", Status: service.StatusActive, Quota: 100, QuotaUsed: 17}
	require.NoError(t, repo.Create(ctx, key))
	newest := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	require.NoError(t, repo.UpdateLastUsed(ctx, key.ID, newest))
	futureUpdate := newest.Add(time.Hour)
	_, err := client.APIKey.UpdateOneID(key.ID).SetUpdatedAt(futureUpdate).Save(ctx)
	require.NoError(t, err)
	for _, stamp := range []time.Time{newest.Add(-time.Hour), newest, newest.Add(-2 * time.Hour)} {
		require.NoError(t, repo.UpdateLastUsed(ctx, key.ID, stamp))
		got, err := repo.GetByID(ctx, key.ID)
		require.NoError(t, err)
		require.NotNil(t, got.LastUsedAt)
		require.WithinDuration(t, newest, *got.LastUsedAt, time.Millisecond)
		require.WithinDuration(t, futureUpdate, got.UpdatedAt, time.Millisecond)
		require.Equal(t, key.Status, got.Status)
		require.Equal(t, key.Quota, got.Quota)
		require.Equal(t, key.QuotaUsed, got.QuotaUsed)
	}
}
