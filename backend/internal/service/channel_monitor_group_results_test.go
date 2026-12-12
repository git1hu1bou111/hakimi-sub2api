//go:build unit

package service

import (
	"context"
	"github.com/DATA-DOG/go-sqlmock"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIntelligenceGroupFromAccountSamples(t *testing.T) {
	now := time.Date(2026, 12, 11, 3, 5, 20, 0, time.UTC)
	sample := func(status string, offset time.Duration) IntelligencePoint {
		return IntelligencePoint{CheckedAt: now.Add(offset), Status: status, LatencyMs: 2500, Detail: "timeout"}
	}
	for _, tc := range []struct {
		name           string
		points         []IntelligencePoint
		members        int
		status, detail string
	}{
		{"mixed", []IntelligencePoint{sample("green", 0), sample("yellow", -time.Second)}, 2, "green", "mixed"},
		{"capacity", []IntelligencePoint{{CheckedAt: now, Status: "red", Detail: "capacity_busy:gate=concurrency"}}, 1, "red", "capacity_busy"},
		{"timeout", []IntelligencePoint{sample("red", 0)}, 1, "red", "timeout"},
		{"all pass", []IntelligencePoint{sample("green", 0), sample("green", -time.Second)}, 2, "green", "account_fingerprint_match"},
		{"one correct in pool", []IntelligencePoint{sample("green", 0), sample("red", -time.Second)}, 4, "green", "partial"},
		{"whole rotation answered wrong", []IntelligencePoint{sample("yellow", 0), sample("yellow", -3*time.Second)}, 2, "yellow", "all_accounts_fingerprint_mismatch"},
		{"missing member", []IntelligencePoint{sample("yellow", 0)}, 2, "red", "partial"},
		{"transport is unscored", []IntelligencePoint{sample("yellow", -time.Second), sample("red", 0)}, 2, "red", "partial"},
		{"old green cannot be recounted", []IntelligencePoint{sample("yellow", 0), sample("green", -time.Minute)}, 2, "red", "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := summarizeAccountIntelligence(tc.points, tc.members, nil)
			require.True(t, ok)
			require.Equal(t, tc.status, p.Status)
			require.Equal(t, tc.detail, p.Detail)
			require.Equal(t, now, p.CheckedAt)
			require.Equal(t, tc.members, p.Expected)
			require.Equal(t, tc.members, p.Passed+p.Failed+p.Unavailable)
			_, ok = summarizeAccountIntelligence(tc.points, tc.members, &p)
			require.False(t, ok, "a refresh must not credit the same source samples again")
		})
	}
	_, ok := summarizeAccountIntelligence(nil, 1, nil)
	require.False(t, ok)
}

type fingerprintResultRepo struct {
	IntelligenceRepository
	saved []IntelligencePoint
}

func (r *fingerprintResultRepo) Save(_ context.Context, _ string, _ int64, p IntelligencePoint) error {
	r.saved = append(r.saved, p)
	return nil
}

func TestIntelligenceSnapshotLateCompletionAndNoMembers(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	repo := &fingerprintResultRepo{}
	svc := NewChannelMonitorIntelligence(repo, nil, nil, nil, db, "")
	defer svc.Stop()
	start := time.Date(2026, 12, 12, 3, 41, 0, 0, time.UTC)
	read := func(at time.Duration, n int, rows ...IntelligencePoint) {
		data := sqlmock.NewRows([]string{"window", "members", "checked_at", "status", "latency", "detail"})
		if len(rows) == 0 {
			data.AddRow(start, n, start, "", 0, "")
		}
		for _, p := range rows {
			data.AddRow(start, n, p.CheckedAt, p.Status, p.LatencyMs, p.Detail)
		}
		w := fingerprintWindow(start.Add(at))
		mock.ExpectQuery("FROM channel_monitor_fingerprint_members w LEFT JOIN channel_monitor_account_fingerprints").
			WithArgs(int64(159), IntelligenceModel, w.Add(-2*fingerprintInterval), w).WillReturnRows(data)
		require.NoError(t, svc.summarizeWindows(context.Background(), 159, IntelligenceModel, start.Add(at)))
	}
	first := IntelligencePoint{CheckedAt: start.Add(271 * time.Second), Status: "green", LatencyMs: 271000}
	late := IntelligencePoint{CheckedAt: start.Add(302 * time.Second), Status: "yellow", LatencyMs: 302000}
	read(275*time.Second, 2, first)
	require.Empty(t, repo.saved, "other member still answering")
	read(5*time.Minute, 2, first)
	require.Equal(t, "partial", repo.saved[0].Detail)
	require.Equal(t, 1, repo.saved[0].Unavailable)
	read(6*time.Minute, 2, first, late)
	require.Equal(t, "mixed", repo.saved[1].Detail)
	require.Equal(t, "green", repo.saved[0].Status)
	require.Equal(t, "green", repo.saved[1].Status)
	require.Equal(t, start, repo.saved[1].WindowStart)
	require.Equal(t, late.CheckedAt, repo.saved[1].CheckedAt)
	require.Equal(t, late.LatencyMs, repo.saved[1].LatencyMs)
	read(6*time.Minute, 1)
	require.Equal(t, "missing", repo.saved[2].Detail)
	read(6*time.Minute, 0)
	require.Equal(t, "no_members", repo.saved[3].Detail)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestIntelligencePublicReasonAllowlist(t *testing.T) {
	for input, want := range map[string]string{
		"timeout_after_retry_2:valid=1/3": "timeout", "response_error_after_retry_2": "response_error",
		"invalid_response_after_retry_2": "invalid_response", "http_502:secret": "response_error",
		"unconfirmed_mismatch:rounds=mismatch:private": "unconfirmed_mismatch",
		"capacity_busy:gate=account":                   "capacity_busy", "customer-private": "unavailable",
		"match:private": "", "not_model": "not_model",
	} {
		require.Equal(t, want, FingerprintReason(input))
	}
}
