package service

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Capture only at launch. A later eligibility change can affect the next
// window, never the set of accounts contributing to an earlier one.
const intelligenceMembersSQL = `INSERT INTO channel_monitor_fingerprint_members
 (group_id,model,window_start,member_ids) VALUES($1,$2,$3,$4)
 ON CONFLICT (group_id,model,window_start) DO NOTHING`

// The unique account/start/model index ensures each member votes at most once.
// A one-window grace period allows slow writes. Do not infer old membership
// from live bindings, and do not join to rows from another launch.
const intelligenceGroupSourceSQL = `SELECT w.window_start,cardinality(w.member_ids),
 COALESCE(f.checked_at,w.window_start),COALESCE(f.status,''),COALESCE(f.latency_ms,0),COALESCE(f.detail,'')
 FROM channel_monitor_fingerprint_members w
 LEFT JOIN channel_monitor_account_fingerprints f
 ON f.model=w.model AND f.started_at=w.window_start AND f.account_id=ANY(w.member_ids)
 AND f.checked_at < w.window_start + interval '10 minutes'
 WHERE w.group_id=$1 AND w.model=$2 AND w.window_start >= $3 AND w.window_start <= $4
 ORDER BY w.window_start,f.account_id`

func (s *ChannelMonitorIntelligence) aggregateGroup(group IntelligenceGroup, round time.Time, models []string) {
	if s.accountTest == nil || s.accountTest.accountRepo == nil || s.accountTest.openaiGatewayService == nil || s.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	release, ok := tryAcquireSingletonLeaderLock(ctx, nil, s.db, "channel-monitor-intelligence-group:"+strconv.FormatInt(group.ID, 10), s.owner, time.Minute)
	if !ok {
		return
	}
	defer release()
	window := fingerprintWindow(round)
	if round.Sub(window) < IntelligenceInterval {
		accounts, err := s.accountTest.accountRepo.ListSchedulableByGroupIDAndPlatform(ctx, group.ID, PlatformOpenAI)
		if err != nil {
			slog.Warn("intelligence monitor: snapshot load failed", "group_id", group.ID)
		} else {
			gateway := s.accountTest.openaiGatewayService
			ctx = gateway.withOpenAIGroupPrivacyRequirement(ctx, &group.ID)
			for _, model := range models {
				ids := make([]int64, 0, len(accounts))
				for i := range accounts {
					if accounts[i].IsModelSupported(model) && gateway.eligibleIntelligenceMember(ctx, &accounts[i], group.ID, model) {
						ids = append(ids, accounts[i].ID)
					}
				}
				if _, err = s.db.ExecContext(ctx, intelligenceMembersSQL, group.ID, model, window, pq.Array(ids)); err != nil {
					slog.Warn("intelligence monitor: snapshot write failed", "group_id", group.ID, "model", model)
				}
			}
		}
	}
	for _, model := range models {
		if err := s.summarizeWindows(ctx, group.ID, model, round); err != nil {
			slog.Warn("intelligence monitor: aggregate failed", "group_id", group.ID, "model", model, "error", err)
		}
	}
}

