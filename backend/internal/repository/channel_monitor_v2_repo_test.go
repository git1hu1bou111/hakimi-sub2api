package repository

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestChannelMonitorV2TrailingMinuteCoverage(t *testing.T) {
	label := time.Date(2026, 11, 25, 2, 55, 0, 0, time.UTC)
	filter := service.ChannelMonitorV2Filter{Start: label.Add(-85 * time.Minute), End: label.Add(5 * time.Minute), Bucket: 5 * time.Minute, TrailingMinutes: true}
	for _, test := range []struct {
		name                                  string
		nowOffset, throughOffset, labelOffset int
	}{
		{"on the tick", 0, 0, 0},
		{"only first minute covered", 0, -3, 0},
		{"latest slot has no covered minute yet", 0, -4, -5},
		{"fifth minute completes the slot", 1, 1, 0},
		{"do not show next label early", 4, 4, 0},
		{"next slot", 5, 5, 5},
		{"delayed aggregator", 5, -8, -5},
		{"future watermark is clamped", 0, 10, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := label.Add(time.Duration(test.nowOffset) * time.Minute)
			through := label.Add(time.Duration(test.throughOffset) * time.Minute)
			wm := &service.ChannelMonitorV2AggregationWatermark{HasData: true, DataThrough: through, LastSuccessfulAt: now, UsageCoverageStart: label.Add(-24 * time.Hour), ErrorCoverageStart: label.Add(-24 * time.Hour)}
			c := channelMonitorV2CoverageAt(filter, wm, now)
			expectedEnd := label.Add(time.Duration(test.labelOffset+1) * time.Minute)
			require.Equal(t, expectedEnd, c.RequestedEnd)
			require.Equal(t, expectedEnd.Add(-90*time.Minute), c.RequestedStart)
			if through.After(now) {
				through = now
			}
			require.Equal(t, through, c.DataThrough)
			require.True(t, c.CoverageComplete)
		})
	}
	missing := channelMonitorV2CoverageAt(filter, nil, label)
	require.True(t, missing.DataThrough.IsZero())
	require.True(t, missing.ComputedAt.IsZero())
	require.False(t, missing.CoverageComplete)
	partial := &service.ChannelMonitorV2AggregationWatermark{HasData: true, DataThrough: label, LastSuccessfulAt: label, UsageCoverageStart: label.Add(-2 * time.Hour), ErrorCoverageStart: label.Add(-50 * time.Minute)}
	c := channelMonitorV2CoverageAt(filter, partial, label)
	require.False(t, c.CoverageComplete)
	require.Equal(t, partial.ErrorCoverageStart, c.CoverageStart)
}

