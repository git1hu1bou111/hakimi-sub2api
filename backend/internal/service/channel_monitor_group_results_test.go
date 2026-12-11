//go:build unit

package service

import (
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
		{"one correct in pool", []IntelligencePoint{sample("green", 0), sample("red", -time.Second)}, 4, "green", "account_fingerprint_match"},
		{"whole rotation answered wrong", []IntelligencePoint{sample("yellow", 0), sample("yellow", -3*time.Minute)}, 2, "yellow", "all_accounts_fingerprint_mismatch"},
		{"missing member", []IntelligencePoint{sample("yellow", 0)}, 2, "red", "unavailable"},
		{"transport is unscored", []IntelligencePoint{sample("yellow", -time.Second), sample("red", 0)}, 2, "red", "timeout"},
		{"old green cannot be recounted", []IntelligencePoint{sample("yellow", 0), sample("green", -time.Minute)}, 2, "red", "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := summarizeAccountIntelligence(tc.points, tc.members, nil)
			require.True(t, ok)
			require.Equal(t, tc.status, p.Status)
			require.Equal(t, tc.detail, p.Detail)
			require.Equal(t, now, p.CheckedAt)
			_, ok = summarizeAccountIntelligence(tc.points, tc.members, &p)
			require.False(t, ok, "a refresh must not credit the same source samples again")
		})
	}
	_, ok := summarizeAccountIntelligence(nil, 1, nil)
	require.False(t, ok)
}
