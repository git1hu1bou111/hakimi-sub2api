package repository

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestIntelligenceHistoryProjectsOnlyPublicFailureReasons(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Minute)
	// The public history must never select raw account-specific probe details.
	mock.ExpectQuery("CASE WHEN BOOL_OR\\(status='red' AND detail='timeout'\\) THEN 'timeout' WHEN BOOL_OR\\(status='red' AND detail='unavailable'\\) THEN 'unavailable' ELSE '' END FROM channel_monitor_group_fingerprints").
		WithArgs("{4}", now, now.Add(time.Hour), int64(60), service.IntelligenceModel).
		WillReturnRows(sqlmock.NewRows([]string{"group_id", "checked_at", "status", "latency_ms", "detail"}).
			AddRow(4, now, "red", 95000, "timeout").
			AddRow(4, now.Add(time.Minute), "green", 2000, ""))
	repo := NewIntelligenceRepository(db)
	rows, err := repo.History(context.Background(), service.IntelligenceModel, []int64{4}, now, now.Add(time.Hour), time.Minute)
	require.NoError(t, err)
	require.Len(t, rows[4], 2)
	require.Equal(t, "timeout", rows[4][0].Detail)
	require.Empty(t, rows[4][1].Detail)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestIntelligenceAnswerBucketsCountScoredResultsOnMatrixGrid(t *testing.T) {
	for _, test := range []struct {
		name, origin string
		bucket       time.Duration
		trailing     bool
	}{
		{"trailing", "1970-01-01 00:01:00+00", 5 * time.Minute, true},
		{"daily", "1970-01-01 00:00:00+00", 24 * time.Hour, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			start := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
			if test.trailing {
				start = start.Add(time.Minute)
			}
			filter := service.ChannelMonitorV2Filter{Start: start, End: start.Add(18 * test.bucket), Bucket: test.bucket, TrailingMinutes: test.trailing}
			query := "SELECT group_id, date_bin($1::interval,COALESCE(window_start,checked_at),TIMESTAMPTZ '" + test.origin + "') AS bucket_start, " +
				"COUNT(*) FILTER (WHERE status='green'), COUNT(*) FILTER (WHERE status='yellow') FROM channel_monitor_group_fingerprints " +
				"WHERE model=$5 AND group_id=ANY($2) AND COALESCE(window_start,checked_at) >= $3 AND COALESCE(window_start,checked_at) < $4 AND status IN ('green','yellow') " +
				"GROUP BY group_id, bucket_start ORDER BY group_id, bucket_start"
			mock.ExpectQuery(regexp.QuoteMeta(query)).
				WithArgs(fmt.Sprintf("%d seconds", int(test.bucket.Seconds())), "{4,5}", start, filter.End, service.IntelligenceModel).
				WillReturnRows(sqlmock.NewRows([]string{"group_id", "bucket_start", "passed", "failed"}).
					AddRow(4, start, 3, 1).AddRow(4, start.Add(2*test.bucket), 0, 2))
			repo := NewIntelligenceRepository(db)
			result, err := repo.AnswerBuckets(context.Background(), service.IntelligenceModel, []int64{4, 5}, filter)
			require.NoError(t, err)
			require.Equal(t, []service.IntelligenceAnswerBucket{
				{BucketStart: start, Passed: 3, Failed: 1}, {BucketStart: start.Add(2 * test.bucket), Failed: 2},
			}, result[4])
			require.Empty(t, result[5])
			// A second viewer can reuse an empty group without inheriting group 4.
			other, err := repo.AnswerBuckets(context.Background(), service.IntelligenceModel, []int64{5}, filter)
			require.NoError(t, err)
			require.Empty(t, other[5])
			require.NotContains(t, other, int64(4))
			mock.ExpectQuery(regexp.QuoteMeta(query)).WithArgs(fmt.Sprintf("%d seconds", int(test.bucket.Seconds())), "{4}", start, filter.End, "gpt-5.4").
				WillReturnRows(sqlmock.NewRows([]string{"group_id", "bucket_start", "passed", "failed"}))
			switched, err := repo.AnswerBuckets(context.Background(), "gpt-5.4", []int64{4}, filter)
			require.NoError(t, err)
			require.Empty(t, switched[4])
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
