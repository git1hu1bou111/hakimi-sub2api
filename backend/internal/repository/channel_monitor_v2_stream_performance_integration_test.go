//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// Shadow the production tables with literal fixtures. No application data is
// read or changed. Rows deliberately omit any billing-cost or input-size field.
const channelMonitorV2StreamFixture = `
WITH groups(id, platform) AS (VALUES (9, 'composite')),
accounts(id, platform) AS (VALUES (1, 'openai')),
usage_logs AS (
  SELECT 9 AS group_id, 1 AS account_id,
         TIMESTAMPTZ '2026-01-01 00:56:00+00' + secs * INTERVAL '1 second' AS created_at, sample.*
  FROM (VALUES
    (  0, true,  2,  10, 1000, 900, 'token', 0, 0, 0),
    (100, true,  3, 600,10000, 100, 'token', 0, 0, 0),
    (230, true,  0, 500,  500,NULL, 'token', 0, 0, 0),
    (299, true,  2, 100,  250,   0, 'token', 0, 0, 0),
    ( -1, true,  2,   1,    1,   9, 'token', 0, 0, 0),
    (300, true,  2,   1,    1,   9, 'token', 0, 0, 0),
    (  0, false, 1,   1,    1,   9, 'token', 0, 0, 0),
    (  0, true,  4,   1,    1,   9, 'token', 0, 0, 0),
    (  0, true,  5,   1,    1,   9, 'token', 0, 0, 0),
    (  0, true,  6,   1,    1,   9, 'token', 0, 0, 0),
    (  0, true,  2,   1,    1,   9, 'image', 0, 0, 0),
    (  0, true,  2,   1,    1,   9, 'token', 1, 0, 0),
    (  0, true,  2,   1,    1,   9, 'token', 0, 1, 0),
    (  0, true,  2,   1,    1,   9, 'token', 0, 0, 1),
    (  0, true,  2,   0,    1,   9, 'token', 0, 0, 0),
    (  0, true,  2,  50,    0,   9, 'token', 0, 0, 0)
  ) sample(secs,stream,request_type,output_tokens,duration_ms,first_token_ms,billing_mode,image_count,image_input_tokens,image_output_tokens)
)`

func TestChannelMonitorV2StreamPerformanceDistribution(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 56, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	rows, err := integrationDB.QueryContext(context.Background(), channelMonitorV2StreamFixture+channelMonitorV2StreamPerformanceSQL+" ORDER BY w.idx",
		pq.Array([]string{"openai", "gemini"}), pq.Array([]int64{9, 9}), pq.Array([]time.Time{start, start}), pq.Array([]time.Time{end, end}))
	require.NoError(t, err)
	defer rows.Close()
	var index int
	var stats channelMonitorV2StreamStats
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&index, &stats.avgTTFT, &stats.p50TPS))
	require.Equal(t, 1, index)
	require.Equal(t, 500.0, *stats.avgTTFT)
	// Full-request output speeds are 10, 60, 400, 1000 tok/s. The median
	// differs from both the weighted ratio and speeds after subtracting TTFT.
	require.Equal(t, 230.0, *stats.p50TPS)
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&index, &stats.avgTTFT, &stats.p50TPS))
	require.Equal(t, 2, index)
	require.Nil(t, stats.avgTTFT)
	require.Nil(t, stats.p50TPS)
	require.False(t, rows.Next())
	require.NoError(t, rows.Err())
}
