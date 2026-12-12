//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestAccountIntelligenceHistoryOnlyReturnsEnabledActiveOpenAI(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	now := time.Now().UTC().Truncate(time.Minute)
	enabled := sqlmock.NewRows([]string{"id", "all"}).AddRow(int64(7), true).AddRow(int64(8), true)
	mock.ExpectQuery(`SELECT a\.id,bool_or`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), `{"gpt-6.2-sol","gpt-6.2-astra"}`, sqlmock.AnyArg()).
		WillReturnRows(enabled)
	history := sqlmock.NewRows([]string{"account_id", "model", "checked_at", "status", "latency_ms", "started_at", "detail"}).
		AddRow(int64(8), IntelligenceModel, now.Add(-time.Minute), "yellow", int64(1200), now.Add(-5*time.Minute), "mismatch:secret").
		AddRow(int64(8), IntelligenceModel, now, "red", int64(30000), now.Add(-time.Minute), "capacity_busy:gate=private")
	mock.ExpectQuery(`FROM channel_monitor_account_fingerprints`).
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnRows(history)

	svc := NewChannelMonitorIntelligence(nil, nil, nil, nil, db, "http://127.0.0.1")
	defer svc.Stop()
	views, err := svc.AccountHistory(context.Background(), []int64{7, 8})
	require.NoError(t, err)
	// One view per account and model, ordered by account then model.
	require.Len(t, views, 4)
	require.Equal(t, int64(7), views[0].AccountID)
	require.Equal(t, IntelligenceModel, views[0].Model)
	require.Equal(t, "unknown", views[0].Uptime.Status)
	require.Empty(t, views[0].Uptime.Points)
	require.Equal(t, "gpt-6.2-astra", views[1].Model)
	require.Equal(t, "unknown", views[1].Uptime.Status)

	require.Equal(t, int64(8), views[2].AccountID)
	require.Equal(t, IntelligenceModel, views[2].Model)
	require.Equal(t, "red", views[2].Uptime.Status)
	require.Len(t, views[2].Uptime.Points, 2)
	require.Equal(t, "capacity_busy", views[2].Uptime.Points[1].Detail)
	require.Equal(t, now.Add(-time.Minute), views[2].Uptime.Points[1].WindowStart)
	require.Equal(t, "yellow", views[2].Uptime.Points[0].Status)
	require.Equal(t, "gpt-6.2-astra", views[3].Model)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAccountIntelligenceIndependentModelFallback(t *testing.T) {
	const astra = "gpt-6.3-astra"
	const sol62 = "gpt-6.2-sol"
	const astra62 = "gpt-6.2-astra"
	configured := []string{astra}
	for _, tc := range []struct {
		name                                 string
		independent                          bool
		available, configured, sampled, want []string
	}{
		{"independent dual", true, []string{sol62, astra62}, configured, nil, []string{sol62, astra62}},
		{"single supported", true, []string{astra62}, configured, nil, []string{astra62}},
		{"fully sampled does not occupy slot", true, []string{sol62, astra62}, configured, []string{sol62, astra62}, nil},
		{"partly sampled", true, []string{sol62, astra62}, configured, []string{sol62}, []string{astra62}},
		{"one supported already sampled", true, []string{sol62}, configured, []string{sol62}, nil},
		{"no public fallback", false, []string{sol62, astra62}, configured, nil, nil},
		{"current only", true, []string{sol62, astra62, astra}, configured, nil, []string{astra}},
		{"same window config change", true, []string{sol62, astra}, configured, []string{sol62}, []string{astra}},
		{"normal public", false, []string{astra}, configured, nil, []string{astra}},
		{"other single model unchanged", true, []string{sol62}, []string{astra62}, nil, nil},
		{"multiple unchanged", true, []string{sol62}, []string{astra, astra62}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapping := map[string]any{}
			for _, m := range tc.available {
				mapping[m] = m
			}
			a := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Credentials: map[string]any{"model_mapping": mapping}}
			require.Equal(t, tc.want, pendingAccountFingerprints(a, tc.configured, tc.sampled, tc.independent))
		})
	}
	require.Equal(t, []string{astra}, configured)
}

func TestAccountIntelligenceHistoryIndependentFallback(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	const current = "gpt-6.3-astra"
	const sol = "gpt-6.2-sol"
	const astra = "gpt-6.2-astra"
	cfg := &channelMonitorV2RepoStub{config: ChannelMonitorV2Config{FingerprintModels: []string{current}}}
	svc := NewChannelMonitorIntelligence(nil, cfg, nil, nil, db, "http://127.0.0.1")
	defer svc.Stop()
	now := time.Now().UTC().Truncate(time.Minute)
	enabled := sqlmock.NewRows([]string{"id", "all"}).AddRow(1, true).AddRow(2, true).AddRow(3, true).AddRow(4, false).AddRow(5, true)
	mock.ExpectQuery(`SELECT a\.id,bool_or`).WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), `{"gpt-6.3-astra"}`, sqlmock.AnyArg()).WillReturnRows(enabled)
	history := sqlmock.NewRows([]string{"account_id", "model", "checked_at", "status", "latency_ms", "started_at", "detail"}).
		AddRow(1, sol, now, "green", 1, now, "match:private").
		AddRow(1, astra, now, "red", 3, now, "timeout:private").
		AddRow(2, sol, now.Add(-30*time.Minute), "green", 3, now.Add(-30*time.Minute), "match:private").
		AddRow(3, sol, now.Add(-time.Minute), "green", 1, now.Add(-time.Minute), "match:private").
		AddRow(3, current, now, "yellow", 1, now, "mismatch:private").
		AddRow(4, sol, now, "green", 3, now, "match:private").
		AddRow(4, current, now, "red", 3, now, "timeout:private")
	mock.ExpectQuery("FROM channel_monitor_account_fingerprints").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnRows(history)
	views, err := svc.AccountHistory(context.Background(), []int64{1, 2, 3, 4, 5})
	require.NoError(t, err)
	require.Len(t, views, 6)
	for i, v := range views {
		require.Equal(t, []int64{1, 1, 2, 3, 4, 5}[i], v.AccountID)
		require.Equal(t, []string{sol, astra, sol, current, current, current}[i], v.Model)
		require.Equal(t, v.Model, v.Uptime.Model)
		require.Equal(t, []string{"green", "red", "stale", "yellow", "red", "unknown"}[i], v.Uptime.Status)
		require.NotContains(t, v.Uptime.Detail, "private")
	}
	require.Equal(t, []string{current}, cfg.config.FingerprintModels)
	require.NoError(t, mock.ExpectationsWereMet())
}
