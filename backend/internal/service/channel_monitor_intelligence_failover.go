package service

import (
	"context"
	"fmt"

	"time"
)

// A sweep can span minute rounds. An interrupted attempt is not counted as a
// failure, and no yellow result is published until every eligible account was
// tried. Only failures are remembered: any success immediately ends the sweep.
type intelligenceGroupSweep struct {
	started time.Time
	failed  map[int64]string // answer_mismatch, unavailable, or timeout
}

func (s *intelligenceGroupSweep) run(ctx context.Context, accounts []Account, timeout time.Duration, probe func(context.Context, *Account) IntelligencePoint) (IntelligencePoint, bool) {
	now := time.Now()
	if s.failed == nil || now.Sub(s.started) >= IntelligenceSlots*IntelligenceInterval {
		s.started, s.failed = now, make(map[int64]string)
	}
	current := make(map[int64]struct{}, len(accounts))
	for _, a := range accounts {
		current[a.ID] = struct{}{}
	}
	for id := range s.failed {
		if _, ok := current[id]; !ok {
			delete(s.failed, id)
		}
	}
	finish := func(status, detail string) (IntelligencePoint, bool) {
		point := IntelligencePoint{CheckedAt: time.Now().UTC(), Status: status, Detail: detail,
			LatencyMs: int(time.Since(s.started).Milliseconds())}
		s.failed = nil
		return point, true
	}
	for i := range accounts {
		if ctx.Err() != nil {
			return IntelligencePoint{}, false
		}
		if _, done := s.failed[accounts[i].ID]; done {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, timeout)
		point := probe(attempt, &accounts[i])
		attemptErr := attempt.Err()
		cancel()
		if ctx.Err() != nil {
			return IntelligencePoint{}, false
		}
		if attemptErr != nil {
			point.Status, point.Detail = "red", "timeout"
		}
		if point.Status == "green" {
			return finish("green", fmt.Sprintf("account_%d_answer_21_after_%d_accounts", accounts[i].ID, len(s.failed)+1))
		}
		switch point.Status {
		case "yellow":
			s.failed[accounts[i].ID] = "answer_mismatch"
		case "red":
			if point.Detail == "timeout" {
				s.failed[accounts[i].ID] = "timeout"
			} else {
				s.failed[accounts[i].ID] = "unavailable"
			}
		}
		// Busy, removed or newly disabled accounts return unknown, not a failed
		// candy answer. Other candidates can still establish a green result.
	}
	if len(current) > 0 && len(s.failed) == len(current) {
		// A transport failure does not establish how that account answered.
		detail := ""
		for _, reason := range s.failed {
			if reason == "timeout" {
				return finish("red", "timeout")
			}
			if reason == "unavailable" {
				detail = reason
			}
		}
		if detail != "" {
			return finish("red", detail)
		}
		return finish("yellow", fmt.Sprintf("all_%d_schedulable_accounts_failed", len(current)))
	}
	return IntelligencePoint{}, false
}

func intelligenceAccountInGroup(account *Account, groupID int64) bool {
	if account == nil || account.Platform != PlatformOpenAI || !account.IsSchedulable() || !account.IsModelSupported(IntelligenceModel) {
		return false
	}
	for _, id := range account.GroupIDs {
		if id == groupID {
			return true
		}
	}
	return false
}