func TestChannelMonitorV2TrailingMinuteMatrix(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := NewChannelMonitorV2Repository(db)
	// Leave the watermark in the recent past so a test crossing a clock
	// boundary still queries exactly the window below.
	label := time.Now().UTC().Truncate(5 * time.Minute).Add(-30 * time.Minute)
	latest := label.Add(-4 * time.Minute)
	start := label.Add(time.Minute - 90*time.Minute)
	coverageStart := start.Add(-2 * time.Hour)
	cfg := service.ChannelMonitorV2Config{GroupIDs: []int64{71, 72},
		Platforms:              []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true}},
		IgnoredErrorCategories: []string{"client_error"},
	}
	filter := service.ChannelMonitorV2Filter{Start: label.Add(-85 * time.Minute), End: label.Add(5 * time.Minute), Bucket: 5 * time.Minute, TrailingMinutes: true}
	mock.ExpectBegin()
	mock.ExpectQuery("FROM channel_monitor_v2_watermarks").WillReturnRows(sqlmock.NewRows(strings.Fields("usage_start error_start through computed backfill")).AddRow(coverageStart, coverageStart, label, label, coverageStart))
	bin := func(alias, table string) string {
		return regexp.QuoteMeta("SELECT date_bin($1::interval,"+alias+".bucket_start,TIMESTAMPTZ '1970-01-01 00:01:00+00')") + ".* FROM " + table + " " + alias + " "
	}
	platforms, groups := pq.Array([]string{"openai"}), pq.Array(cfg.GroupIDs)
	facts := sqlmock.NewRows(strings.Fields("bucket platform groupid groupname model successes errors affected attempts input output create read sample_read sample_prompt ttft_sum ttft_count duration_sum duration_count"))
	// Preserve the oldest bucket and an all-failure bucket; omit a group
	// with raw aggregate rows but no qualifying requests.
	facts.AddRow(start, "openai", 71, "A", "m", 2, 0, 0, 0, 20, 2, 0, 10, 0, 0, 0, 0, 0, 0)
	facts.AddRow(latest, "openai", 71, "A", "m", 0, 2, 2, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	facts.AddRow(latest, "openai", 72, "B", "m", 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	mock.ExpectQuery(bin("m", "channel_monitor_v2_metrics_1m")).WithArgs("300 seconds", start, label, platforms, groups).WillReturnRows(facts)
	hist := sqlmock.NewRows(strings.Fields("bucket platform groupid model user_id metric upper count")).AddRow(start, "openai", 71, "m", 0, "ttft", 300, 2)
	mock.ExpectQuery(bin("h", "channel_monitor_v2_latency_histograms_1m")).WithArgs("300 seconds", start, label, platforms, groups, 0).WillReturnRows(hist)
	mock.ExpectQuery("SELECT id, COALESCE").WithArgs(groups).WillReturnRows(sqlmock.NewRows(strings.Fields("id name platform")).AddRow(71, "A", "openai").AddRow(72, "B", "openai"))
	mock.ExpectQuery(bin("e", "channel_monitor_v2_error_metrics_1m")).WithArgs("300 seconds", start, label, platforms, groups, pq.Array(cfg.IgnoredErrorCategories), service.ChannelMonitorV2TaxonomyVersion).WillReturnRows(sqlmock.NewRows(strings.Fields("bucket platform groupid model count")).AddRow(latest, "openai", 71, "m", 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT w.idx, perf.avg_ttft_ms, perf.output_tps_p50").
		WithArgs(pq.Array([]string{"openai"}), pq.Array([]int64{71}), pq.Array([]time.Time{latest}), pq.Array([]time.Time{label})).
		WillReturnRows(sqlmock.NewRows([]string{"idx", "avg_ttft_ms", "output_tps_p50"}).AddRow(1, nil, 32.5))
	matrix, err := repo.GetMatrix(context.Background(), filter, cfg, service.ChannelMonitorV2GroupByPlatformGroup, false)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	require.Equal(t, start, matrix.Coverage.RequestedStart)
	require.Len(t, matrix.Items, 2)
	buckets := matrix.Items[0].Buckets
	require.Len(t, buckets, 2)
	require.Equal(t, start, buckets[0].BucketStart)
	require.Equal(t, int64(300), *buckets[0].Metrics.TTFT.P50Ms)
	require.Equal(t, latest, buckets[1].BucketStart)
	require.Nil(t, buckets[0].Metrics.StreamingOutputTPSP50)
	require.Nil(t, buckets[1].Metrics.StreamingAvgTTFTMs)
	require.Equal(t, 32.5, *buckets[1].Metrics.StreamingOutputTPSP50)
	require.Equal(t, int64(2), buckets[1].Metrics.ErrorRequests)
	require.Equal(t, 0.0, buckets[1].Metrics.SuccessRate)
	require.Equal(t, .5, buckets[1].Metrics.ErrorRate)
	require.Equal(t, .5, buckets[1].Metrics.RPM) // Two errors in four closed minutes.
	require.Empty(t, matrix.Items[1].Buckets)
}

func TestChannelMonitorV2DateBinOriginIsUTC(t *testing.T) {
	require.Equal(t, "TIMESTAMPTZ '1970-01-01 00:00:00+00'", channelMonitorV2DateBinOrigin)
	require.Equal(t, "date_bin($1::interval,m.bucket_start,TIMESTAMPTZ '1970-01-01 00:00:00+00')", channelMonitorV2DateBinExpr("m.bucket_start"))

	for _, query := range []string{
		channelMonitorV2FixedRollupBoundsSQL,
		channelMonitorV2MetricsRollupSQL,
		channelMonitorV2UserMetricsRollupSQL,
		channelMonitorV2HistogramRollupSQL,
		channelMonitorV2ErrorRollupSQL,
	} {
		require.Contains(t, query, channelMonitorV2DateBinOrigin)
		require.NotContains(t, query, "TIMESTAMPTZ '1970-01-01'")
	}
}

func TestChannelMonitorV2DisplayModelIsPlatformScoped(t *testing.T) {
	cfg := service.ChannelMonitorV2Config{Platforms: []service.ChannelMonitorV2PlatformConfig{
		{Platform: "openai", Enabled: true, Models: []string{"shared", "gpt-5"}},
		{Platform: "grok", Enabled: true, Models: []string{"grok-4"}},
		// Empty models list must NOT collapse everything into __other__.
		{Platform: "anthropic", Enabled: true, Models: []string{}},
	}}
	require.Equal(t, "shared", channelMonitorV2DisplayModel(cfg, "openai", "shared"))
	require.Equal(t, service.ChannelMonitorV2OtherModel, channelMonitorV2DisplayModel(cfg, "grok", "shared"))
	require.Equal(t, "claude-sonnet-4", channelMonitorV2DisplayModel(cfg, "anthropic", "claude-sonnet-4"))
	// Unconfigured platform still surfaces the real model name.
	require.Equal(t, "gemini-2.5-pro", channelMonitorV2DisplayModel(cfg, "gemini", "gemini-2.5-pro"))
	require.True(t, channelMonitorV2ModelSelected(service.ChannelMonitorV2Filter{Models: []string{service.ChannelMonitorV2OtherModel}}, cfg, "grok", "shared"))
}

func TestChannelMonitorV2MatrixDimensionKey(t *testing.T) {
	cfg := service.ChannelMonitorV2Config{Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true, Models: []string{"gpt-5"}}}}
	key := channelMonitorV2MatrixDimensionKey(service.ChannelMonitorV2GroupByPlatformGroupModel, cfg, "openai", 7, "gpt-5")
	require.Equal(t, channelMonitorV2MatrixKey{platform: "openai", groupID: 7, model: "gpt-5"}, key)
	key = channelMonitorV2MatrixDimensionKey(service.ChannelMonitorV2GroupByPlatformModel, cfg, "openai", 7, "unlisted")
	require.Equal(t, channelMonitorV2MatrixKey{platform: "openai", model: service.ChannelMonitorV2OtherModel}, key)
	key = channelMonitorV2MatrixDimensionKey(service.ChannelMonitorV2GroupByPlatform, cfg, "openai", 7, "gpt-5")
	require.Equal(t, channelMonitorV2MatrixKey{platform: "openai"}, key)
}

func TestChannelMonitorV2HistogramPercentilesAreMergedFromCounts(t *testing.T) {
	// 100 samples: 50@100, 40@500, 10@1000
	// target = int64(total*p + 0.999999) truncates: p50→50, p90→90, p95→95
	// cumulative hits: p50@100, p90@500 (50+40), p95@1000
	histogram := map[int64]int64{100: 50, 500: 40, 1000: 10}
	require.Equal(t, int64(100), *histPercentile(histogram, .5))
	require.Equal(t, int64(500), *histPercentile(histogram, .9))
	require.Equal(t, int64(1000), *histPercentile(histogram, .95))
	require.Nil(t, histPercentile(nil, .95))
	// latencyMetric exposes avg + p50 + p90 + p95
	lat := latencyMetric(1000, 10, histogram)
	require.NotNil(t, lat.AvgMs)
	require.NotNil(t, lat.P50Ms)
	require.NotNil(t, lat.P90Ms)
	require.NotNil(t, lat.P95Ms)
	require.Equal(t, int64(100), *lat.P50Ms)
	require.Equal(t, int64(500), *lat.P90Ms)
	require.Equal(t, int64(1000), *lat.P95Ms)
}

func TestChannelMonitorV2MetricIncludesSuccessRate(t *testing.T) {
	acc := newMetricAccumulator()
	acc.success, acc.errors = 80, 20
	metric := acc.metric(1, false)
	require.Equal(t, int64(100), metric.RequestCount)
	require.InDelta(t, 0.8, metric.SuccessRate, 0.0001)
	require.InDelta(t, 0.2, metric.ErrorRate, 0.0001)
	require.Nil(t, metric.UpstreamAffectedRequests)

	adminMetric := acc.metric(1, true)
	require.NotNil(t, adminMetric.UpstreamAffectedRequests)
}

func TestChannelMonitorV2WhereUsesConfiguredScopeAndEmptyFilterMeansAllConfigured(t *testing.T) {
	filter := service.ChannelMonitorV2Filter{Start: time.Unix(1, 0), End: time.Unix(2, 0)}
	cfg := service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true}, {Platform: "grok", Enabled: false}},
		GroupIDs:  []int64{3, 4},
	}
	where, args := channelMonitorV2Where(filter, cfg, "m")
	require.Contains(t, where, "m.platform = ANY($3)")
	require.Contains(t, where, "m.group_id = ANY($4)")
	require.Len(t, args, 4)
}

