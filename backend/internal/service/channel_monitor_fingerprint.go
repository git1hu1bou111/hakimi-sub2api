package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/Wei-Shaw/sub2api/internal/pkg/fingerprint"
)

const (
	fingerprintInterval     = 5 * time.Minute
	fingerprintTimeout      = fingerprintFirstByteTimeout
	fingerprintRoundReserve = 30 * time.Second
	fingerprintAttempts     = 1
	fingerprintMaxRounds    = 3
	fingerprintBudget       = fingerprintInterval - 15*time.Second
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

// One complete, matching round is sufficient. Keep raw diagnostic classes
// for the account audit trail even though all non-passes display as yellow.
func scoreFingerprintRounds(ctx context.Context, until time.Time, run func(context.Context) IntelligencePoint) IntelligencePoint {
	start := time.Now()
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	deadline, _ := ctx.Deadline()
	result := IntelligencePoint{Status: "red", Detail: "budget_exhausted"}
	var history []string
	for len(history) < fingerprintMaxRounds && ctx.Err() == nil {
		remaining := time.Until(deadline)
		if len(history) > 0 && remaining < fingerprintRoundReserve {
			break
		}
		// Allow long queues while reserving time for additional rounds when feasible.
		// A retry always starts a fresh round, never a paid fourth sample.
		reserve := time.Duration(fingerprintMaxRounds-len(history)-1) * fingerprintRoundReserve
		roundEnd := deadline
		if remaining >= reserve+fingerprintTimeout {
			roundEnd = deadline.Add(-reserve)
		}
		attempt, done := context.WithDeadline(ctx, roundEnd)
		result = run(attempt)
		done()
		history = append(history, result.Detail)
		if result.Status == "green" || !fingerprintRoundRetryable(result) {
			break
		}
	}
	if len(history) > 1 {
		result.Detail += ":rounds=" + strings.Join(history, ",")
	}
	result.LatencyMs = int(time.Since(start).Milliseconds())
	return result
}

// Preserve admission controls, hard errors and provider backoff across rounds.
func fingerprintRoundRetryable(p IntelligencePoint) bool {
	if p.Status == "yellow" {
		return true
	}
	reason, _, _ := strings.Cut(p.Detail, ":")
	reason, _, _ = strings.Cut(reason, "_after_retry_")
	switch reason {
	case "not_model", "unscorable", "insufficient_answers":
		return true
	case "http_429", "http_503":
		return false
	}
	p.Detail = reason
	return intelligenceRetryable(p)
}

func (s *ChannelMonitorIntelligence) fingerprintRound(ctx context.Context, account *Account, model string, accountSlots chan struct{}, bank *fingerprint.Bank) IntelligencePoint {
	challenges, err := lmfpd.GenerateChallenges(fingerprint.RequiredSamples)
	if err != nil {
		return IntelligencePoint{Status: "red", Detail: "challenge_error"}
	}
	policy := intelligenceRetryPolicy{attempts: fingerprintAttempts, timeout: fingerprintBudget, budget: fingerprintBudget}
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
		point, delay := s.sendAccountProbe(attempt, account, nil, model, q.Prompt, q.ExpectedCount, func(text string) IntelligencePoint {
			output := fingerprintEvidenceOutput(text, q.ExpectedCount)
			if !bank.Accepts(output) {
				return IntelligencePoint{Status: "red", Detail: "insufficient_samples"}
			}
			answer = output.Text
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
	// text. A non-retryable failure must dominate regardless of question order.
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
			if issue.Status == "" || (fingerprintRoundRetryable(issue) && !fingerprintRoundRetryable(p)) {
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
