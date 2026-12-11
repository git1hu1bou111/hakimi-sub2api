package service

import (
	"context"
	"strings"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/lm-detector/sdk/go"
	"github.com/Wei-Shaw/sub2api/internal/pkg/fingerprint"
)

const (
	fingerprintInterval  = 5 * time.Minute
	fingerprintTimeout   = 90 * time.Second
	fingerprintAttempts  = 2
	fingerprintBackoff   = 5 * time.Second
	fingerprintMaxRounds = 3
	fingerprintBudget    = fingerprintInterval - 15*time.Second
)

// The 18-cell recent traffic timeline bins at :01, :06, :11, ... (UTC).
func fingerprintWindow(t time.Time) time.Time {
	return t.UTC().Add(-time.Minute).Truncate(fingerprintInterval).Add(time.Minute)
}

func (s *ChannelMonitorIntelligence) fingerprintAccount(ctx context.Context, account *Account, model string, accountSlots chan struct{}, window time.Time) IntelligencePoint {
	bank, err := fingerprint.Load()
	if err != nil || !bank.Supports(model) {
		return IntelligencePoint{Status: "red", Detail: "no_reference"}
	}
	return scoreFingerprintRounds(ctx, window.Add(fingerprintInterval), func(roundCtx context.Context) IntelligencePoint {
		return s.fingerprintRound(roundCtx, account, model, accountSlots, bank)
	})
}

// A mismatch opens up to two independent confirmation rounds. Preserve the
// last actual ranking if a later request fails or the window closes.
func scoreFingerprintRounds(ctx context.Context, until time.Time, run func(context.Context) IntelligencePoint) IntelligencePoint {
	start := time.Now()
	result := run(ctx)
	if result.Status == "yellow" {
		history := []string{result.Detail}
		retryCtx, cancel := context.WithDeadline(ctx, until)
		defer cancel()
		for len(history) < fingerprintMaxRounds && retryCtx.Err() == nil && time.Now().Before(until) {
			next := run(retryCtx)
			history = append(history, next.Detail)
			if next.Status == "green" || next.Status == "yellow" {
				result = next
			}
			if next.Status == "green" {
				break
			}
		}
		result.Detail += ":rounds=" + strings.Join(history, ",")
	}
	result.LatencyMs = int(time.Since(start).Milliseconds())
	return result
}

func (s *ChannelMonitorIntelligence) fingerprintRound(ctx context.Context, account *Account, model string, accountSlots chan struct{}, bank *fingerprint.Bank) IntelligencePoint {
	challenges, err := lmfpd.GenerateChallenges(3)
	if err != nil {
		return IntelligencePoint{Status: "red", Detail: "challenge_error"}
	}
	policy := intelligenceRetryPolicy{attempts: fingerprintAttempts, timeout: fingerprintTimeout, budget: 2*fingerprintTimeout + fingerprintBackoff + time.Second, backoff: fingerprintBackoff}
	outputs, problem := collectFingerprint(ctx, challenges, policy, func(attempt context.Context, q lmfpd.Challenge) (string, IntelligencePoint, time.Duration) {
		// Hold one account slot per actual HTTP request, including retries.
		for _, gate := range []chan struct{}{accountSlots, s.fingerprintSlots} {
			select {
			case gate <- struct{}{}:
				defer func() { <-gate }()
			case <-attempt.Done():
				return "", IntelligencePoint{Status: "red", Detail: "capacity_busy"}, 0
			}
		}
		if c := s.accountTest.openaiGatewayService.concurrencyService; c != nil {
			slot, err := c.AcquireAccountSlot(attempt, account.ID, account.Concurrency)
			if err != nil || slot == nil || !slot.Acquired {
				return "", IntelligencePoint{Status: "red", Detail: "capacity_busy"}, 0
			}
			defer slot.ReleaseFunc()
		}
		var answer string
		point, delay := s.sendAccountProbe(attempt, account, nil, model, q.Prompt, true, func(text string) IntelligencePoint {
			answer = text
			return IntelligencePoint{Status: "green"}
		})
		return answer, point, delay
	})
	if len(outputs) == 0 {
		return problem
	}
	verdict := bank.Score(model, outputs)
	status := "red"
	switch verdict.Status {
	case fingerprint.Pass:
		status = "green"
	case fingerprint.Fail:
		status = "yellow"
	}
	detail := verdict.Reason
	if verdict.Prediction != "" {
		detail += ":" + verdict.Prediction
	}
	return IntelligencePoint{Status: status, Detail: detail}
}

// Retry only the outstanding challenge. Each accepted reply is used exactly once.
func collectFingerprint(ctx context.Context, questions []lmfpd.Challenge, policy intelligenceRetryPolicy, ask func(context.Context, lmfpd.Challenge) (string, IntelligencePoint, time.Duration)) ([]lmfpd.Output, IntelligencePoint) {
	outputs := make([]lmfpd.Output, len(questions))
	problems := make([]IntelligencePoint, len(questions))
	var pending sync.WaitGroup
	for i, q := range questions {
		pending.Add(1)
		go func() {
			defer pending.Done()
			var answer string
			point := intelligenceRetry(ctx, policy, func(attempt context.Context) (IntelligencePoint, time.Duration) {
				text, p, delay := ask(attempt, q)
				if p.Status == "green" {
					answer = text
				}
				return p, delay
			})
			if point.Status != "green" {
				problems[i] = point
				return
			}
			outputs[i] = lmfpd.Output{Text: answer, ExpectedCount: q.ExpectedCount}
		}()
	}
	pending.Wait()
	// Keep successful answers in challenge order even if a sibling exhausted its retries.
	valid := outputs[:0]
	var issue IntelligencePoint
	for i, p := range problems {
		if p.Status != "" {
			if issue.Status == "" {
				issue = p
			}
			continue
		}
		valid = append(valid, outputs[i])
	}
	return valid, issue
}
