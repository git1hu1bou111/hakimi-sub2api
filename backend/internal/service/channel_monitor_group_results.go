package service

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Bound the indexed account scans and rebuild each launch window independently.
const intelligenceGroupSourceSQL = `SELECT f.checked_at,f.started_at,f.status,f.latency_ms,
 CASE WHEN f.detail LIKE 'timeout%' THEN 'timeout' ELSE '' END
 FROM account_groups ag JOIN channel_monitor_account_fingerprints f ON f.account_id=ag.account_id
 WHERE ag.group_id=$1 AND f.model=$2 AND f.started_at >= $3 AND f.checked_at < $4
 AND f.checked_at >= ag.created_at AND ag.account_id=ANY($5)
 AND f.started_at=date_bin('5 minutes', f.started_at, TIMESTAMPTZ '1970-01-01 00:01:00+00')
 AND NOT EXISTS (SELECT 1 FROM channel_monitor_group_fingerprints old
 WHERE old.group_id=ag.group_id AND old.model=f.model AND old.checked_at=f.checked_at AND old.window_start IS NULL)
 ORDER BY f.started_at,f.account_id`

func (s *ChannelMonitorIntelligence) aggregateGroup(group IntelligenceGroup, round time.Time, model string) {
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
	accounts, err := s.accountTest.accountRepo.ListSchedulableByGroupIDAndPlatform(ctx, group.ID, PlatformOpenAI)
	if err != nil {
		slog.Warn("intelligence monitor: list group members failed", "group_id", group.ID)
		return
	}
	gateway := s.accountTest.openaiGatewayService
	ctx = gateway.withOpenAIGroupPrivacyRequirement(ctx, &group.ID)
	ids := make([]int64, 0, len(accounts))
	for i := range accounts {
		if gateway.eligibleIntelligenceMember(ctx, &accounts[i], group.ID, model) {
			ids = append(ids, accounts[i].ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	end := round.UTC().Truncate(IntelligenceInterval)
	rows, err := s.db.QueryContext(ctx, intelligenceGroupSourceSQL, group.ID, model, end.Add(-IntelligenceSlots*IntelligenceInterval), end, pq.Array(ids))
	if err != nil {
		slog.Warn("intelligence monitor: read account observations failed", "group_id", group.ID)
		return
	}
	defer rows.Close()
	windows := make(map[time.Time][]IntelligencePoint)
	for rows.Next() {
		var p IntelligencePoint
		if err := rows.Scan(&p.CheckedAt, &p.WindowStart, &p.Status, &p.LatencyMs, &p.Detail); err != nil {
			return
		}
		window := p.WindowStart.UTC()
		windows[window] = append(windows[window], p)
	}
	if rows.Err() != nil {
		return
	}
	for _, points := range windows {
		point, ok := summarizeAccountIntelligence(points, len(ids), nil)
		if !ok {
			continue
		}
		if err := s.repo.Save(ctx, model, group.ID, point); err != nil {
			slog.Warn("intelligence monitor: save account summary failed", "group_id", group.ID)
		}
	}
}

func (s *OpenAIGatewayService) eligibleIntelligenceMember(ctx context.Context, account *Account, groupID int64, model string) bool {
	if !intelligenceAccountInGroup(account, groupID) || s.checkLoadedOpenAIAccountBeforeProfit(ctx, account, &groupID, PlatformOpenAI, model, false, "") == nil {
		return false
	}
	vetoed, _ := openAIProfitControlVetoReason(ctx, account)
	return !vetoed
}

func summarizeAccountIntelligence(points []IntelligencePoint, members int, last *IntelligencePoint) (IntelligencePoint, bool) {
	var newest IntelligencePoint
	for _, p := range points {
		if p.CheckedAt.After(newest.CheckedAt) {
			newest = p
		}
	}
	if members == 0 || newest.CheckedAt.IsZero() || (last != nil && !newest.CheckedAt.After(last.CheckedAt)) {
		return IntelligencePoint{}, false
	}
	slot := newest.CheckedAt.Truncate(IntelligenceInterval)
	allWrong := len(points) == members
	detail := "unavailable"
	for _, p := range points {
		if p.Status != "yellow" || !p.WindowStart.Equal(newest.WindowStart) {
			allWrong = false
		}
		if !p.WindowStart.Equal(newest.WindowStart) || (p.WindowStart.IsZero() && p.CheckedAt.Before(slot)) {
			continue
		}
		if p.Status == "green" {
			return IntelligencePoint{CheckedAt: newest.CheckedAt, WindowStart: newest.WindowStart, LatencyMs: p.LatencyMs, Status: "green", Detail: "account_fingerprint_match"}, true
		}
		if p.Status == "red" && strings.HasPrefix(p.Detail, "timeout") {
			detail = "timeout"
		}
	}
	if allWrong {
		return IntelligencePoint{CheckedAt: newest.CheckedAt, WindowStart: newest.WindowStart, LatencyMs: newest.LatencyMs, Status: "yellow", Detail: "all_accounts_fingerprint_mismatch"}, true
	}
	return IntelligencePoint{CheckedAt: newest.CheckedAt, WindowStart: newest.WindowStart, LatencyMs: newest.LatencyMs, Status: "red", Detail: detail}, true
}
