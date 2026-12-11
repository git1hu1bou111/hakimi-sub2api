//go:build unit

package service

import (
	"context"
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
	require.Greater(t, fingerprintBudget, 3*(2*fingerprintTimeout+fingerprintBackoff))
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