func (s *ChannelMonitorIntelligence) summarizeWindows(ctx context.Context, id int64, model string, round time.Time) error {
	// Include the grace deadline itself to flush the last late arrivals.
	window := fingerprintWindow(round)
	rows, err := s.db.QueryContext(ctx, intelligenceGroupSourceSQL, id, model, window.Add(-2*fingerprintInterval), window)
	if err != nil {
		return err
	}
	defer rows.Close()
	type groupRound struct {
		expected int
		points   []IntelligencePoint
	}
	windows := make(map[time.Time]*groupRound)
	for rows.Next() {
		var p IntelligencePoint
		var n int
		if err := rows.Scan(&p.WindowStart, &n, &p.CheckedAt, &p.Status, &p.LatencyMs, &p.Detail); err != nil {
			return err
		}
		w := p.WindowStart.UTC()
		if windows[w] == nil {
			windows[w] = &groupRound{expected: n}
		}
		if p.Status != "" {
			windows[w].points = append(windows[w].points, p)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for w, g := range windows {
		// Never publish a partial result just because the other accounts
		// are still answering. Close on a full sample or on window end.
		if len(g.points) < g.expected && round.Before(w.Add(fingerprintInterval)) {
			continue
		}
		point, ok := summarizeAccountIntelligence(g.points, g.expected, nil)
		if !ok {
			reason := "missing"
			if g.expected == 0 {
				reason = "no_members"
			}
			point = IntelligencePoint{WindowStart: w, CheckedAt: w, Status: "red", Detail: reason, Expected: g.expected, Unavailable: g.expected}
		}
		if err := s.repo.Save(ctx, model, id, point); err != nil {
			return err
		}
	}
	return nil
}

func (s *OpenAIGatewayService) eligibleIntelligenceMember(ctx context.Context, account *Account, groupID int64, model string) bool {
	if !intelligenceAccountInGroup(account, groupID) || s.checkLoadedOpenAIAccountBeforeProfit(ctx, account, &groupID, PlatformOpenAI, model, false, "") == nil {
		return false
	}
	vetoed, _ := openAIProfitControlVetoReason(ctx, account)
	return !vetoed
}

// FingerprintReason is a strict public allowlist. Never forward model
// predictions, HTTP bodies, prompts, or raw per-attempt diagnostics.
func FingerprintReason(detail string) string {
	reason, _, _ := strings.Cut(detail, ":")
	reason, _, _ = strings.Cut(reason, "_after_retry_")
	switch reason {
	case "mixed", "partial", "missing", "no_members", "not_model", "no_reference", "challenge_error", "capacity_busy", "unavailable":
		return reason
	case "timeout", "queue_timeout", "timeout_or_read_error", "budget_exhausted", "insufficient_samples", "insufficient_answers",
		"unconfirmed_mismatch", "conflicting_predictions", "unconfirmed", "invalid_response", "empty_response", "response_too_large", "stream_incomplete",
		"response_error", "network_error", "unscorable", "request_error":
		return reason
	case "match", "mismatch", "account_fingerprint_match", "all_accounts_fingerprint_mismatch", "":
		return ""
	}
	if strings.HasPrefix(reason, "http_") {
		return "response_error"
	}
	return "unavailable"
}

func summarizeAccountIntelligence(points []IntelligencePoint, members int, last *IntelligencePoint) (IntelligencePoint, bool) {
	var newest IntelligencePoint
	for _, p := range points {
		if p.CheckedAt.After(newest.CheckedAt) {
			newest = p
		}
	}
	if members <= 0 || newest.CheckedAt.IsZero() || (last != nil && !newest.CheckedAt.After(last.CheckedAt)) {
		return IntelligencePoint{}, false
	}
	result := IntelligencePoint{WindowStart: newest.WindowStart, CheckedAt: newest.CheckedAt, LatencyMs: newest.LatencyMs, Expected: members, Status: "red"}
	slot := newest.CheckedAt.Truncate(IntelligenceInterval)
	var cause string
	for _, p := range points {
		if !p.WindowStart.Equal(newest.WindowStart) || (p.WindowStart.IsZero() && p.CheckedAt.Before(slot)) {
			continue
		}
		switch p.Status {
		case "green":
			result.Passed++
		case "yellow":
			result.Failed++
		default:
			reason := FingerprintReason(p.Detail)
			if reason == "" {
				reason = "unavailable"
			}
			if cause == "" {
				cause = reason
			} else if cause != reason {
				cause = "unavailable"
			}
		}
	}
	result.Unavailable = members - result.Passed - result.Failed
	switch {
	case result.Passed == members:
		result.Status, result.Detail = "green", "account_fingerprint_match"
	case result.Failed == members:
		result.Status, result.Detail = "yellow", "all_accounts_fingerprint_mismatch"
	case result.Passed > 0 && result.Failed > 0:
		result.Status, result.Detail = "green", "mixed"
	case result.Passed > 0:
		result.Status, result.Detail = "green", "partial"
	case result.Passed+result.Failed > 0:
		result.Detail = "partial"
	case cause != "":
		result.Detail = cause
	default:
		result.Detail = "missing"
	}
	return result, true
}
