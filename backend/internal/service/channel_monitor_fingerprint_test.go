//go:build unit

package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/lm-detector/sdk/go"
	"github.com/stretchr/testify/require"
)

func TestFingerprintTimeoutRetriesOnlyOutstandingQuestion(t *testing.T) {
	questions := []lmfpd.Challenge{{ID: "one"}, {ID: "two"}, {ID: "three"}}
	for _, recover := range []bool{true, false} {
		calls := map[string]int{}
		var mu sync.Mutex
		allStarted := make(chan struct{})
		policy := intelligenceRetryPolicy{attempts: 2, timeout: 60 * time.Millisecond, budget: 500 * time.Millisecond, backoff: time.Millisecond}
		replies, issue := collectFingerprint(context.Background(), questions, policy, func(ctx context.Context, q lmfpd.Challenge) (string, IntelligencePoint, time.Duration) {
			mu.Lock()
			calls[q.ID]++
			n := calls[q.ID]
			if len(calls) == 3 && n == 1 {
				close(allStarted)
			}
			mu.Unlock()
			select {
			case <-allStarted:
			case <-ctx.Done():
				return "", IntelligencePoint{Status: "red", Detail: "start_timeout"}, 0
			}
			if q.ID == "two" && (!recover || n == 1) {
				<-ctx.Done()
				return "", IntelligencePoint{Status: "red", Detail: "timeout"}, 0
			}
			return q.ID, IntelligencePoint{Status: "green"}, 0
		})
		if recover {
			require.Equal(t, map[string]int{"one": 1, "two": 2, "three": 1}, calls)
			require.Empty(t, issue.Status)
			require.Len(t, replies, 3)
			require.Equal(t, "two", replies[1].Text)
		} else {
			require.Equal(t, map[string]int{"one": 1, "two": 2, "three": 1}, calls)
			require.Len(t, replies, 2)
			require.Equal(t, "one", replies[0].Text)
			require.Equal(t, "three", replies[1].Text)
			require.Equal(t, "red", issue.Status)
			require.Equal(t, "timeout_after_retry_2", issue.Detail)
		}
	}
	require.Greater(t, fingerprintBudget, 2*fingerprintTimeout+fingerprintBackoff)
	require.Less(t, fingerprintBudget, fingerprintInterval)
}

func TestFingerprintModelSelection(t *testing.T) {
	for _, models := range [][]string{{"gpt-5.4"}, {"gpt-6.2-astra", "gpt-6.1-sol"}} {
		cfg := ChannelMonitorV2Config{FingerprintModels: models}
		require.NoError(t, normalizeChannelMonitorV2Config(&cfg))
		require.Equal(t, models, selectedFingerprints(&cfg))
	}
	for _, models := range [][]string{{}, {"missing-reference"}, {"gpt-5.4", "gpt-5.4"}, {"gpt-5.4", "gpt-4o", "gpt-6-sol"}} {
		require.ErrorIs(t, normalizeChannelMonitorV2Config(&ChannelMonitorV2Config{FingerprintModels: models}), ErrChannelMonitorV2InvalidConfig)
	}
	require.Equal(t, []string{"gpt-6.2-sol", "gpt-6.2-astra"}, selectedFingerprints(nil))
}

func TestFingerprintRoundsFollowRecentTrafficGrid(t *testing.T) {
	start := time.Date(2026, 12, 12, 4, 1, 0, 0, time.UTC)
	require.Equal(t, start.Add(-5*time.Minute), fingerprintWindow(start.Add(-time.Nanosecond)))
	require.Equal(t, start, fingerprintWindow(start))
	require.Equal(t, start, fingerprintWindow(start.Add(5*time.Minute-time.Nanosecond)))
	require.Equal(t, start.Add(5*time.Minute), fingerprintWindow(start.Add(5*time.Minute)))
	later := start.Add(6 * time.Minute)
	point, ok := summarizeAccountIntelligence([]IntelligencePoint{{WindowStart: start, CheckedAt: later, Status: "green"}}, 1, nil)
	require.True(t, ok)
	require.Equal(t, start, point.WindowStart)
	require.Equal(t, later, point.CheckedAt)
}

func TestFingerprintMismatchConfirmation(t *testing.T) {
	pass := IntelligencePoint{Status: "green", Detail: "match:sol"}
	fail := IntelligencePoint{Status: "yellow", Detail: "mismatch:luna"}
	unavailable := IntelligencePoint{Status: "red", Detail: "http_503"}
	for _, tc := range []struct {
		name     string
		points   []IntelligencePoint
		calls    int
		duration time.Duration
		want     IntelligencePoint
	}{
		{"first match", []IntelligencePoint{pass}, 1, time.Minute, pass},
		{"first error", []IntelligencePoint{unavailable}, 1, time.Minute, unavailable},
		{"second match", []IntelligencePoint{fail, pass}, 2, time.Minute, pass},
		{"third match", []IntelligencePoint{fail, unavailable, pass}, 3, time.Minute, pass},
		{"three misses", []IntelligencePoint{fail, fail, fail}, 3, time.Minute, fail},
		{"no later ranking", []IntelligencePoint{fail, unavailable, unavailable}, 3, time.Minute, fail},
		{"expired window", []IntelligencePoint{fail}, 1, -time.Second, fail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			deadline := time.Now().Add(tc.duration)
			got := scoreFingerprintRounds(context.Background(), deadline, func(ctx context.Context) IntelligencePoint {
				require.Less(t, n, len(tc.points))
				if n > 0 {
					d, ok := ctx.Deadline()
					require.True(t, ok)
					require.Equal(t, deadline, d)
				}
				p := tc.points[n]
				n++
				return p
			})
			require.Equal(t, tc.calls, n)
			require.Equal(t, tc.want.Status, got.Status)
			details := tc.want.Detail
			if tc.points[0].Status == "yellow" {
				var rounds []string
				for _, p := range tc.points[:n] {
					rounds = append(rounds, p.Detail)
				}
				details += ":rounds=" + strings.Join(rounds, ",")
			}
			require.Equal(t, details, got.Detail)
		})
	}
}
