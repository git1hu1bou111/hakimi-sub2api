package repository

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestIntelligenceHistoryProjectsOnlyPublicFailureReasons(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Minute)
	// The public history must never select raw account-specific probe details.
	mock.ExpectQuery("CASE WHEN BOOL_OR\\(status='red' AND detail='timeout'\\) THEN 'timeout' WHEN BOOL_OR\\(status='red' AND detail='unavailable'\\) THEN 'unavailable' ELSE '' END FROM channel_monitor_intelligence_history").
		WithArgs("{4}", now, now.Add(time.Hour), int64(60)).
		WillReturnRows(sqlmock.NewRows([]string{"group_id", "checked_at", "status", "latency_ms", "detail"}).
			AddRow(4, now, "red", 95000, "timeout").
			AddRow(4, now.Add(time.Minute), "green", 2000, ""))
	repo := NewIntelligenceRepository(db)
	rows, err := repo.History(context.Background(), []int64{4}, now, now.Add(time.Hour), time.Minute)
	require.NoError(t, err)
	require.Len(t, rows[4], 2)
	require.Equal(t, "timeout", rows[4][0].Detail)
	require.Empty(t, rows[4][1].Detail)
	require.NoError(t, mock.ExpectationsWereMet())
}
