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
			require.Equal(t, ":valid=3/3:issues=q2=timeout+ok", issue.Detail)
			require.Len(t, replies, 3)
			require.Equal(t, "two", replies[1].Text)
		} else {
			require.Equal(t, map[string]int{"one": 1, "two": 2, "three": 1}, calls)
			require.Len(t, replies, 2)
			require.Equal(t, "one", replies[0].Text)
			require.Equal(t, "three", replies[1].Text)
			require.Equal(t, "red", issue.Status)
			require.Equal(t, "timeout_after_retry_2:valid=2/3:issues=q2=timeout+timeout", issue.Detail)
		}
	}
	require.Greater(t, fingerprintBudget, 2*fingerprintTimeout+fingerprintBackoff)
	require.Less(t, fingerprintBudget, fingerprintInterval)
}

func TestFingerprintChallengeDiagnostics(t *testing.T) {
	questions := []lmfpd.Challenge{{ID: "one"}, {ID: "two"}, {ID: "three"}}
	policy := intelligenceRetryPolicy{attempts: 2, timeout: time.Second, budget: 3 * time.Second}
	calls := [3]int{}
	replies, issue := collectFingerprint(context.Background(), questions, policy, func(ctx context.Context, q lmfpd.Challenge) (string, IntelligencePoint, time.Duration) {
		switch q.ID {
		case "one":
			calls[0]++
			return "", IntelligencePoint{Status: "red", Detail: "invalid_response"}, 0
		case "two":
			calls[1]++
			return "", IntelligencePoint{Status: "red", Detail: "http_403"}, 0
		default:
			calls[2]++
			if calls[2] == 1 {
				return "", IntelligencePoint{Status: "red", Detail: "insufficient_samples"}, 0
			}
			return "private test reply", IntelligencePoint{Status: "green"}, 0
		}
	})
	require.Equal(t, [3]int{2, 1, 2}, calls)
	require.Len(t, replies, 1)
	require.Equal(t, "red", issue.Status)
	require.Equal(t, "invalid_response_after_retry_2:valid=1/3:issues=q1=invalid_response+invalid_response|q2=http_403|q3=insufficient_samples+ok", issue.Detail)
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
	retried := IntelligencePoint{Status: "yellow", Detail: "mismatch:luna:valid=3/3:issues=q1=timeout+ok"}
	other := IntelligencePoint{Status: "yellow", Detail: "mismatch:astra"}
	unavailable := IntelligencePoint{Status: "red", Detail: "http_503"}
	abstain := IntelligencePoint{Status: "red", Detail: "not_model"}
	unconfirmed := IntelligencePoint{Status: "red", Detail: "unconfirmed_mismatch"}
	conflict := IntelligencePoint{Status: "red", Detail: "conflicting_predictions"}
	expired := IntelligencePoint{Status: "red", Detail: "budget_exhausted"}
	for _, tc := range []struct {
		name     string
		points   []IntelligencePoint
		calls    int
		duration time.Duration
		want     IntelligencePoint
	}{
		{"first match", []IntelligencePoint{pass}, 1, fingerprintBudget, pass},
		{"first error", []IntelligencePoint{unavailable}, 1, fingerprintBudget, unavailable},
		{"abstention recovery", []IntelligencePoint{abstain, pass}, 2, fingerprintBudget, pass},
		{"abstention retry capped", []IntelligencePoint{abstain, abstain}, 2, fingerprintBudget, abstain},
		{"mismatch after abstention", []IntelligencePoint{abstain, fail, fail}, 3, fingerprintBudget, fail},
		{"confirmed recovery", []IntelligencePoint{fail, pass, pass}, 3, fingerprintBudget, pass},
		{"consistent mismatch", []IntelligencePoint{fail, retried}, 2, fingerprintBudget, retried},
		{"confirmed after abstention", []IntelligencePoint{fail, abstain, fail}, 3, fingerprintBudget, fail},
		{"inconsistent mismatch", []IntelligencePoint{fail, other, abstain}, 3, fingerprintBudget, conflict},
		{"split ranking", []IntelligencePoint{fail, pass, unavailable}, 3, fingerprintBudget, conflict},
		{"no later ranking", []IntelligencePoint{fail, abstain, abstain}, 3, fingerprintBudget, unconfirmed},
		{"no extra transport retries", []IntelligencePoint{fail, unavailable}, 2, fingerprintBudget, unconfirmed},
		{"no time for confirmation", []IntelligencePoint{fail}, 1, time.Minute, unconfirmed},
		{"expired window", nil, 0, -time.Second, expired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			deadline := time.Now().Add(tc.duration)
			got := scoreFingerprintRounds(context.Background(), deadline, func(ctx context.Context) IntelligencePoint {
				require.Less(t, n, len(tc.points))
				d, ok := ctx.Deadline()
				require.True(t, ok)
				require.Equal(t, deadline, d)
				p := tc.points[n]
				n++
				return p
			})
			require.Equal(t, tc.calls, n)
			require.Equal(t, tc.want.Status, got.Status)
			details := tc.want.Detail
			if n > 1 || (n == 1 && tc.points[0].Detail != details) {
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
