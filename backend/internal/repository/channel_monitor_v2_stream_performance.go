package repository

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"golang.org/x/sync/semaphore"
)

// Each lateral aggregate uses the (group_id, created_at) index for just the
// five minutes (or covered portion) displayed for that group. Older points
// for quieter groups can thus be fetched in the same round trip.
const channelMonitorV2StreamPerformanceSQL = `
SELECT w.idx, perf.avg_ttft_ms, perf.output_tps_p50
FROM unnest($1::text[], $2::bigint[], $3::timestamptz[], $4::timestamptz[])
  WITH ORDINALITY AS w(platform, group_id, since, until, idx)
CROSS JOIN LATERAL (
  SELECT AVG(ul.first_token_ms) FILTER (WHERE ul.first_token_ms > 0) AS avg_ttft_ms,
         percentile_cont(0.5) WITHIN GROUP (
           ORDER BY ul.output_tokens::double precision * 1000 / NULLIF(ul.duration_ms, 0)
         ) AS output_tps_p50
  FROM usage_logs ul
  JOIN groups g ON g.id = ul.group_id
  LEFT JOIN accounts a ON a.id = ul.account_id
  WHERE ul.group_id = w.group_id AND ul.created_at >= w.since AND ul.created_at < w.until
    AND ` + channelMonitorV2PlatformSQL + ` = w.platform
    AND ul.stream IS TRUE AND COALESCE(ul.request_type, 0) NOT IN (4, 5, 6)
    AND ul.output_tokens > 0 AND ul.duration_ms > 0
    AND COALESCE(ul.billing_mode, 'token') <> 'image'
    AND COALESCE(ul.image_count, 0) = 0 AND COALESCE(ul.image_input_tokens, 0) = 0
    AND COALESCE(ul.image_output_tokens, 0) = 0
) perf`

type channelMonitorV2StreamWindow struct {
	platform   string
	groupID    int64
	start, end time.Time
}

type channelMonitorV2StreamStats struct {
	avgTTFT, p50TPS *float64
}

type channelMonitorV2StreamEntry struct {
	stats   channelMonitorV2StreamStats
	expires time.Time
}

type channelMonitorV2StreamCache struct {
	gate    *semaphore.Weighted
	entries map[channelMonitorV2StreamWindow]channelMonitorV2StreamEntry
}

func newChannelMonitorV2StreamCache() *channelMonitorV2StreamCache {
	return &channelMonitorV2StreamCache{gate: semaphore.NewWeighted(1), entries: make(map[channelMonitorV2StreamWindow]channelMonitorV2StreamEntry)}
}

func (c *channelMonitorV2StreamCache) attach(ctx context.Context, db *sql.DB, matrix *service.ChannelMonitorV2Matrix) {
	// Only consider rows already authorized and emitted by the matrix query.
	// A filtered model view is never enriched with measurements from the whole group.
	targets := make(map[channelMonitorV2StreamWindow]*service.ChannelMonitorV2Metric)
	for i := range matrix.Items {
		row := &matrix.Items[i]
		if row.GroupID == nil || len(row.Buckets) == 0 {
			continue
		}
		latest := &row.Buckets[len(row.Buckets)-1]
		start, end := latest.BucketStart, latest.BucketStart.Add(5*time.Minute)
		if start.Before(matrix.Coverage.CoverageStart) {
			start = matrix.Coverage.CoverageStart
		}
		if end.After(matrix.Coverage.DataThrough) {
			end = matrix.Coverage.DataThrough
		}
		if start.Before(end) {
			targets[channelMonitorV2StreamWindow{row.Platform, *row.GroupID, start.UTC(), end.UTC()}] = &latest.Metrics
		}
	}
	if len(targets) == 0 {
		return
	}
	// Concurrent viewers share cached measurements, even when their allowed
	// group sets overlap only partially. Limit optional work on the read path.
	queryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := c.gate.Acquire(queryCtx, 1); err != nil {
		return
	}
	defer c.gate.Release(1)
	now := time.Now()
	for key, entry := range c.entries {
		if !entry.expires.After(now) {
			delete(c.entries, key)
		}
	}
	var missing []channelMonitorV2StreamWindow
	for key, target := range targets {
		if entry, ok := c.entries[key]; ok {
			target.StreamingAvgTTFTMs = entry.stats.avgTTFT
			target.StreamingOutputTPSP50 = entry.stats.p50TPS
		} else {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return
	}
	stats, err := queryChannelMonitorV2StreamPerformance(queryCtx, db, missing)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("channel monitor streaming performance unavailable", "error", err)
			// A slow database should not trigger an immediate retry per viewer.
			for _, key := range missing {
				c.entries[key] = channelMonitorV2StreamEntry{expires: now.Add(10 * time.Second)}
			}
		}
		return
	}
	for i, key := range missing {
		c.entries[key] = channelMonitorV2StreamEntry{stats: stats[i], expires: now.Add(time.Minute)}
		targets[key].StreamingAvgTTFTMs = stats[i].avgTTFT
		targets[key].StreamingOutputTPSP50 = stats[i].p50TPS
	}
}

func queryChannelMonitorV2StreamPerformance(ctx context.Context, db *sql.DB, windows []channelMonitorV2StreamWindow) ([]channelMonitorV2StreamStats, error) {
	var platforms []string
	var groups []int64
	var starts, ends []time.Time
	for _, window := range windows {
		platforms = append(platforms, window.platform)
		groups = append(groups, window.groupID)
		starts = append(starts, window.start)
		ends = append(ends, window.end)
	}
	rows, err := db.QueryContext(ctx, channelMonitorV2StreamPerformanceSQL, pq.Array(platforms), pq.Array(groups), pq.Array(starts), pq.Array(ends))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]channelMonitorV2StreamStats, len(windows))
	for rows.Next() {
		var index int
		var stats channelMonitorV2StreamStats
		if err := rows.Scan(&index, &stats.avgTTFT, &stats.p50TPS); err != nil {
			return nil, err
		}
		if index < 1 || index > len(result) {
			return nil, fmt.Errorf("unexpected streaming performance window index %d", index)
		}
		result[index-1] = stats
	}
	return result, rows.Err()
}
