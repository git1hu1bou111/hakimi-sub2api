package service

import (
	"context"
	"fmt"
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
	return scoreFingerprintRounds(ctx, window.Add(fingerprintBudget), func(roundCtx context.Context) IntelligencePoint {
		return s.fingerprintRound(roundCtx, account, model, accountSlots, bank)
	})
}

// A first complete match needs no extra requests. A mismatch needs two
// independent, identical predictions. Contradictory rankings cannot be
// resolved by a transport error or a classifier abstention.
func scoreFingerprintRounds(ctx context.Context, until time.Time, run func(context.Context) IntelligencePoint) IntelligencePoint {
	start := time.Now()
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	deadline, _ := ctx.Deadline()
	result := IntelligencePoint{Status: "red", Detail: "budget_exhausted"}
	var history []string
	votes := make(map[string]int)
	for len(history) < fingerprintMaxRounds && ctx.Err() == nil {
		// Leave room for one complete attempt before issuing fresh paid probes.
		if len(history) > 0 && time.Until(deadline) < fingerprintTimeout {
			break
		}
		p := run(ctx)
		history = append(history, p.Detail)
		reason, rest, _ := strings.Cut(p.Detail, ":")
		if p.Status == "green" || p.Status == "yellow" {
			model, _, _ := strings.Cut(rest, ":")
			key := p.Status + ":" + model
			votes[key]++
			if (p.Status == "green" && len(votes) == 1) || votes[key] >= 2 {
				result = p
				break
			}
		} else if len(votes) == 0 {
			result = p
			// A full sample rejected for its shape can be resampled once.
			// Individual request failures already exhausted their retry policy.
			if len(history) == 1 && reason == "not_model" {
				continue
			}
			break
		} else if reason != "not_model" && reason != "unscorable" {
			// Do not replay transport failures, capacity rejections or 4xx
			// by issuing a new round after an unresolved first prediction.
			break
		}
		result.Detail = "unconfirmed_mismatch"
		if len(votes) > 1 {
			result.Detail = "conflicting_predictions"
		}
	}
	if len(history) > 1 || (len(history) == 1 && result.Detail != history[0]) {
		result.Detail += ":rounds=" + strings.Join(history, ",")
	}
	result.LatencyMs = int(time.Since(start).Milliseconds())
	return result
}

func (s *ChannelMonitorIntelligence) fingerprintRound(ctx context.Context, account *Account, model string, accountSlots chan struct{}, bank *fingerprint.Bank) IntelligencePoint {
	challenges, err := lmfpd.GenerateChallenges(fingerprint.RequiredSamples)
	if err != nil {
		return IntelligencePoint{Status: "red", Detail: "challenge_error"}
	}
	policy := intelligenceRetryPolicy{attempts: fingerprintAttempts, timeout: fingerprintTimeout, budget: 2*fingerprintTimeout + fingerprintBackoff + time.Second, backoff: fingerprintBackoff}
	outputs, problem := collectFingerprint(ctx, challenges, policy, func(attempt context.Context, q lmfpd.Challenge) (string, IntelligencePoint, time.Duration) {
		// Hold one account slot per actual HTTP request, including retries.
		for i, gate := range []chan struct{}{accountSlots, s.fingerprintSlots} {
			select {
			case gate <- struct{}{}:
				defer func() { <-gate }()
			case <-attempt.Done():
				stage := []string{"account", "worker"}[i]
				return "", IntelligencePoint{Status: "red", Detail: "capacity_busy:gate=" + stage}, 0
			}
		}
		if c := s.accountTest.openaiGatewayService.concurrencyService; c != nil {
			slot, err := c.AcquireAccountSlot(attempt, account.ID, account.Concurrency)
			if err != nil || slot == nil || !slot.Acquired {
				return "", IntelligencePoint{Status: "red", Detail: "capacity_busy:gate=concurrency"}, 0
			}
			defer slot.ReleaseFunc()
		}
		var answer string
		point, delay := s.sendAccountProbe(attempt, account, nil, model, q.Prompt, true, func(text string) IntelligencePoint {
			if !bank.Accepts(lmfpd.Output{Text: text, ExpectedCount: q.ExpectedCount}) {
				return IntelligencePoint{Status: "red", Detail: "insufficient_samples"}
			}
			answer = text
			return IntelligencePoint{Status: "green"}
		})
		return answer, point, delay
	})
	if problem.Status != "" {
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
	return IntelligencePoint{Status: status, Detail: detail + problem.Detail}
}

// Retry only the outstanding challenge. Each accepted reply is used exactly once.
func collectFingerprint(ctx context.Context, questions []lmfpd.Challenge, policy intelligenceRetryPolicy, ask func(context.Context, lmfpd.Challenge) (string, IntelligencePoint, time.Duration)) ([]lmfpd.Output, IntelligencePoint) {
	outputs := make([]lmfpd.Output, len(questions))
	problems := make([]IntelligencePoint, len(questions))
	attempts := make([][]string, len(questions))
	var pending sync.WaitGroup
	for i, q := range questions {
		pending.Add(1)
		go func() {
			defer pending.Done()
			var answer string
			point := intelligenceRetry(ctx, policy, func(attempt context.Context) (IntelligencePoint, time.Duration) {
				text, p, delay := ask(attempt, q)
				reason := p.Detail
				if p.Status == "green" {
					answer = text
					reason = "ok"
				}
				attempts[i] = append(attempts[i], reason)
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
	// Retain each question's attempt codes in challenge order, never reply
	// text. Keep the leading reason stable for older account-history clients.
	valid := outputs[:0]
	var issue IntelligencePoint
	var trace []string
	for i, p := range problems {
		if len(attempts[i]) > 1 || p.Status != "" {
			codes := attempts[i]
			if len(codes) == 0 {
				codes = []string{"budget_exhausted"}
			}
			trace = append(trace, fmt.Sprintf("q%d=%s", i+1, strings.Join(codes, "+")))
		}
		if p.Status != "" {
			if issue.Status == "" {
				issue = p
			}
			continue
		}
		valid = append(valid, outputs[i])
	}
	if len(trace) > 0 {
		issue.Detail += fmt.Sprintf(":valid=%d/%d:issues=%s", len(valid), len(questions), strings.Join(trace, "|"))
	}
	return valid, issue
}
