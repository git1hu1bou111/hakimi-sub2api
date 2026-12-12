//go:build unit

package service

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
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
	require.Greater(t, fingerprintBudget, fingerprintTimeout+2*fingerprintRoundReserve)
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
	require.Equal(t, "http_403:valid=1/3:issues=q1=invalid_response+invalid_response|q2=http_403|q3=insufficient_samples+ok", issue.Detail)
	require.False(t, fingerprintRoundRetryable(issue))
}

func TestFingerprintModelSelection(t *testing.T) {
	for _, models := range [][]string{{"gpt-6.3-astra"}, {"gpt-5.4"}, {"gpt-6.2-astra", "gpt-6.1-sol"}} {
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

func TestFingerprintAnyCompleteMatchWins(t *testing.T) {
	pass := IntelligencePoint{Status: "green", Detail: "match:gpt-6.3-astra"}
	fail := IntelligencePoint{Status: "yellow", Detail: "mismatch:luna"}
	other := IntelligencePoint{Status: "yellow", Detail: "mismatch:astra"}
	no := IntelligencePoint{Status: "red", Detail: "not_model"}
	format := IntelligencePoint{Status: "red", Detail: "invalid_response_after_retry_2:valid=2/3"}
	timeout := IntelligencePoint{Status: "red", Detail: "timeout:valid=2/3"}
	expired := IntelligencePoint{Status: "red", Detail: "budget_exhausted"}
	hard := IntelligencePoint{Status: "red", Detail: "http_403"}
	busy := IntelligencePoint{Status: "red", Detail: "http_429_after_retry_2"}
	for _, tc := range []struct {
		name     string
		points   []IntelligencePoint
		duration time.Duration
		want     IntelligencePoint
	}{
		{"first", []IntelligencePoint{pass}, fingerprintBudget, pass},
		{"second", []IntelligencePoint{fail, pass}, fingerprintBudget, pass},
		{"two same misses then pass", []IntelligencePoint{fail, fail, pass}, fingerprintBudget, pass},
		{"recover after errors", []IntelligencePoint{timeout, format, pass}, fingerprintBudget, pass},
		{"recover after two no predictions", []IntelligencePoint{no, no, pass}, fingerprintBudget, pass},
		{"three misses", []IntelligencePoint{fail, other, fail}, fingerprintBudget, fail},
		{"three no predictions", []IntelligencePoint{no, no, no}, fingerprintBudget, no},
		{"incomplete last round", []IntelligencePoint{fail, no, timeout}, fingerprintBudget, timeout},
		{"stop on denial", []IntelligencePoint{hard}, fingerprintBudget, hard},
		{"respect rate limit", []IntelligencePoint{fail, busy}, fingerprintBudget, busy},
		{"short budget", []IntelligencePoint{fail}, 20 * time.Second, fail},
		{"expired", nil, -time.Second, expired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deadline := time.Now().Add(tc.duration)
			var calls []string
			got := scoreFingerprintRounds(context.Background(), deadline, func(ctx context.Context) IntelligencePoint {
				require.Less(t, len(calls), len(tc.points))
				d, ok := ctx.Deadline()
				require.True(t, ok)
				require.False(t, d.After(deadline))
				if tc.duration == fingerprintBudget {
					require.Equal(t, deadline.Add(-time.Duration(2-len(calls))*fingerprintRoundReserve), d)
				}
				v := tc.points[len(calls)]
				calls = append(calls, v.Detail)
				return v
			})
			require.Len(t, calls, len(tc.points))
			require.Equal(t, tc.want.Status, got.Status)
			detail := tc.want.Detail
			if len(calls) > 1 {
				detail += ":rounds=" + strings.Join(calls, ",")
			}
			require.Equal(t, detail, got.Detail)
		})
	}
}
