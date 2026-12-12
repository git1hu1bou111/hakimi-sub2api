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
	// Only allowlisted reasons may reach the public API.
	mock.ExpectQuery("SELECT DISTINCT ON .*COALESCE.* FROM channel_monitor_group_fingerprints WHERE group_id=").
		WithArgs("{4}", now, now.Add(time.Hour), int64(60), service.IntelligenceModel).
		WillReturnRows(sqlmock.NewRows([]string{"group_id", "checked_at", "status", "latency_ms", "detail", "window_start", "expected", "passed", "failed", "unavailable"}).
			AddRow(4, now, "red", 95000, "timeout_after_retry_2:private", now.Add(-2*time.Minute), 1, 0, 0, 1).
			AddRow(4, now.Add(time.Minute), "green", 2000, "match:private", now.Add(time.Minute), 1, 1, 0, 0))
	repo := NewIntelligenceRepository(db)
	rows, err := repo.History(context.Background(), service.IntelligenceModel, []int64{4}, now, now.Add(time.Hour), time.Minute)
	require.NoError(t, err)
	require.Len(t, rows[4], 2)
	require.Equal(t, "timeout", rows[4][0].Detail)
	require.Empty(t, rows[4][1].Detail)
	require.Equal(t, now.Add(-2*time.Minute), rows[4][0].WindowStart)
	require.Equal(t, 1, rows[4][0].Unavailable)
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
			query := regexp.QuoteMeta("SELECT group_id, date_bin($1::interval,COALESCE(window_start,checked_at),TIMESTAMPTZ '"+test.origin+"') AS bucket_start, ") +
				".*SUM.*unavailable.*FROM channel_monitor_group_fingerprints.*GROUP BY group_id, bucket_start ORDER BY group_id, bucket_start"
			mock.ExpectQuery(query).
				WithArgs(fmt.Sprintf("%d seconds", int(test.bucket.Seconds())), "{4,5}", start, filter.End, service.IntelligenceModel).
				WillReturnRows(sqlmock.NewRows([]string{"group_id", "bucket_start", "passed", "failed", "expected", "unavailable", "detail"}).
					AddRow(4, start, 3, 1, 5, 1, "mixed").AddRow(4, start.Add(2*test.bucket), 0, 2, 0, 0, "").AddRow(4, start.Add(3*test.bucket), 0, 0, 1, 1, "timeout:private"))
			repo := NewIntelligenceRepository(db)
			result, err := repo.AnswerBuckets(context.Background(), service.IntelligenceModel, []int64{4, 5}, filter)
			require.NoError(t, err)
			require.Equal(t, []service.IntelligenceAnswerBucket{
				{BucketStart: start, Passed: 3, Failed: 1, Expected: 5, Unavailable: 1, Detail: "mixed"}, {BucketStart: start.Add(2 * test.bucket), Failed: 2}, {BucketStart: start.Add(3 * test.bucket), Expected: 1, Unavailable: 1, Detail: "timeout"},
			}, result[4])
			require.Empty(t, result[5])
			// A second viewer can reuse an empty group without inheriting group 4.
			other, err := repo.AnswerBuckets(context.Background(), service.IntelligenceModel, []int64{5}, filter)
			require.NoError(t, err)
			require.Empty(t, other[5])
			require.NotContains(t, other, int64(4))
			mock.ExpectQuery(query).WithArgs(fmt.Sprintf("%d seconds", int(test.bucket.Seconds())), "{4}", start, filter.End, "gpt-5.4").
				WillReturnRows(sqlmock.NewRows([]string{"group_id", "bucket_start", "passed", "failed", "expected", "unavailable", "detail"}))
			switched, err := repo.AnswerBuckets(context.Background(), "gpt-5.4", []int64{4}, filter)
			require.NoError(t, err)
			require.Empty(t, switched[4])
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