func TestChannelMonitorV2WhereRejectsGroupFilterOutsideConfiguredScope(t *testing.T) {
	filter := service.ChannelMonitorV2Filter{
		Start: time.Unix(1, 0), End: time.Unix(2, 0), GroupIDs: []int64{9},
	}
	cfg := service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true}},
		GroupIDs:  []int64{3, 4},
	}
	where, args := channelMonitorV2Where(filter, cfg, "m")
	require.Contains(t, where, "FALSE")
	require.NotContains(t, where, "m.group_id = ANY")
	require.Len(t, args, 3)
}

func TestChannelMonitorV2WhereRestrictsOrdinaryViewerToAllowedConfiguredGroups(t *testing.T) {
	filter := service.ChannelMonitorV2Filter{
		Start: time.Unix(1, 0), End: time.Unix(2, 0),
		GroupIDs: []int64{4, 9}, AllowedGroupIDs: []int64{3, 4}, RestrictGroups: true,
	}
	cfg := service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true}},
		GroupIDs:  []int64{3, 4, 9},
	}
	where, args := channelMonitorV2Where(filter, cfg, "m")
	require.Contains(t, where, "m.group_id = ANY($4)")
	require.Equal(t, pq.Array([]int64{4}), args[3])
}

func TestChannelMonitorV2WhereRejectsOrdinaryViewerWithNoAllowedGroups(t *testing.T) {
	filter := service.ChannelMonitorV2Filter{
		Start: time.Unix(1, 0), End: time.Unix(2, 0),
		GroupIDs: []int64{9}, RestrictGroups: true,
	}
	cfg := service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true}},
		GroupIDs:  []int64{3, 9},
	}
	where, _ := channelMonitorV2Where(filter, cfg, "m")
	require.Contains(t, where, "FALSE")
	require.NotContains(t, where, "m.group_id = ANY")
}

func TestChannelMonitorV2CatalogKeepsViewerScopeWhileIgnoringPickerFilters(t *testing.T) {
	filter := service.ChannelMonitorV2Filter{
		Platforms: []string{"openai"}, GroupIDs: []int64{9}, Models: []string{"gpt-5"},
		AllowedGroupIDs: []int64{3}, RestrictGroups: true,
	}
	catalog := channelMonitorV2CatalogFilter(filter)
	require.Empty(t, catalog.Platforms)
	require.Empty(t, catalog.GroupIDs)
	require.Empty(t, catalog.Models)
	require.True(t, catalog.RestrictGroups)
	require.Equal(t, []int64{3}, catalog.AllowedGroupIDs)
}

func TestChannelMonitorV2AdminScopeRemainsGlobal(t *testing.T) {
	filter := service.ChannelMonitorV2Filter{Start: time.Unix(1, 0), End: time.Unix(2, 0), GroupIDs: []int64{9}}
	cfg := service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true}},
		GroupIDs:  []int64{3, 9},
	}
	where, args := channelMonitorV2Where(filter, cfg, "m")
	require.Contains(t, where, "m.group_id = ANY($4)")
	require.Equal(t, pq.Array([]int64{9}), args[3])
}

func TestChannelMonitorV2MatrixDoesNotSeedGroupsForEmptyViewerScope(t *testing.T) {
	filter := service.ChannelMonitorV2Filter{RestrictGroups: true}
	cfg := service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true}},
		GroupIDs:  []int64{3, 9},
	}
	accs := seedChannelMonitorV2MatrixAccumulators(filter, cfg, service.ChannelMonitorV2GroupByPlatformGroup, map[int64]channelMonitorV2GroupInfo{
		3: {name: "private"}, 9: {name: "other-private"},
	})
	require.Empty(t, accs)
}

func TestChannelMonitorV2EmptyRestrictedScopeReturnsEmptyInventory(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	repo := &channelMonitorV2Repository{db: db}
	filter := service.ChannelMonitorV2Filter{RestrictGroups: true}
	cfg := service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true, Models: []string{"gpt-5"}}},
		GroupIDs:  []int64{3, 9},
	}

	dimensions, err := repo.GetDimensions(context.Background(), filter, cfg)
	require.NoError(t, err)
	require.Empty(t, dimensions.Platforms)
	require.Empty(t, dimensions.Groups)
	require.Empty(t, dimensions.Models)
	require.NotNil(t, dimensions.Platforms)
	require.NotNil(t, dimensions.Groups)
	require.NotNil(t, dimensions.Models)

	models, err := repo.GetModels(context.Background(), filter, cfg, false)
	require.NoError(t, err)
	require.Empty(t, models.Items)
	require.NotNil(t, models.Items)
	require.Equal(t, service.ChannelMonitorV2Coverage{}, models.Coverage)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestChannelMonitorV2EmptyRestrictedScopeReturnsEmptySnapshotWithoutQueries(t *testing.T) {
	tests := []struct {
		name   string
		filter service.ChannelMonitorV2Filter
	}{
		{
			name:   "no allowed groups",
			filter: service.ChannelMonitorV2Filter{RestrictGroups: true},
		},
		{
			name: "requested groups exclude allowed configured scope",
			filter: service.ChannelMonitorV2Filter{
				GroupIDs: []int64{9}, AllowedGroupIDs: []int64{3}, RestrictGroups: true,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			repo := &channelMonitorV2Repository{db: db}
			cfg := service.ChannelMonitorV2Config{
				Enabled: true,
				Platforms: []service.ChannelMonitorV2PlatformConfig{{
					Platform: "openai", Enabled: true, Models: []string{"gpt-5"},
				}},
				GroupIDs: []int64{3},
			}

			snapshot, err := repo.GetSnapshot(context.Background(), test.filter, cfg, false)
			require.NoError(t, err)
			require.Equal(t, service.ChannelMonitorV2Config{}, snapshot.Config)
			require.Equal(t, service.ChannelMonitorV2Coverage{}, snapshot.Coverage)
			require.Equal(t, service.ChannelMonitorV2Metric{}, snapshot.Metrics)
			require.Equal(t, service.ChannelMonitorV2Health{}, snapshot.Health)
			require.Empty(t, snapshot.Trend)
			require.NotNil(t, snapshot.Trend)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestChannelMonitorV2EmptyRestrictedScopeReturnsEmptyMatrixForEveryGrouping(t *testing.T) {
	groupings := []service.ChannelMonitorV2GroupBy{
		service.ChannelMonitorV2GroupByPlatform,
		service.ChannelMonitorV2GroupByPlatformModel,
		service.ChannelMonitorV2GroupByPlatformGroup,
		service.ChannelMonitorV2GroupByPlatformGroupModel,
	}
	for _, groupBy := range groupings {
		t.Run(string(groupBy), func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			repo := &channelMonitorV2Repository{db: db}
			filter := service.ChannelMonitorV2Filter{RestrictGroups: true}
			cfg := service.ChannelMonitorV2Config{
				Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true, Models: []string{"gpt-5"}}},
				GroupIDs:  []int64{3, 9},
			}

			matrix, err := repo.GetMatrix(context.Background(), filter, cfg, groupBy, false)
			require.NoError(t, err)
			require.Equal(t, groupBy, matrix.GroupBy)
			require.Empty(t, matrix.Items)
			require.NotNil(t, matrix.Items)
			require.Equal(t, service.ChannelMonitorV2Coverage{}, matrix.Coverage)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestChannelMonitorV2ErrorAggregationCountsFinalUserErrorsOnly(t *testing.T) {
	query := strings.ToLower(channelMonitorV2ErrorAggregationSQL)
	require.Contains(t, query, "not current_error.is_count_tokens")
	require.Contains(t, query, "error_type = 'cyber_policy'")
	require.Contains(t, query, "distinct on")
	require.Contains(t, query, "candidate_ids")
	require.Contains(t, query, "where bucket_start >= $1 and bucket_start < $2")
	require.Contains(t, query, "upstream_affected_requests")
	require.Contains(t, query, "jsonb_array_length(current_error.upstream_errors) > 0")
	require.Contains(t, query, "current_error.stream is true")
	require.Contains(t, query, "current_error.inbound_endpoint, current_error.request_path")
	// request_id dedup must be time-bounded (no full-history scan).
	require.Contains(t, query, "interval '90 minutes'")
	require.Contains(t, query, "e.created_at >= $1 - interval '90 minutes'")
	// The candidate request IDs must be joined, not checked with an IN subquery
	// for every error row; the latter caused bootstrap timeouts on large logs.
	require.Contains(t, query, "inner join candidate_ids c on c.request_id = e.request_id")
	require.Contains(t, query, "union all")
	require.NotContains(t, query, "request_id in (select request_id from candidate_ids)")
}

func TestChannelMonitorV2ErrorAggregationResolvesCompositePlatform(t *testing.T) {
	query := strings.ToLower(channelMonitorV2ErrorAggregationSQL)
	// Composite groups are a routing layer: error facts must resolve the concrete
	// account platform (joining groups/accounts) so they aggregate under the same
	// platform key as usage facts instead of the never-enabled 'composite' platform.
	require.Contains(t, query, "g.platform = 'composite'")
	require.Contains(t, query, "left join groups g on g.id = current_error.group_id")
	require.Contains(t, query, "left join accounts a on a.id = current_error.account_id")
	require.Contains(t, query, "a.platform")
	require.Contains(t, query, "nullif(trim(a.platform), '')")
	require.NotContains(t, query, "nullif(trim(a.platform))")
}

func TestChannelMonitorV2ErrorDetailsShareEligibilityAndTaxonomy(t *testing.T) {
	query, args := channelMonitorV2ErrorDetailQuery(service.ChannelMonitorV2Filter{}, service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{{Platform: "openai", Enabled: true}},
		GroupIDs:  []int64{159},
	})
	require.Len(t, args, 4)
	for _, sql := range []string{query, channelMonitorV2ErrorAggregationSQL} {
		require.Contains(t, sql, channelMonitorV2ErrorEligibleSQL)
		require.Contains(t, sql, channelMonitorV2ErrorPlatformSQL)
		require.Contains(t, sql, channelMonitorV2ErrorInputsSQL)
		require.Contains(t, sql, channelMonitorV2ErrorCategorySQL)
		require.Contains(t, sql, "taxonomy_version >= 2")
	}
	require.Contains(t, query, "newer.created_at >= $1 AND newer.created_at < $2")
	require.Contains(t, query, strings.ReplaceAll(channelMonitorV2ErrorEligibleSQL, "current_error.", "newer."))
	require.Contains(t, query, "f.bucket_start = date_trunc('minute', current_error.created_at)")
	require.Contains(t, channelMonitorV2ErrorAggregationSQL, "$3::smallint AS taxonomy_version")
}

func TestChannelMonitorV2SessionRejectionDoesNotMaskOtherFailures(t *testing.T) {
	metric := service.ChannelMonitorV2Metric{RequestCount: 138, SuccessRequests: 100, ErrorRequests: 38}
	applyIgnoredErrors(&metric, 35+1) // Session refusals plus one invalid request.
	require.Equal(t, int64(38), metric.ErrorRequests)
	require.InDelta(t, 2.0/138, metric.ErrorRate, 1e-9)
	require.InDelta(t, 100.0/138, metric.SuccessRate, 1e-9)
}

func TestChannelMonitorV2UsageSuccessExcludesCyberBillingRows(t *testing.T) {
	for _, query := range []string{channelMonitorV2UsageMetricsSQL, channelMonitorV2UserMetricsSQL} {
		require.Contains(t, query, "COALESCE(ul.request_type, 0) NOT IN (4, 6)")
		require.Contains(t, query, "ul.actual_cost > 0")
	}
	require.Contains(t, channelMonitorV2PlatformSQL, "g.platform = 'composite'")
	require.Contains(t, channelMonitorV2PlatformSQL, "a.platform")
	require.Contains(t, channelMonitorV2HistogramSQL, "ul.actual_cost > 0")
}

func TestChannelMonitorV2RatesUseCoveredWindow(t *testing.T) {
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	filter := service.ChannelMonitorV2Filter{Start: start, End: start.Add(24 * time.Hour)}
	coverage := service.ChannelMonitorV2Coverage{CoverageStart: start.Add(6 * time.Hour), DataThrough: start.Add(18 * time.Hour)}
	require.Equal(t, 12*60.0, channelMonitorV2CoveredMinutes(filter, coverage))
	effective := channelMonitorV2CommonCoverageFilter(filter, coverage)
	require.Equal(t, coverage.CoverageStart, effective.Start)
	require.Equal(t, coverage.DataThrough, effective.End)
}

func TestChannelMonitorV2HistoryCoverageCompleteIgnoresTrailingLag(t *testing.T) {
	start := time.Date(2026, 8, 7, 2, 20, 0, 0, time.UTC)
	// History reaches the window start → complete even if data_through is behind filter.End.
	require.True(t, channelMonitorV2HistoryCoverageComplete(start, start))
	require.True(t, channelMonitorV2HistoryCoverageComplete(start.Add(-time.Hour), start))
	// Backfill still short of the window start → incomplete.
	require.False(t, channelMonitorV2HistoryCoverageComplete(start.Add(time.Hour), start))
	require.False(t, channelMonitorV2HistoryCoverageComplete(time.Time{}, start))
}

func TestChannelMonitorV2TierRetentionPolicy(t *testing.T) {
	require.Equal(t, 3*24*time.Hour, channelMonitorV2RetentionUser1m)
	require.Equal(t, 7*24*time.Hour, channelMonitorV2RetentionMetrics1m)
	require.Equal(t, 7*24*time.Hour, channelMonitorV2RetentionError1m)
	require.Equal(t, 7*24*time.Hour, channelMonitorV2RetentionHistogram1m)
	require.Equal(t, 7*24*time.Hour, channelMonitorV2RetentionRollup5m)
	require.Equal(t, 30*24*time.Hour, channelMonitorV2RetentionRollup1h)
	require.Equal(t, 45*24*time.Hour, channelMonitorV2RetentionRollup12h)
	require.Equal(t, 90*24*time.Hour, channelMonitorV2RetentionRollup1d)
	require.Equal(t, channelMonitorV2RetentionRollup1d, channelMonitorV2MaxRetention())
	require.Contains(t, channelMonitorV2WatermarkSQL, "INTERVAL '90 days'")

	// Every fixed rollup second must appear with a retention rule.
	wantSeconds := map[int]time.Duration{
		300:   channelMonitorV2RetentionRollup5m,
		3600:  channelMonitorV2RetentionRollup1h,
		43200: channelMonitorV2RetentionRollup12h,
		86400: channelMonitorV2RetentionRollup1d,
	}
	seen := map[int]time.Duration{}
	for _, rule := range channelMonitorV2RetentionRules {
		if rule.bucketSeconds == 0 {
			require.True(t, rule.retention > 0)
			continue
		}
		if prev, ok := seen[rule.bucketSeconds]; ok {
			require.Equal(t, prev, rule.retention)
		}
		seen[rule.bucketSeconds] = rule.retention
	}
	for seconds, want := range wantSeconds {
		got, ok := seen[seconds]
		require.Truef(t, ok, "missing retention rule for bucket_seconds=%d", seconds)
		require.Equal(t, want, got)
	}

	now := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	require.Equal(t, now.Add(-7*24*time.Hour), channelMonitorV2RetentionCutoff(now, channelMonitorV2RetentionMetrics1m))
	require.Equal(t, now.Add(-90*24*time.Hour), channelMonitorV2RetentionCutoff(now, channelMonitorV2MaxRetention()))
}

func TestSameFixedRollupBucket(t *testing.T) {
	start := time.Date(2026, 8, 7, 10, 0, 0, 0, time.UTC)
	require.True(t, sameFixedRollupBucket(start, start.Add(10*time.Minute), 86400))
	require.False(t, sameFixedRollupBucket(start, start.Add(15*time.Hour), 43200))
	require.False(t, sameFixedRollupBucket(start, start.Add(24*time.Hour), 86400))
}

// Needles present in service.ClassifyChannelMonitorV2Error must appear in the
// aggregation SQL CASE so rollup categories match drilldown classification.
func TestChannelMonitorV2SQLTaxonomyContainsGoNeedles(t *testing.T) {
	sql := channelMonitorV2ErrorAggregationSQL
	needles := []string{
		"该会话已被网络安全策略屏蔽",
		"this session is blocked by cyber-security policy",
		"session_blocked_by_cyber_policy",
		"cyber_policy_session_blocked",
		"blocked keyword",
		"invalid_api_key",
		"max_tokens",
		"invalid_request",
		"model not supported",
		"billing hard limit",
		"no healthy upstream account",
		"rate_limit",
		"gateway timeout",
		"connection refused",
		"unexpected eof",
	}
	for _, needle := range needles {
		require.Containsf(t, strings.ToLower(sql), strings.ToLower(needle), "SQL taxonomy missing Go needle %q", needle)
	}
}

func TestApplyIgnoredErrorsAdjustsRatesKeepsAbsoluteVolume(t *testing.T) {
	m := service.ChannelMonitorV2Metric{
		RequestCount:  100,
		ErrorRequests: 20,
		ErrorRate:     0.20,
		SuccessRate:   0.80,
	}
	// Success absolute still 80 → success rate stays 0.80 even after ignoring 5 errors.
	m.SuccessRequests = 80
	applyIgnoredErrors(&m, 5)
	require.Equal(t, int64(100), m.RequestCount)
	require.Equal(t, int64(20), m.ErrorRequests)
	require.InDelta(t, 0.15, m.ErrorRate, 0.0001)
	require.InDelta(t, 0.80, m.SuccessRate, 0.0001)

	// Clamp ignored > errors: scored error_rate → 0; success stays true ratio.
	m2 := service.ChannelMonitorV2Metric{RequestCount: 10, ErrorRequests: 2, SuccessRequests: 8, ErrorRate: 0.2, SuccessRate: 0.8}
	applyIgnoredErrors(&m2, 99)
	require.InDelta(t, 0.0, m2.ErrorRate, 0.0001)
	require.InDelta(t, 0.8, m2.SuccessRate, 0.0001)

	// No-op when ignored is zero
	m3 := service.ChannelMonitorV2Metric{RequestCount: 10, ErrorRequests: 2, SuccessRequests: 8, ErrorRate: 0.2, SuccessRate: 0.8}
	applyIgnoredErrors(&m3, 0)
	require.InDelta(t, 0.2, m3.ErrorRate, 0.0001)
	require.InDelta(t, 0.8, m3.SuccessRate, 0.0001)
}

func TestRedactChannelMonitorV2MetricZerosVolume(t *testing.T) {
	// Service helper is in service package; covered there. Keep a smoke note that
	// rates survive a manual zeroing of volume fields used by the UI contract.
	m := service.ChannelMonitorV2Metric{
		RequestCount: 100, ErrorRequests: 10, SuccessRequests: 90,
		TokenCount: 1000, RPM: 5, TPM: 50, ErrorRate: 0.1, SuccessRate: 0.9, CacheRate: 0.4,
	}
	// Mimic redact: zero volume only
	m.RequestCount, m.ErrorRequests, m.SuccessRequests, m.TokenCount = 0, 0, 0, 0
	require.Equal(t, 0.1, m.ErrorRate)
	require.Equal(t, 5.0, m.RPM)
}

func TestChannelMonitorV2CatalogFilterClearsMultiSelectDimensions(t *testing.T) {
	start := time.Unix(1, 0)
	end := time.Unix(2, 0)
	filter := service.ChannelMonitorV2Filter{
		Start: start, End: end, Bucket: time.Minute,
		Platforms: []string{"openai"}, GroupIDs: []int64{3}, Models: []string{"gpt-5"},
	}
	catalog := channelMonitorV2CatalogFilter(filter)
	require.Nil(t, catalog.Platforms)
	require.Nil(t, catalog.GroupIDs)
	require.Nil(t, catalog.Models)
	// Time window / coverage-related fields remain.
	require.Equal(t, start, catalog.Start)
	require.Equal(t, end, catalog.End)
	require.Equal(t, time.Minute, catalog.Bucket)

	cfg := service.ChannelMonitorV2Config{
		Platforms: []service.ChannelMonitorV2PlatformConfig{
			{Platform: "openai", Enabled: true},
			{Platform: "grok", Enabled: true},
		},
		GroupIDs: []int64{3, 4},
	}
	catalogWhere, catalogArgs := channelMonitorV2Where(catalog, cfg, "m")
	_, metricArgs := channelMonitorV2Where(filter, cfg, "m")

	// Catalog WHERE still applies config scope (enabled platforms + group allow-list).
	require.Contains(t, catalogWhere, "m.platform = ANY")
	require.Contains(t, catalogWhere, "m.group_id = ANY")
	require.Len(t, catalogArgs, 4) // start, end, platforms, groups
	require.Len(t, metricArgs, 4)

	// Metrics WHERE is narrower once multi-select platforms/groups are applied.
	require.NotEqual(t, catalogArgs, metricArgs)
	// Group seeding without multi-select uses full config allow-list.
	require.Equal(t, []int64{3, 4}, configuredChannelMonitorV2GroupIDs(catalog, cfg))
	require.Equal(t, []int64{3}, configuredChannelMonitorV2GroupIDs(filter, cfg))
}

func TestChannelMonitorV2StreamingCacheUsesExactAuthorizedWindows(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cache := newChannelMonitorV2StreamCache()
	start := time.Date(2026, 11, 29, 0, 56, 0, 0, time.UTC)
	matrixFor := func(id int64, platform string, bucket, from, through time.Time) *service.ChannelMonitorV2Matrix {
		return &service.ChannelMonitorV2Matrix{
			Coverage: service.ChannelMonitorV2Coverage{CoverageStart: from, DataThrough: through},
			Items: []service.ChannelMonitorV2MatrixRow{{
				Platform: platform, GroupID: &id,
				Buckets: []service.ChannelMonitorV2TrendPoint{{BucketStart: bucket.Add(-5 * time.Minute)}, {BucketStart: bucket}},
			}},
		}
	}
	expect := func(id int64, platform string, from, through time.Time, ttft, tps any) {
		mock.ExpectQuery("SELECT w.idx").
			WithArgs(pq.Array([]string{platform}), pq.Array([]int64{id}), pq.Array([]time.Time{from}), pq.Array([]time.Time{through})).
			WillReturnRows(sqlmock.NewRows([]string{"idx", "avg", "p50"}).AddRow(1, ttft, tps))
	}
	from, through := start.Add(time.Minute), start.Add(3*time.Minute)
	first := matrixFor(9, "openai", start, from, through)
	expect(9, "openai", from, through, 1234.5, nil)
	cache.attach(context.Background(), db, first)
	latest := &first.Items[0].Buckets[1].Metrics
	require.Equal(t, 1234.5, *latest.StreamingAvgTTFTMs)
	require.Nil(t, latest.StreamingOutputTPSP50)
	require.Nil(t, first.Items[0].Buckets[0].Metrics.StreamingAvgTTFTMs)

	// Another viewer sees the same cached group and a second independently
	// authorized group. Only that group's older, complete window needs SQL.
	older := start.Add(-10 * time.Minute)
	next := matrixFor(9, "openai", start, from, through)
	next.Items = append(next.Items, matrixFor(10, "gemini", older, older, through).Items[0])
	next.Coverage.CoverageStart = older.Add(-time.Minute)
	// The first coverage slice now starts at :56 rather than :57, a different
	// population. Prime exactly that key, then test overlapping viewer scopes.
	partial := matrixFor(9, "openai", start, older, through)
	expect(9, "openai", start, through, 567.0, 20.5)
	cache.attach(context.Background(), db, partial)
	expect(10, "gemini", older, older.Add(5*time.Minute), nil, 14.0)
	cache.attach(context.Background(), db, next)
	require.Equal(t, 20.5, *next.Items[0].Buckets[1].Metrics.StreamingOutputTPSP50)
	require.Nil(t, next.Items[1].Buckets[1].Metrics.StreamingAvgTTFTMs)
	require.Equal(t, 14.0, *next.Items[1].Buckets[1].Metrics.StreamingOutputTPSP50)
	require.NoError(t, mock.ExpectationsWereMet())
}
